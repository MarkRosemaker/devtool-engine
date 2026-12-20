package maintain

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// transientMarks are what a failure that may pass on its own says: the
// network, a host that is briefly down, or git cut off halfway. Matched in
// lower case, in the error's text, since most of these arrive as a command's
// output rather than as a value.
var transientMarks = []string{
	"connection reset",
	"connection refused",
	"i/o timeout",
	"tls handshake timeout",
	"no such host",
	"temporary failure in name resolution",
	"could not resolve host",
	"unexpected eof",
	"early eof",
	"rpc failed",
	"the remote end hung up unexpectedly",
	"500 internal server error",
	"502 bad gateway",
	"503 service unavailable",
	"504 gateway timeout",
}

// testFailedMarks are what a failing test run says. A test is a test's
// failure whatever else its output holds, a test of a server that refuses a
// connection included.
var testFailedMarks = []string{"--- FAIL", "\nFAIL\t", "panic: "}

// transient reports whether err may pass on its own, so that running the
// repository again is worth it.
func transient(err error) bool {
	if err == nil {
		return false
	}

	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}

	msg := err.Error()
	for _, mark := range testFailedMarks {
		if strings.Contains(msg, mark) {
			return false
		}
	}

	msg = strings.ToLower(msg)
	for _, mark := range transientMarks {
		if strings.Contains(msg, mark) {
			return true
		}
	}

	return false
}

// transientWait is how long [Runner.Update] waits before running a
// repository again after a transient failure, times the attempt that failed:
// long enough for a blip to pass, short beside a run.
const transientWait = 30 * time.Second

// wait waits d, or until ctx is done.
func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
