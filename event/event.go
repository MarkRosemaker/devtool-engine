// Package event is the contract between whatever maintains repositories and
// whatever reports on it.
//
// One process does the work and writes events; another reads them and draws a
// table. Both import this package, so neither can drift from the other without
// the compiler saying so.
//
// # Events are not logs
//
// The stream carries events and nothing else. Logs are a separate stream, for
// a reason learned the hard way: while a run's logs went to the same place as
// its events, every log line was a line the reader had to make sense of, and
// the ones whose keys happened to match an event's field — repo, coverage,
// commits — parsed into a valid-looking event that said nothing. [Read] keeps
// them apart by skipping a line that is not an event and saying so, so a
// stream nobody meant to share is visible rather than either silent or fatal.
package event

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Kind says what happened.
type Kind string

// The kinds of event.
const (
	// RunStart and RunDone bracket a whole run. Whatever maintains one
	// repository emits neither: only the caller knows where a run begins.
	RunStart Kind = "run_start"
	RunDone  Kind = "run_done"

	// RepoStart and RepoDone bracket one repository. RepoDone carries
	// everything a finished row needs, so a consumer that cares only about
	// the outcome can read that kind and ignore the rest.
	RepoStart Kind = "repo_start"
	RepoDone  Kind = "repo_done"

	// TaskStart and TaskDone bracket one step. TaskDone says whether it
	// committed, which is the only thing a task's outcome amounts to: a task
	// that changed nothing leaves the worktree clean and is not a failure.
	// It carries Err where the step is what failed, which is the only place
	// the stream names the step rather than leaving it to the error's prose.
	TaskStart Kind = "task_start"
	TaskDone  Kind = "task_done"

	// RepoPushed says commits reached the remote, at the moment they did.
	// RepoDone carries the same list, but can be a whole test suite later,
	// and a reader watching a run should not have to wait for it.
	RepoPushed Kind = "repo_pushed"

	// RunProgress reports a run-level phase that takes long enough to be
	// worth watching — planning, where the repositories are opened and
	// cloned before any of them is maintained. Task names the phase, and
	// TaskIndex and TaskCount count what it has got through.
	RunProgress Kind = "run_progress"

	// Unmaintained says Repo requires a module from Dependency, a repository
	// of an owner the run maintains that the run does not. Emitted while
	// planning, once per pair, every run: each is a gap until the dependency
	// is maintained too.
	Unmaintained Kind = "unmaintained"

	// IssueFiled says the run reported a problem with Repo as the issue at
	// Issue, titled Title: opened, or brought up to date where it was open
	// already. IssueClosed says the run found the problem in that issue gone,
	// and closed it. Both follow the repository's RepoDone, whose Err the
	// filed issue is about.
	IssueFiled  Kind = "issue_filed"
	IssueClosed Kind = "issue_closed"

	// Released says a release of Repo was published: tagged Tag, at Release,
	// its address on GitHub. Like RepoPushed, it comes at the moment it
	// happened, before the repository's RepoDone.
	Released Kind = "released"
)

// kinds is every kind this package knows, which is what makes a line an event
// rather than some other JSON object that happened to arrive.
var kinds = []Kind{
	RunStart, RunDone, RunProgress, Unmaintained,
	RepoStart, RepoDone, RepoPushed,
	TaskStart, TaskDone,
	IssueFiled, IssueClosed,
	Released,
}

// Valid reports whether k is a kind this package knows.
func (k Kind) Valid() bool { return slices.Contains(kinds, k) }

