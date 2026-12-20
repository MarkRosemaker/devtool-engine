package maintain

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

// timeoutErr is a network error that timed out, as a dial or a read returns.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "dial tcp: lookup github.com" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

func TestTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("push failed: authentication required"), false},
		{fmt.Errorf("pulling: %w", timeoutErr{}), true},
		{errors.New("pulling: read tcp 10.0.0.1:443: read: Connection reset by peer"), true},
		{errors.New("go: github.com/a/b@v1.0.0: reading https://proxy.golang.org/...: 502 Bad Gateway"), true},
		{errors.New("error: RPC failed; curl 92 HTTP/2 stream 5 was not closed cleanly"), true},
		{errors.New("testing before any changes: --- FAIL: TestDial\n    dial: connection refused\nFAIL\texample.com/a\t0.1s"), false},
		{errors.New("go test: panic: dial tcp: i/o timeout"), false},
	} {
		if got := transient(tc.err); got != tc.want {
			t.Errorf("transient(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// waits is a Runner that records the waits it is asked for rather than
// waiting them, and fails a wait once ctx is done.
func waits() (*Runner, *[]time.Duration) {
	var waited []time.Duration

	return &Runner{sleep: func(ctx context.Context, d time.Duration) error {
		waited = append(waited, d)

		return ctx.Err()
	}}, &waited
}

// errBlip is a push cut off by the network.
var errBlip = errors.New("push failed: read tcp: connection reset by peer")

// TestABlipStartsTheRepositoryAgain: a failure that may pass is waited out and
// the repository run again, rather than failed for the whole run.
func TestABlipStartsTheRepositoryAgain(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errBlip}}
	r, waited := waits()

	res := r.Update(t.Context(), repo, Spec{}, changes(repo), nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if !res.Pushed || !slices.Equal(*waited, []time.Duration{transientWait}) {
		t.Errorf("Pushed = %v, waited %v, want pushed after one wait", res.Pushed, *waited)
	}
}

// TestABlipThatLastsFails: the run waits longer each time, a bounded number of
// times, then reports the failure.
func TestABlipThatLastsFails(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errBlip, errBlip, errBlip, errBlip}}
	r, waited := waits()

	res := r.Update(t.Context(), repo, Spec{}, changes(repo), nil)
	if !errors.Is(res.Err, errBlip) {
		t.Errorf("Err = %v, want the blip", res.Err)
	}

	if n := strings.Count(strings.Join(repo.calls, ","), "push"); n != maxAttempts {
		t.Errorf("pushed %d times, want %d", n, maxAttempts)
	}

	if want := []time.Duration{transientWait, 2 * transientWait}; !slices.Equal(*waited, want) {
		t.Errorf("waited %v, want %v", *waited, want)
	}
}

// TestAStoppedRunDoesNotStartAgain: a run that is stopped while it waits
// reports the failure rather than running the repository again.
func TestAStoppedRunDoesNotStartAgain(t *testing.T) {
	repo := &fakeRepo{pushErrs: []error{errBlip}}

	ctx, cancel := context.WithCancel(t.Context())
	r := &Runner{sleep: func(ctx context.Context, _ time.Duration) error {
		cancel() // stopped while it waits: stopped before, the run need not get as far as the push

		return ctx.Err()
	}}

	res := r.Update(ctx, repo, Spec{}, changes(repo), nil)
	if !errors.Is(res.Err, errBlip) {
		t.Errorf("Err = %v, want the blip", res.Err)
	}

	if n := strings.Count(strings.Join(repo.calls, ","), "push"); n != 1 {
		t.Errorf("pushed %d times, want once", n)
	}
}

func TestWaitStopsWithTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := wait(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the run's", err)
	}

	if err := wait(t.Context(), time.Millisecond); err != nil {
		t.Error(err)
	}
}
