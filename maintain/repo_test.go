package maintain

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/spf13/afero"
)

// fakeRepo is a [Repo] for tests: a filesystem, some facts about itself, and
// a record of what was asked of it.
//
// This type is the point of Repo being an interface. Before it, a test had to
// build a real repository from the library the engine embedded, which is why
// nothing here tested [Runner] at all and why the task tests ran against a
// filesystem the run never actually hands them.
type fakeRepo struct {
	fs      afero.Fs
	private bool

	// dirty says the worktree has uncommitted changes. A test's task sets
	// it, a commit or a reset clears it — the same shape as a real worktree,
	// which is what the runner's decisions are actually reading.
	dirty bool

	coverage float64

	// changed is what GetChangedFiles reports while the worktree is dirty,
	// so a test can say which files a task touched and not only that it did.
	changed []string

	// testErr is what the tests report on a change made while it is set,
	// dirty or committed, so a test can have a task's changes break them.
	testErr error

	// broken says, for each commit after the first, whether the tests fail on
	// it, and head is the commit the worktree is at: a history the runner can
	// move through to find which commit broke them.
	broken []bool
	head   int

	// calls records every method with an effect, in the order it was called.
	calls []string

	// fail makes the call of that name fail with its error, after recording it.
	fail map[string]error

	// pushErrs are what the pushes return, one each, in order; then none.
	pushErrs []error

	// notGo says the repository has no Go module yet.
	notGo bool

	// stuck says a reset leaves the worktree as dirty as it found it.
	stuck bool

	// ahead is how many commits at head the remote does not have, as a run that stopped before its push leaves; noUpstream says the branch is on no remote.
	ahead      int
	noUpstream bool
}

func (r *fakeRepo) Owner() string  { return "user" }
func (r *fakeRepo) Name() string   { return "gorepo" }
func (r *fakeRepo) String() string { return "user/gorepo" }
func (r *fakeRepo) Private() bool  { return r.private }

func (r *fakeRepo) Fs() afero.Fs {
	if r.fs == nil {
		r.fs = afero.NewMemMapFs()
	}

	return r.fs
}

func (r *fakeRepo) record(name string) { r.calls = append(r.calls, name) }

// call records name and returns the error it is set to fail with, if any.
func (r *fakeRepo) call(name string) error {
	r.record(name)

	return r.fail[name]
}

// ExecCommand answers what the runner asks git about the history, and records the rest.
func (r *fakeRepo) ExecCommand(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "git" && len(args) == 3 && args[0] == "rev-parse" && args[2] == "@{upstream}" {
		if err := r.call("upstream"); err != nil || r.noUpstream {
			return nil, cmp.Or(err, errors.New("no upstream configured"))
		}

		return fmt.Appendf(nil, "c%[1]d\nc%[2]d\n", r.head, r.head-r.ahead), nil
	}

	r.record("exec " + name)

	switch {
	case name == "git" && len(args) == 2 && args[0] == "rev-parse":
		return fmt.Appendf(nil, "c%d\n", r.head), r.fail["rev-parse"]
	case name == "git" && len(args) == 4 && args[0] == "reset":
		r.record("checkout " + args[3])

		if err := r.fail["checkout"]; err != nil {
			return nil, err
		}

		if r.ahead > 0 && args[3] == fmt.Sprintf("c%d", r.head-r.ahead) {
			r.ahead = 0
		}

		_, err := fmt.Sscanf(args[3], "c%d", &r.head)

		return nil, err
	}

	return nil, nil
}

// brokenAt reports whether the tests fail on the commit the worktree is at.
func (r *fakeRepo) brokenAt() bool {
	return r.head > 0 && r.broken[r.head-1]
}

func (r *fakeRepo) Pull(context.Context) error { return r.call("pull") }
func (r *fakeRepo) Push(context.Context) error {
	if err := r.call("push"); err != nil {
		return err
	}

	if len(r.pushErrs) == 0 {
		return nil
	}

	err := r.pushErrs[0]
	r.pushErrs = r.pushErrs[1:]

	return err
}

func (r *fakeRepo) CommitAll(string) error {
	if err := r.call("commit"); err != nil {
		return err
	}

	r.broken = append(r.broken[:r.head], r.brokenAt() || r.testErr != nil)
	r.head++
	r.dirty = false

	return nil
}

func (r *fakeRepo) HardReset() error {
	if err := r.call("reset"); err != nil {
		return err
	}

	r.dirty = r.dirty && r.stuck

	return nil
}

func (r *fakeRepo) Clean() error { return r.call("clean") }
func (r *fakeRepo) GoModInit(context.Context) error {
	if err := r.call("mod init"); err != nil {
		return err
	}

	r.dirty = true
	r.notGo = false

	return nil
}

func (r *fakeRepo) IsGoRepo() (bool, error) { return !r.notGo, r.fail["is go"] }

func (r *fakeRepo) GoTestCover(context.Context) (float64, error) {
	r.record("test")

	if (r.dirty || r.brokenAt()) && r.testErr != nil {
		return 0, r.testErr
	}

	return r.coverage, nil
}

func (r *fakeRepo) SetDescription(context.Context, string) error {
	return r.call("description")
}

func (r *fakeRepo) SetTopics(context.Context, []string) error {
	return r.call("topics")
}

// GetChangedFiles is what the runner reads to decide whether a task did
// anything, so it reports the worktree rather than a fixed answer.
func (r *fakeRepo) GetChangedFiles() ([]string, error) {
	if !r.dirty {
		return nil, nil
	}

	if r.changed != nil {
		return r.changed, nil
	}

	return []string{"changed.go"}, nil
}
