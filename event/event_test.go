package event

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

var update = flag.Bool("update", false, "rewrite the testdata golden files")

// A failure off the wire renders as the run stated it, and is still
// identifiable as having come from there. Both halves matter: the first keeps
// the table's limited room for the message, the second lets a consumer tell a
// reported failure from one raised locally.
func TestRemoteErrorKeepsItsMessage(t *testing.T) {
	res := Event{
		Kind: RepoDone, Repo: "user/gorepo",
		Err: "pulling latest changes: timeout",
	}.Result()

	if got := res.Err.Error(); got != "pulling latest changes: timeout" {
		t.Errorf("Error() = %q, want the message verbatim", got)
	}

	if !errors.Is(res.Err, ErrRemote) {
		t.Error("want errors.Is(err, ErrRemote) to hold")
	}

	if got := res.notes(); !strings.HasPrefix(got, "ERR: pulling") {
		t.Errorf("notes() = %q, want no provenance in the table", got)
	}
}

// An issue event crosses the wire whole: its kind is one Read accepts, and
// the issue's address and title arrive with it.
func TestIssueEventsAreRead(t *testing.T) {
	const stream = `{"kind":"issue_filed","repo":"o/n","issue":"https://github.com/o/n/issues/7","title":"Tests fail on main: TestX"}` + "\n" +
		`{"kind":"issue_closed","repo":"o/n","issue":"https://github.com/o/n/issues/6","title":"Coverage fell below 80%"}` + "\n"

	var got []Event

	if err := Read(strings.NewReader(stream), func(ev Event) { got = append(got, ev) }); err != nil {
		t.Fatal(err)
	}

	want := []Event{
		{Kind: IssueFiled, Repo: "o/n", Issue: "https://github.com/o/n/issues/7", Title: "Tests fail on main: TestX"},
		{Kind: IssueClosed, Repo: "o/n", Issue: "https://github.com/o/n/issues/6", Title: "Coverage fell below 80%"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v\nwant %+v", got, want)
	}
}

// A release event crosses the wire whole: its kind is one Read accepts, and
// the tag and the release's address arrive with it.
func TestReleasedEventIsRead(t *testing.T) {
	const stream = `{"kind":"released","repo":"o/n","tag":"v0.1.42","release":"https://github.com/o/n/releases/tag/v0.1.42"}` + "\n"

	var got []Event

	if err := Read(strings.NewReader(stream), func(ev Event) { got = append(got, ev) }); err != nil {
		t.Fatal(err)
	}

	want := []Event{{Kind: Released, Repo: "o/n", Tag: "v0.1.42", Release: "https://github.com/o/n/releases/tag/v0.1.42"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read %+v\nwant %+v", got, want)
	}
}

// TestReadSkipsWhatIsNotAnEvent: the events on either side of a stray line
// still arrive. A run that went perfectly well should not lose its report
// because something else wrote one line to the stream.
func TestReadSkipsWhatIsNotAnEvent(t *testing.T) {
	logged := captureLog(t)

	// The real line, off Telegram: go-git's clone progress, which reaches
	// the stream because ghrepo hands it stdout.
	const stream = `{"kind":"run_start"}` + "\n" +
		"Enumerating objects: 178, done.\n" +
		`{"kind":"run_done"}` + "\n"

	var got []Kind

	if err := Read(strings.NewReader(stream), func(ev Event) {
		got = append(got, ev.Kind)
	}); err != nil {
		t.Fatalf("a stray line ended the read: %v", err)
	}

	if len(got) != 2 || got[0] != RunStart || got[1] != RunDone {
		t.Errorf("kinds = %v, want the events on either side of the stray", got)
	}

	// Skipped, but not in silence: contamination nobody can see is the bug
	// this package exists to prevent.
	if !strings.Contains(logged.String(), "Enumerating objects") {
		t.Errorf("the stray line was swallowed:\n%s", logged)
	}
}

// captureLog redirects the default logger for one test and hands back what it
// was written, restoring whatever was there before.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	buf := &bytes.Buffer{}
	before := slog.Default()

	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	return buf
}

// TestBoardFromEventsMatchesResults is the acceptance check for making the
// table event-driven: for the same run, a board fed events renders exactly
// what a board fed results renders.
//
// Byte-identical, because the point of this change was to move where the
// table's inputs come from without changing the table.
func TestBoardFromEventsMatchesResults(t *testing.T) {
	rows := []Result{
		{Owner: "user", Name: "alpha"},
		{Owner: "user", Name: "beta"},
		{Owner: "user", Name: "gamma"},
	}

	results := []Result{
		{
			Owner: "user", Name: "alpha", Coverage: 96.4, PrevCoverage: 90,
			Commits: []string{"readme", "vet"}, Pushed: true,
		},
		{Owner: "user", Name: "beta", Coverage: 71.7, PrevCoverage: 71.7},
		{Owner: "user", Name: "gamma", Err: errors.New("pulling latest changes: timeout")},
	}

	fromResults := NewBoard(rows)
	for _, res := range results {
		fromResults.Set(res)
	}

	fromEvents := NewBoard(rows)

	for _, res := range results {
		ev := Event{
			Kind: RepoDone, Repo: res.Key(),
			Coverage: res.Coverage, PrevCoverage: res.PrevCoverage,
			Commits: res.Commits, Pushed: res.Pushed,
		}

		if res.Err != nil {
			ev.Err = res.Err.Error()
		}

		fromEvents.Apply(ev)
	}

	got, want := fromEvents.Render(), fromResults.Render()
	if got != want {
		t.Errorf("the event-driven table differs:\n--- events ---\n%s\n--- results ---\n%s",
			got, want)
	}
}

// TestBoardFromEventStreamGolden renders a recorded stream, so a change to
// either the event contract or the table is a reviewable diff. Run
// "go test ./event -update" to rewrite it.
func TestBoardFromEventStreamGolden(t *testing.T) {
	const stream = "testdata/run.jsonl"

	f, err := os.Open(stream)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	// Built from the stream alone, the way a reporter in another process has
	// to: it is told the rows by RunStart and knows nothing else going in.
	var board *Board

	if err := Read(f, func(ev Event) {
		if ev.Kind == RunStart {
			board = NewBoardFor(ev.Repos)

			return
		}

		board.Apply(ev)
	}); err != nil {
		t.Fatal(err)
	}

	if board == nil {
		t.Fatal("the stream carried no run_start, so no table could be built")
	}

	got := []byte(board.Render())
	golden := filepath.Join("testdata", "run.table.golden")

	if *update {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}

		return
	}

	wantBytes, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run: go test ./event -update)", err)
	}

	if string(got) != string(wantBytes) {
		t.Errorf("%s does not match:\n--- got ---\n%s\n--- want ---\n%s",
			golden, got, wantBytes)
	}
}