// Event is one thing that happened during a run.
//
// A flat struct of plain fields, written one JSON object per line, so a
// consumer in any language can follow a run without a schema.
//
// Everything optional is omitted rather than written empty, which keeps a
// line short enough to read and means adding a field later does not disturb
// the lines that do not use it: omitzero for a number or a boolean, which
// omitempty leaves in. That is the extension mechanism: a new datum
// gets a new field, which both ends then see at compile time, and a reader
// that predates it ignores what it does not know. There is deliberately no
// free-form map — a corner of the contract neither end can check is not a
// contract.
type Event struct {
	Kind Kind      `json:"kind"`
	Time time.Time `json:"ts"`

	// Repo is "owner/name", empty on the events that bracket a whole run.
	Repo string `json:"repo,omitempty"`

	// Dependency is the repository Repo requires and the run does not
	// maintain, as "owner/name". Set on Unmaintained.
	Dependency string `json:"dependency,omitempty"`

	// Repos is every repository the run covers, as "owner/name", in the order
	// they should be reported. Set on RunStart and nowhere else.
	//
	// It is what lets a reporter in another process draw the table: a board
	// shows a fixed set of rows and ignores a repository it was not told
	// about, so without this a reader of the stream has nothing to build one
	// from until the first repository has already finished.
	Repos []string `json:"repos,omitempty"`

	// Goal is how many repositories the portfolio should hold by now, for a
	// reporter to set beside how many Repos it holds. Set on RunStart, and
	// only by a run over the whole portfolio.
	Goal int `json:"goal,omitzero"`

	// Expected is how long each repository's steps took the last time a run
	// got through it, by "owner/name", for a reporter to estimate progress
	// by. Set on RunStart, for the repositories a run has recorded.
	Expected map[string][]StepTime `json:"expected,omitempty"`

	// Task is the step's short label, set on TaskStart and TaskDone.
	Task string `json:"task,omitempty"`

	// TaskIndex and TaskCount place a step in its repository's sequence,
	// 1-based and set on TaskStart and TaskDone, so a consumer can say how far
	// along a repository is without knowing what the sequence contains.
	//
	// A step that runs inside another — the test suite a task triggers by
	// changing something — carries its parent's index rather than one of its
	// own, so the pair stays a fraction of the sequence rather than of
	// whatever happened to occur.
	TaskIndex int `json:"taskIndex,omitzero"`
	TaskCount int `json:"taskCount,omitzero"`

	// Committed is set on TaskDone: the task changed something and the change
	// was committed.
	Committed bool `json:"committed,omitzero"`

	// Skipped is set on TaskDone: the step did not run, because nothing
	// since the repository's last clean run could change what it finds.
	Skipped bool `json:"skipped,omitzero"`

	// Waited is set on TaskDone: the seconds the step spent waiting its turn
	// for something the run shares, such as the linter or a test slot,
	// rather than working.
	Waited float64 `json:"waited,omitzero"`

	// Files are the paths the commit carried, sorted, set on TaskDone where
	// Committed is. The commit says that a task changed something; this says
	// what, which matters most for a task that writes several files as one
	// commit and would otherwise read as a single opaque step.
	Files []string `json:"files,omitempty"`

	// Modules are the requirements the commit moved, sorted by path, read
	// off go.mod before and after the task — what "go get -u" reports as
	// upgraded, added or removed. Re-vendoring those can touch hundreds of
	// files, so Files names vendor/ once rather than listing them.
	Modules []ModuleChange `json:"modules,omitempty"`

	// Coverage and PrevCoverage are set on RepoDone. Both, because reporting
	// the change is the point of keeping either.
	Coverage     float64 `json:"coverage,omitzero"`
	PrevCoverage float64 `json:"prevCoverage,omitzero"`

	// Commits and Pushed are set on RepoDone.
	Commits []string `json:"commits,omitempty"`
	Pushed  bool     `json:"pushed,omitzero"`

	// Err is the failure that stopped this repository, as text. Text rather
	// than an error, because this crosses a process boundary: what survives
	// the trip is the message.
	Err string `json:"err,omitempty"`

	// Issue is the issue's address on GitHub and Title its title, set on
	// IssueFiled and IssueClosed.
	Issue string `json:"issue,omitempty"`
	Title string `json:"title,omitempty"`

	// Tag is the release's tag and Release its address on GitHub, set on
	// Released.
	Tag     string `json:"tag,omitempty"`
	Release string `json:"release,omitempty"`
}

// StepTime is how long a step of a repository's sequence took, a step that
// runs inside it included.
type StepTime struct {
	Task string `json:"task"`

	// Seconds is the time the step worked, and Waited the time it spent
	// waiting its turn for what the run shares, such as the linter.
	Seconds float64 `json:"seconds"`
	Waited  float64 `json:"waited,omitzero"`

	// Skipped marks a step that did not run, since nothing it looks at had
	// changed.
	Skipped bool `json:"skipped,omitzero"`

	// Parts are the parts the step told apart, timed the same way.
	Parts []StepTime `json:"parts,omitempty"`
}

