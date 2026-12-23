package maintain

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// changing is a task that changes a file, breaking the tests where breaks is set.
func changing(repo *fakeRepo, name string, breaks bool) Task {
	return Task{Name: name, Run: func(context.Context) error {
		repo.dirty, repo.changed = true, []string{name + ".go"}
		if breaks {
			repo.testErr = errors.New("--- FAIL: TestThing")
		}

		return nil
	}}
}

// TestTheTestsRunOnceOverEveryTask: what the tasks changed is tested once, at the end, and blamed on the first task
// whose commit the tests fail on.
func TestTheTestsRunOnceOverEveryTask(t *testing.T) {
	for _, tc := range []struct {
		name      string
		breaks    int // the task that breaks the tests, from 1; none for 0
		wantTests int // going in, the retest, then each commit before the last until one fails
	}{
		{"none breaks them", 0, 2},
		{"the first", 1, 3},
		{"the second", 2, 4},
		{"the last", 3, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeRepo{coverage: 88}
			rec := &recorder{}

			res := (&Runner{}).Update(t.Context(), repo, Spec{}, func(*Runner, Repo, Spec) []Task {
				return []Task{
					changing(repo, "one", tc.breaks == 1),
					changing(repo, "two", tc.breaks == 2),
					changing(repo, "three", tc.breaks == 3),
				}
			}, rec)

			calls := strings.Join(repo.calls, ",")
			if n := strings.Count(calls, "test"); n != tc.wantTests {
				t.Errorf("tested %d times, want %d: %s", n, tc.wantTests, calls)
			}

			if tc.breaks == 0 {
				if res.Err != nil || !res.Pushed || res.Coverage != 88 {
					t.Errorf("res = %+v, want pushed, with the coverage measured at the end", res)
				}

				return
			}

			blamed := []string{"one", "two", "three"}[tc.breaks-1]
			if res.Err == nil || !strings.HasPrefix(res.Err.Error(), blamed+": testing after changes:\nchanged: "+blamed+".go\n") {
				t.Fatalf("err = %v, want %s blamed with what it changed", res.Err, blamed)
			}

			if res.Pushed {
				t.Error("a change that breaks the tests was pushed")
			}

			if done := rec.done()[blamed]; done.Err == "" {
				t.Errorf("%s's task_done carries no failure", blamed)
			}

			// The worktree is left at the last commit, as the tasks left it.
			if repo.head != 3 {
				t.Errorf("left at c%d, want c3", repo.head)
			}
		})
	}
}

// TestNothingToRetest: tasks that changed only inert files, or nothing, leave nothing to test again.
func TestNothingToRetest(t *testing.T) {
	repo := &fakeRepo{}
	rec := &recorder{}

	res := (&Runner{Inert: func(p string) bool { return p == "README.md" }}).Update(t.Context(), repo, Spec{},
		func(*Runner, Repo, Spec) []Task {
			return []Task{{Name: "readme", Run: func(context.Context) error {
				repo.dirty, repo.changed = true, []string{"README.md"}
				return nil
			}}}
		}, rec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if !rec.done()["retest"].Skipped || strings.Count(strings.Join(repo.calls, ","), "test") != 1 {
		t.Errorf("calls %v: want the retest skipped", repo.calls)
	}
}

// TestRetestFailsWhereGitDoes: a commit that cannot be read or checked out fails the run rather than blaming a task.
func TestRetestFailsWhereGitDoes(t *testing.T) {
	for _, call := range []string{"rev-parse", "checkout"} {
		repo := &fakeRepo{fail: map[string]error{call: errors.New("git broke")}}

		res := (&Runner{}).Update(t.Context(), repo, Spec{}, func(*Runner, Repo, Spec) []Task {
			return []Task{changing(repo, "one", true), changing(repo, "two", false)}
		}, nil)
		if !errors.Is(res.Err, repo.fail[call]) || strings.Contains(res.Err.Error(), "testing after changes") {
			t.Errorf("%s: err = %v, want git's failure", call, res.Err)
		}
	}
}

// TestATaskSaysWhetherItIsUnchanged: a pure task's own check stands in for the repository's.
func TestATaskSaysWhetherItIsUnchanged(t *testing.T) {
	repo := &fakeRepo{}
	ran := map[string]bool{}

	task := func(name string, unchanged func(context.Context) bool) Task {
		return Task{Name: name, Pure: true, Unchanged: unchanged, Run: func(context.Context) error {
			ran[name] = true
			return nil
		}}
	}

	yes := func(context.Context) bool { return true }
	no := func(context.Context) bool { return false }

	res := (&Runner{}).Update(t.Context(), repo, Spec{Unchanged: no}, func(*Runner, Repo, Spec) []Task {
		return []Task{task("own says unchanged", yes), task("own says changed", no), task("the repository's", nil)}
	}, nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if ran["own says unchanged"] || !ran["own says changed"] || !ran["the repository's"] {
		t.Errorf("ran %v", ran)
	}
}

// TestATaskTellsItsParts: a part is announced inside its step, with what it waited.
func TestATaskTellsItsParts(t *testing.T) {
	rec := &recorder{}
	r := &Runner{}

	res := r.Update(t.Context(), &fakeRepo{}, Spec{}, func(r *Runner, _ Repo, _ Spec) []Task {
		return []Task{{Name: "update tools", Short: "tools", Run: func(ctx context.Context) error {
			Part(ctx, "get")()

			done := Part(ctx, "lint")
			defer done()

			return r.Serialise(func(context.Context) error { return nil })(ctx)
		}}}
	}, rec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	var got []string

	for _, ev := range rec.events {
		if strings.HasPrefix(ev.Task, "tools") {
			got = append(got, string(ev.Kind)+" "+ev.Task)

			if ev.TaskIndex != 3 {
				t.Errorf("%s %s at %d, want inside its step, 3", ev.Kind, ev.Task, ev.TaskIndex)
			}
		}
	}

	want := []string{
		"task_start tools", "task_start tools → get", "task_done tools → get",
		"task_start tools → lint", "task_done tools → lint", "task_done tools",
	}
	if !slices.Equal(got, want) {
		t.Errorf("events %q\nwant %q", got, want)
	}

	Part(t.Context(), "outside a run")()
}

// TestNothingToRetestWhileUnchanged: a change that leaves the repository as its last clean run did in all that
// matters is not tested again.
func TestNothingToRetestWhileUnchanged(t *testing.T) {
	repo := &fakeRepo{}
	rec := &recorder{}

	res := (&Runner{}).Update(t.Context(), repo, Spec{Unchanged: func(context.Context) bool { return true }},
		func(*Runner, Repo, Spec) []Task { return []Task{changing(repo, "deps", false)} }, rec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if !rec.done()["retest"].Skipped || strings.Contains(strings.Join(repo.calls, ","), "test") {
		t.Errorf("calls %v: want no test at all", repo.calls)
	}
}