// TestNewBoardFor covers what a reporter gets handed: a list of keys off the
// wire, including whatever a malformed line puts in it.
func TestNewBoardFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
		want int
	}{
		{"none", nil, 0},
		{"two", []string{"user/alpha", "user/beta"}, 2},
		{"a key with no slash is skipped", []string{"user/alpha", "nope"}, 1},
		{"an empty owner is skipped", []string{"/beta", "user/alpha"}, 1},
		{"an empty name is skipped", []string{"user/", "user/alpha"}, 1},
		{"a second slash is skipped", []string{"user/a/b", "user/alpha"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := len(NewBoardFor(tc.keys).Results()); got != tc.want {
				t.Errorf("got %d rows, want %d", got, tc.want)
			}
		})
	}
}

// TestRunStartCarriesEveryRepo is the property the table depends on: a
// reporter that has only the stream can name every repository the run
// touched before any of them finishes.
func TestRunStartCarriesEveryRepo(t *testing.T) {
	f, err := os.Open("testdata/run.jsonl")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	var announced []string

	mentioned := map[string]bool{}

	if err := Read(f, func(ev Event) {
		if ev.Kind == RunStart {
			announced = ev.Repos
		}

		if ev.Repo != "" {
			mentioned[ev.Repo] = true
		}
	}); err != nil {
		t.Fatal(err)
	}

	known := map[string]bool{}
	for _, key := range announced {
		known[key] = true
	}

	for repo := range mentioned {
		if !known[repo] {
			t.Errorf("%q appears in the stream but run_start did not announce it", repo)
		}
	}
}