// ModuleChange is one requirement a commit moved.
//
// From is empty where the commit added the module and To where it removed
// it; otherwise both are set and differ, and which way the version went is
// the reader's to say.
type ModuleChange struct {
	Path string `json:"path"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Emitter receives the events of a run.
//
// An implementation has to be safe for concurrent use: a run maintains
// several repositories at once, and each emits as it goes.
type Emitter interface {
	Emit(Event)
}

// EmitterFunc adapts a function to an [Emitter].
type EmitterFunc func(Event)

// Emit implements [Emitter] by calling f.
func (f EmitterFunc) Emit(ev Event) { f(ev) }

// writer writes events as JSON Lines.
type writer struct {
	mu sync.Mutex
	w  io.Writer
}

// Write returns an [Emitter] writing one JSON object per line to w.
//
// Give it a stream of its own. [Read] survives anything else written there,
// but only by throwing it away, so a producer sharing this stream is losing
// whatever it shared it with.
//
// A write that fails is dropped rather than reported. Emitting is reporting,
// not the work: a run whose progress could not be written down has still
// maintained the repositories, and failing it for that would be the wrong
// trade.
func Write(w io.Writer) Emitter { return &writer{w: w} }

func (e *writer) Emit(ev Event) {
	e.mu.Lock()
	defer e.mu.Unlock()

	b, err := json.Marshal(ev)
	if err != nil {
		return
	}

	_, _ = e.w.Write(append(b, '\n'))
}

// maxStrayReports bounds what one contaminated stream can put in the log. A
// producer writing something other than events is worth seeing, not worth
// drowning in: something piping a whole log file in should cost a handful of
// lines and a count, not a line per line.
const maxStrayReports = 5

// Read reads a JSON Lines stream, calling fn for each event.
//
// The counterpart of [Write], and the half a reporter uses: it is how a
// progress table gets built from a run this process did not perform.
//
// A line that is not an event is skipped and reported, not fatal. Both halves
// matter, and each is there because the other alone was wrong:
//
// Skipped, because a stream is shared whether or not it should be. A clone's
// progress, a warning from a tool the producer shells out to — one stray line
// used to end the read, and with it the whole run's report, for a run that had
// gone perfectly well. Reporting is not the work, and it should not be able to
// throw the work away.
//
// Reported, because the bug this package exists to prevent was contamination
// nobody could see: a logger shared the stream for months, its lines parsed
// into events with no kind, and a consumer dropped them without a word. Silence
// is what let that run. A skipped line is written to the log, which is a
// different stream on purpose.
//
// A line is read whole however long it is. What remains fatal is a stream that
// cannot be read at all, such as a broken pipe, since that is not a stray line
// but a lost one, and a table built from what arrived before it would be
// quietly wrong.
//
// Unknown *fields* are accepted, which is what lets a newer producer add one
// without breaking an older reader.
func Read(r io.Reader, fn func(Event)) error {
	// A line carries a whole event, however long: an error can quote all a
	// test run said, and a reader that gives up on one line loses the rest.
	br := bufio.NewReaderSize(r, 64<<10)

	strays := 0

	for {
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("reading events: %w", readErr)
		}

		if line = bytes.TrimSpace(line); len(line) > 0 {
			ev, err := decode(line)
			if err == nil {
				fn(ev)
			} else {
				strays++

				if strays <= maxStrayReports {
					slog.Warn("not an event, skipped", "line", quoted(line), "why", err)
				}
			}
		}

		if readErr != nil {
			break
		}
	}

	if strays > maxStrayReports {
		slog.Warn("more of the event stream was not events",
			"skipped", strays, "reported", maxStrayReports)
	}

	return nil
}

// maxQuoted is how much of a stray line a warning quotes.
const maxQuoted = 1 << 10

// quoted is as much of line as a warning quotes: a stray line can be as long
// as any other.
func quoted(line []byte) string {
	if len(line) <= maxQuoted {
		return string(line)
	}

	return fmt.Sprintf("%s… (%d bytes)", line[:maxQuoted], len(line))
}

// decode turns one line into an event, saying why it is not one where it is
// not: whether it failed to parse at all, or parsed into something carrying no
// kind this package knows.
func decode(line []byte) (Event, error) {
	var ev Event
	if err := json.Unmarshal(line, &ev); err != nil {
		return Event{}, err
	}

	if !ev.Kind.Valid() {
		return Event{}, fmt.Errorf("kind %q is not one this package knows", ev.Kind)
	}

	return ev, nil
}

// Emit sends an event, stamping it with the time, and does nothing where
// there is no emitter — so a caller that does not want reporting passes nil.
//
// Use this rather than calling [Emitter.Emit] directly: it is the one place
// the timestamp is filled in, and an event without one is not much use to
// whoever reads the stream later. The runner emits the repository and task
// events through it; the run-level pair is its caller's to send, since a
// runner only ever sees one repository.
//
// An emitter is passed to a run rather than held by it, because one runner
// serves every repository in a run and, through the lint lock, every
// concurrent run in the process. Held, it would be shared mutable state, and
// two runs with two progress tables would race for it.
func Emit(events Emitter, ev Event) {
	if events == nil {
		return
	}

	ev.Time = time.Now().UTC()

	events.Emit(ev)
}

// Result reconstructs the outcome of one repository from its RepoDone event,
// so a consumer across a process boundary gets what the run itself had.
//
// A failure comes back as an error whose message is the original verbatim and
// which matches [ErrRemote], so a table renders what the run said while a
// consumer can still tell the failure was reported rather than raised here.
func (ev Event) Result() Result {
	owner, name, _ := splitKey(ev.Repo)

	res := Result{
		Owner:        owner,
		Name:         name,
		Coverage:     ev.Coverage,
		PrevCoverage: ev.PrevCoverage,
		Commits:      ev.Commits,
		Pushed:       ev.Pushed,
	}

	if ev.Err != "" {
		res.Err = remoteError{msg: ev.Err}
	}

	return res
}
