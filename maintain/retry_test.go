package maintain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// changes is a sequence of one task that changes something every time it
// runs, as an update does on a branch that has not had it yet.
func changes(repo *fakeRepo) Sequence {
	return func(*Runner, Repo, Spec) []Task {
		return []Task{{Name: "update", Run: func(context.Context) error { repo.dirty = true; return nil }}}
	}
}

// errMoved is what a Repo's Push returns where a pull request was merged while
// the run worked.
var errMoved = fmt.Errorf("push failed: %w: non-fast-forward update: refs/heads/main", ErrRemoteMoved)

// TestAMovedRemoteStartsTheRepositoryAgain: a pull request merged while the
// run worked refuses its push; the run pulls the branch as the remote has it
// and does its work again on top, rather than failing the repository.
func TestAMovedRemoteStartsTheRepositoryAgain(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errMoved}}

	res := (&Runner{}).Update(t.Context(), repo, Spec{}, changes(repo), nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if !res.Pushed || !equal(res.Commits, []string{"update"}) {
		t.Errorf("Pushed = %v, Commits = %v, want the one commit, pushed", res.Pushed, res.Commits)
	}

	want := "pull,upstream,test,commit,exec git,test,push,pull,upstream,test,commit,exec git,test,push"
	if got := strings.Join(repo.calls, ","); got != want {
		t.Errorf("calls =\n  %s\nwant\n  %s", got, want)
	}
}

// TestAPullTheCallerMadeIsNotRepeated: a repository its caller pulled is not
// pulled again, until the remote moves and the run starts over from it.
func TestAPullTheCallerMadeIsNotRepeated(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errMoved}}

	res := (&Runner{}).Update(t.Context(), repo, Spec{Pulled: true}, changes(repo), nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	want := "upstream,test,commit,exec git,test,push,pull,upstream,test,commit,exec git,test,push"
	if got := strings.Join(repo.calls, ","); got != want {
		t.Errorf("calls =\n  %s\nwant\n  %s", got, want)
	}
}

// TestARemoteThatKeepsMovingFails: the run starts again a bounded number of
// times, then reports the refusal.
func TestARemoteThatKeepsMovingFails(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errMoved, errMoved, errMoved, errMoved}}

	res := (&Runner{}).Update(t.Context(), repo, Spec{}, changes(repo), nil)
	if !errors.Is(res.Err, ErrRemoteMoved) {
		t.Errorf("Err = %v, want the refusal", res.Err)
	}

	if n := strings.Count(strings.Join(repo.calls, ","), "push"); n != maxAttempts {
		t.Errorf("pushed %d times, want %d", n, maxAttempts)
	}

	if res.Pushed {
		t.Error("reported a push the remote refused")
	}
}

// TestAnotherPushFailureIsNotRetried: only a moved remote is a reason to
// start again; a push failing for any other reason fails the repository.
func TestAnotherPushFailureIsNotRetried(t *testing.T) {
	refused := errors.New("push failed: authentication required")
	repo := &fakeRepo{pushErrs: []error{refused}}

	res := (&Runner{}).Update(t.Context(), repo, Spec{}, changes(repo), nil)
	if !errors.Is(res.Err, refused) {
		t.Errorf("Err = %v, want %v", res.Err, refused)
	}

	if n := strings.Count(strings.Join(repo.calls, ","), "push"); n != 1 {
		t.Errorf("pushed %d times, want once", n)
	}
}

// TestAStartAgainIsOneRepository: the stream says the repository started and
// finished once, however often it was run, so a reader counts it once.
func TestAStartAgainIsOneRepository(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errMoved}}

	var kinds []EventKind

	(&Runner{}).Update(t.Context(), repo, Spec{}, changes(repo), EmitterFunc(func(ev Event) {
		if ev.Kind == RepoStart || ev.Kind == RepoDone {
			kinds = append(kinds, ev.Kind)
		}
	}))

	if len(kinds) != 2 || kinds[0] != RepoStart || kinds[1] != RepoDone {
		t.Errorf("events = %v, want one start and one done", kinds)
	}
}