// TestRoundTrip is the contract across a process boundary: what [Write] wrote
// is what [Read] reads, field for field.
func TestRoundTrip(t *testing.T) {
	want := []Event{
		{Kind: RunStart, Repos: []string{"user/alpha", "user/beta"}},
		{Kind: Unmaintained, Repo: "user/alpha", Dependency: "user/gamma"},
		{Kind: RepoStart, Repo: "user/alpha"},
		{Kind: TaskDone, Repo: "user/alpha", Task: "readme", Committed: true},
		{
			Kind: RepoDone, Repo: "user/alpha",
			Coverage: 96.4, PrevCoverage: 90,
			Commits: []string{"readme"}, Pushed: true,
		},
		{Kind: RepoDone, Repo: "user/beta", Err: "pulling latest changes: timeout"},
		{Kind: RunDone},
	}

	buf := &bytes.Buffer{}

	w := Write(buf)
	for _, ev := range want {
		Emit(w, ev)
	}

	// One object per line, so a person can read a run off a terminal.
	if got := strings.Count(buf.String(), "\n"); got != len(want) {
		t.Errorf("wrote %d lines for %d events", got, len(want))
	}

	var got []Event
	if err := Read(buf, func(ev Event) { got = append(got, ev) }); err != nil {
		t.Fatal(err)
	}

	if len(got) != len(want) {
		t.Fatalf("read %d events, wrote %d", len(got), len(want))
	}

	for i, ev := range got {
		if ev.Time.IsZero() {
			t.Errorf("event %d arrived without a timestamp", i)
		}

		ev.Time = time.Time{} // Emit stamps it, so it is not part of what was sent.

		if !reflect.DeepEqual(ev, want[i]) {
			t.Errorf("event %d did not survive the trip:\n got %+v\nwant %+v",
				i, ev, want[i])
		}
	}
}

// TestReadRejectsLogLines is the regression guard for the bug this package
// exists to make impossible: a logger writing to the event stream. These are
// real lines from a run whose slog handler had been pointed at stdout.
func TestReadSkipsLogLines(t *testing.T) {
	for _, line := range []string{
		// The line that failed loudly: repos is a count, not a list.
		`{"time":"2026-09-16T11:41:02Z","level":"INFO","msg":"dependency graph built","repos":36}`,
		// The lines that failed silently: every field fits, and no kind.
		`{"time":"2026-09-16T11:41:09Z","level":"INFO","msg":"pushed","repo":"user/alpha","commits":["readme"]}`,
		`{"time":"2026-09-16T11:41:11Z","level":"INFO","msg":"repository is up to date","repo":"user/beta","coverage":71.7}`,
		// A kind this package does not know is no better than none.
		`{"kind":"repo_paused","repo":"user/alpha"}`,
		// Not JSON at all, which is what a tool's own output looks like.
		"Enumerating objects: 178, done.",
	} {
		t.Run(line[:min(len(line), 60)], func(t *testing.T) {
			logged := captureLog(t)

			var seen int

			if err := Read(strings.NewReader(line+"\n"), func(Event) { seen++ }); err != nil {
				t.Fatalf("a stray line ended the read: %v", err)
			}

			if seen != 0 {
				t.Errorf("%d of these reached the consumer as events", seen)
			}

			if !strings.Contains(logged.String(), "not an event") {
				t.Errorf("the line was skipped without a word:\n%s", logged)
			}
		})
	}
}

// TestReadBoundsWhatItReportsAboutOneStream: a producer writing something
// other than events is worth seeing, not worth drowning in — somebody piping
// a log file in should cost a handful of lines and a count.
func TestReadBoundsWhatItReportsAboutOneStream(t *testing.T) {
	logged := captureLog(t)

	stream := strings.Repeat("Enumerating objects: 178, done.\n", maxStrayReports*3)

	if err := Read(strings.NewReader(stream), func(Event) {
		t.Error("a stray line was delivered as an event")
	}); err != nil {
		t.Fatal(err)
	}

	if got := strings.Count(logged.String(), "not an event"); got != maxStrayReports {
		t.Errorf("reported %d lines, want %d", got, maxStrayReports)
	}

	if !strings.Contains(logged.String(), "skipped=15") {
		t.Errorf("the total was not reported:\n%s", logged)
	}
}

// TestReadToleratesUnknownFields is the other half of that strictness: a
// newer producer may add a field, and a reader that predates it carries on.
func TestReadToleratesUnknownFields(t *testing.T) {
	const line = `{"kind":"repo_done","repo":"user/alpha","coverage":96.4,"duration":"1.2s"}`

	var got []Event
	if err := Read(strings.NewReader(line+"\n"), func(ev Event) {
		got = append(got, ev)
	}); err != nil {
		t.Fatal(err)
	}

	if len(got) != 1 || got[0].Repo != "user/alpha" || got[0].Coverage != 96.4 {
		t.Errorf("got %+v, want the known fields read and the rest ignored", got)
	}
}

