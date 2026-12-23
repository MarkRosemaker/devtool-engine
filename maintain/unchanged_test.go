package maintain

import (
	"context"
	"strings"
	"testing"
	"time"
)

// done is the TaskDone of each step, by label.
func (r *recorder) done() map[string]Event {
	r.mu.Lock()
	defer r.mu.Unlock()

	done := map[string]Event{}

	for _, ev := range r.events {
		if ev.Kind == TaskDone {
			done[ev.Task] = ev
		}
	}

	return done
}

// TestRunnerSkipsWhileUnchanged: a repository as its last clean run left it is not tested going in, and its pure
// tasks do not run, until a task changes something that matters.
func TestRunnerSkipsWhileUnchanged(t *testing.T) {
	repo := &fakeRepo{coverage: 99}
	unchanged := true
	ran := map[string]bool{}

	task := func(name string, pure bool, change func()) Task {
		return Task{Name: name, Pure: pure, Run: func(context.Context) error {
			ran[name] = true

			if change != nil {
				change()
			}

			return nil
		}}
	}

	rec := &recorder{}

	res := (&Runner{}).Update(t.Context(), repo, Spec{Coverage: 71.7, Unchanged: func(context.Context) bool { return unchanged }},
		func(*Runner, Repo, Spec) []Task {
			return []Task{
				task("update", false, nil),
				task("vet", true, nil),
				task("deps", false, func() { repo.dirty, repo.changed = true, []string{"vendor/x/devtool.json"} }),
				task("lint", true, nil),
				task("code", false, func() { repo.dirty, repo.changed, unchanged = true, []string{"x.go"}, false }),
				task("fix", true, nil),
			}
		}, rec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	for name, want := range map[string]bool{"update": true, "vet": false, "deps": true, "lint": false, "code": true, "fix": true} {
		if ran[name] != want {
			t.Errorf("%s ran: %t, want %t", name, ran[name], want)
		}
	}

	done := rec.done()
	for label, want := range map[string]bool{"test": true, "vet": true, "lint": true, "update": false, "fix": false} {
		if done[label].Skipped != want {
			t.Errorf("%s skipped: %t, want %t", label, done[label].Skipped, want)
		}
	}

	// Only the change that matters is tested: not going in, nor the deps commit that left it unchanged.
	if n := strings.Count(strings.Join(repo.calls, ","), "test"); n != 1 {
		t.Errorf("tested %d times, want 1, for the code task: %v", n, repo.calls)
	}

	if res.Coverage != 99 {
		t.Errorf("Coverage = %v, want 99, measured after the code changed", res.Coverage)
	}
}

func TestRunnerUnchangedKeepsTheCoverage(t *testing.T) {
	repo := &fakeRepo{coverage: 99}

	res := (&Runner{}).Update(t.Context(), repo, Spec{Coverage: 71.7, Unchanged: func(context.Context) bool { return true }},
		noopTasks("update"), nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if strings.Contains(strings.Join(repo.calls, ","), "test") || res.Coverage != 71.7 {
		t.Errorf("calls %v, coverage %v: want no test and the coverage recorded, 71.7", repo.calls, res.Coverage)
	}
}

// TestStepsReportTheirWait: what a step waited for the linter is reported apart from its work, and the next step
// starts from nothing.
func TestStepsReportTheirWait(t *testing.T) {
	r := &Runner{}
	r.lint.Lock()

	go func() {
		time.Sleep(50 * time.Millisecond)
		r.lint.Unlock()
	}()

	rec := &recorder{}

	res := r.Update(t.Context(), &fakeRepo{}, Spec{}, func(r *Runner, _ Repo, _ Spec) []Task {
		return []Task{
			{Name: "lint", Run: r.Serialise(func(context.Context) error { return nil })},
			{Name: "after", Run: func(context.Context) error { return nil }},
		}
	}, rec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	done := rec.done()
	if w := done["lint"].Waited; w < 0.04 || w > 5 {
		t.Errorf("lint waited %vs, want about 0.05", w)
	}

	if w := done["after"].Waited; w != 0 {
		t.Errorf("the step after waited %vs, want none carried over", w)
	}
}

// TestTestsReportTheirWait: a test waiting for a slot reports it.
func TestTestsReportTheirWait(t *testing.T) {
	r := &Runner{}
	r.testsOnce.Do(func() { r.tests = make(chan struct{}, maxTests) })

	for range maxTests {
		r.tests <- struct{}{}
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		<-r.tests
	}()

	rec := &recorder{}

	if res := r.Update(t.Context(), &fakeRepo{}, Spec{}, noopTasks(), rec); res.Err != nil {
		t.Fatal(res.Err)
	}

	if w := rec.done()["test"].Waited; w < 0.04 || w > 5 {
		t.Errorf("the test waited %vs, want about 0.05", w)
	}
}
