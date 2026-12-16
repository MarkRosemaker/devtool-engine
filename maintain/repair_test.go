package maintain

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// brokenOnMain is a repository whose test fails until something cures it,
// as a Hugo module's build fails on a template the new Hugo has dropped.
type brokenOnMain struct {
	repo   *fakeRepo
	broken bool
	tests  int
}

var errDropped = errors.New(".Site.LanguageCode was deprecated")

func (b *brokenOnMain) spec() Spec {
	return Spec{Test: func(context.Context) (float64, error) {
		b.tests++

		if b.broken {
			return 0, errDropped
		}

		return 88, nil
	}}
}

// task is a task that dirties the worktree, curing the repository where cure
// is set, and run counts how often it ran.
func (b *brokenOnMain) task(name string, repair, cure bool, run *int) Task {
	return Task{Name: name, Repair: repair, Run: func(context.Context) error {
		*run++

		if b.broken {
			b.repo.dirty = true
			b.broken = !cure
		}

		return nil
	}}
}

func TestARepairCuresAFailingRepository(t *testing.T) {
	b := &brokenOnMain{repo: &fakeRepo{}, broken: true}
	rec := &recorder{}

	var fixes, updates int

	res := (&Runner{}).Update(t.Context(), b.repo, b.spec(), func(*Runner, Repo, Spec) []Task {
		return []Task{
			b.task("hugo fix", true, true, &fixes),
			{Name: "devtool update", Run: func(context.Context) error { updates++; return nil }},
		}
	}, rec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if !slices.Equal(res.Commits, []string{"hugo fix"}) || !res.Pushed {
		t.Errorf("Commits = %v, Pushed = %v, want the repair committed and pushed", res.Commits, res.Pushed)
	}

	if res.Coverage != 88 {
		t.Errorf("Coverage = %v, want 88, measured on the repaired repository", res.Coverage)
	}

	// Once on the way in, once after the repair: the sequence goes on from a
	// repository the test has already passed.
	if b.tests != 2 {
		t.Errorf("the test ran %d times, want 2", b.tests)
	}

	if fixes != 1 || updates != 1 {
		t.Errorf("the repair ran %d times and the update %d, want each once", fixes, updates)
	}

	var told []string

	for _, ev := range rec.events {
		if ev.Kind == TaskDone && ev.Committed {
			told = append(told, ev.Task)
		}
	}

	if !slices.Equal(told, []string{"hugo fix"}) {
		t.Errorf("commits told = %v, want the repair's, at its own step", told)
	}
}

func TestARepairThatDoesNotCureIsDiscarded(t *testing.T) {
	b := &brokenOnMain{repo: &fakeRepo{}, broken: true}

	var fixes int

	res := (&Runner{}).Update(t.Context(), b.repo, b.spec(), func(*Runner, Repo, Spec) []Task {
		return []Task{b.task("hugo fix", true, false, &fixes)}
	}, nil)

	if !errors.Is(res.Err, errDropped) {
		t.Fatalf("Err = %v, want the failure going in", res.Err)
	}

	msg := res.Err.Error()
	if !strings.HasPrefix(msg, "testing before any changes: ") || !strings.Contains(msg, "after hugo fix, still failing") {
		t.Errorf("Err = %q, want it failing on main, saying what the repair left", msg)
	}

	if slices.Contains(b.repo.calls, "commit") || !slices.Contains(b.repo.calls, "reset") {
		t.Errorf("calls = %v, want the repair's change reset, not committed", b.repo.calls)
	}

	if res.Pushed || b.repo.dirty {
		t.Errorf("Pushed = %v, dirty = %v, want nothing pushed and nothing left", res.Pushed, b.repo.dirty)
	}
}

func TestARepairWithNothingToDoLeavesTheFailure(t *testing.T) {
	b := &brokenOnMain{repo: &fakeRepo{}, broken: true}

	res := (&Runner{}).Update(t.Context(), b.repo, b.spec(), func(*Runner, Repo, Spec) []Task {
		return []Task{{Name: "hugo fix", Repair: true, Run: func(context.Context) error { return nil }}}
	}, nil)

	if got, want := res.Err.Error(), "testing before any changes: "+errDropped.Error(); got != want {
		t.Errorf("Err = %q, want %q", got, want)
	}

	if b.tests != 1 {
		t.Errorf("the test ran %d times, want only on the way in", b.tests)
	}
}

func TestARepairThatFailsIsDiscarded(t *testing.T) {
	b := &brokenOnMain{repo: &fakeRepo{}, broken: true}
	cannot := errors.New("unparsable template")

	res := (&Runner{}).Update(t.Context(), b.repo, b.spec(), func(*Runner, Repo, Spec) []Task {
		return []Task{{Name: "hugo fix", Repair: true, Run: func(context.Context) error {
			b.repo.dirty = true

			return cannot
		}}}
	}, nil)

	if !errors.Is(res.Err, errDropped) || !strings.Contains(res.Err.Error(), "hugo fix: unparsable template") {
		t.Errorf("Err = %v, want the failure going in and the repair's", res.Err)
	}

	if b.repo.dirty {
		t.Error("the failed repair's change was left in the worktree")
	}
}

// TestOnlyRepairsRunOnAFailingRepository: the failure going in stops every
// other task, as before there were repairs.
func TestOnlyRepairsRunOnAFailingRepository(t *testing.T) {
	b := &brokenOnMain{repo: &fakeRepo{}, broken: true}

	var fixes, updates int

	(&Runner{}).Update(t.Context(), b.repo, b.spec(), func(*Runner, Repo, Spec) []Task {
		return []Task{
			b.task("devtool update", false, true, &updates),
			b.task("hugo fix", true, false, &fixes),
		}
	}, nil)

	if updates != 0 || fixes != 1 {
		t.Errorf("the update ran %d times and the repair %d, want only the repair, once", updates, fixes)
	}
}

// TestAHealthyRepositoryRunsItsRepairsAsTasks: a repair that breaks a
// repository whose test passed is reported as any task breaking it.
func TestAHealthyRepositoryRunsItsRepairsAsTasks(t *testing.T) {
	broke := errors.New("the repair broke the build")
	repo := &fakeRepo{testErr: broke}

	res := (&Runner{}).Update(t.Context(), repo, Spec{}, func(*Runner, Repo, Spec) []Task {
		return []Task{{Name: "hugo fix", Repair: true, Run: func(context.Context) error {
			repo.dirty = true

			return nil
		}}}
	}, nil)

	if !errors.Is(res.Err, broke) || !strings.HasPrefix(res.Err.Error(), "hugo fix: testing after changes:") {
		t.Errorf("Err = %v, want the repair blamed as a task", res.Err)
	}
}

func TestARepairWithNothingToDoIsNotNamed(t *testing.T) {
	b := &brokenOnMain{repo: &fakeRepo{}, broken: true}

	var fixes, others int

	res := (&Runner{}).Update(t.Context(), b.repo, b.spec(), func(*Runner, Repo, Spec) []Task {
		return []Task{
			b.task("hugo fix", true, true, &fixes),
			b.task("css fix", true, true, &others),
		}
	}, nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if !slices.Equal(res.Commits, []string{"hugo fix"}) {
		t.Errorf("Commits = %v, want only the repair that changed something", res.Commits)
	}
}