// Emit stamps every event it passes on, through a plain function as through
// any other emitter, and does nothing where there is no emitter at all.
func TestWriteLeavesOutWhatIsNotSet(t *testing.T) {
	var buf strings.Builder

	Write(&buf).Emit(Event{Kind: RepoStart, Repo: "a/b"})

	if want := `{"kind":"repo_start","ts":"0001-01-01T00:00:00Z","repo":"a/b"}` + "\n"; buf.String() != want {
		t.Errorf("got  %swant %s", buf.String(), want)
	}
}

func TestEmitStampsAndToleratesNil(t *testing.T) {
	Emit(nil, Event{Kind: RunStart}) // a caller that wants no reporting passes nil

	var got []Event

	before := time.Now()

	Emit(EmitterFunc(func(ev Event) { got = append(got, ev) }), Event{Kind: RepoStart, Repo: "user/alpha"})

	if len(got) != 1 || got[0].Repo != "user/alpha" {
		t.Fatalf("got %+v, want the one event", got)
	}

	if got[0].Time.Before(before.Add(-time.Second)) || got[0].Time.Location() != time.UTC {
		t.Errorf("Time = %v, want it stamped now, in UTC", got[0].Time)
	}
}

// The goal travels on RunStart, beside the repositories it is set against.
func TestGoalIsRead(t *testing.T) {
	var events []Event

	if err := Read(strings.NewReader(`{"kind":"run_start","repos":["a/b","c/d"],"goal":25}`+"\n"),
		func(ev Event) { events = append(events, ev) }); err != nil {
		t.Fatal(err)
	}

	if len(events) != 1 || events[0].Goal != 25 || len(events[0].Repos) != 2 {
		t.Errorf("read %+v", events)
	}
}

func TestExpectedIsRead(t *testing.T) {
	var events []Event

	if err := Read(strings.NewReader(`{"kind":"run_start","repos":["a/b"],"expected":{"a/b":[{"task":"prepare","seconds":2.5},{"task":"test","seconds":40}]}}`+"\n"),
		func(ev Event) { events = append(events, ev) }); err != nil {
		t.Fatal(err)
	}

	want := []StepTime{{Task: "prepare", Seconds: 2.5}, {Task: "test", Seconds: 40}}
	if len(events) != 1 || !reflect.DeepEqual(events[0].Expected["a/b"], want) {
		t.Errorf("read %+v", events)
	}
}

// TestReadTakesALineOfAnyLength: an event as long as an error quoting all a
// test run said is read whole, and the events after it with it. A reader with
// a limit gave up on the whole stream at the first line past it.
func TestReadTakesALineOfAnyLength(t *testing.T) {
	long := strings.Repeat("--- FAIL: TestRace\n", 200_000)

	b, err := json.Marshal(Event{Kind: RepoDone, Repo: "user/alpha", Err: long})
	if err != nil {
		t.Fatal(err)
	}

	stray := strings.Repeat("x", 3<<20)
	stream := `{"kind":"run_start"}` + "\r\n\r\n" + string(b) + "\n" + stray + "\n" + `{"kind":"run_done"}`

	logged := captureLog(t)

	var got []Event

	if err := Read(strings.NewReader(stream), func(ev Event) { got = append(got, ev) }); err != nil {
		t.Fatalf("a long line ended the read: %v", err)
	}

	if len(got) != 3 || got[0].Kind != RunStart || got[1].Err != long || got[2].Kind != RunDone {
		t.Errorf("read %d events, want run_start, the long repo_done whole, and run_done", len(got))
	}

	if n := strings.Count(logged.String(), "not an event"); n != 1 {
		t.Errorf("%d lines were taken for strays, want the one: a blank line is none", n)
	}

	if n := logged.Len(); n > 4<<10 || !strings.Contains(logged.String(), "(3145728 bytes)") {
		t.Errorf("the long stray line was logged in %d bytes, want it cut, with its length", n)
	}
}

// A stream that fails is reported, not taken for its end.
func TestReadReportsAFailingStream(t *testing.T) {
	broken := errors.New("pipe broken")

	err := Read(io.MultiReader(strings.NewReader(`{"kind":"run_start"}`+"\n"), iotest.ErrReader(broken)), func(Event) {})
	if !errors.Is(err, broken) {
		t.Errorf("err = %v, want the stream's", err)
	}
}
