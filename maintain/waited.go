package maintain

import (
	"context"
	"time"
)

type waitsKey struct{}

// withWaits has [waited] add to total, the wait of the step under way.
func withWaits(ctx context.Context, total *time.Duration) context.Context {
	return context.WithValue(ctx, waitsKey{}, total)
}

// waited records that the step under way waited d for its turn. Outside a run
// there is nothing to add it to.
func waited(ctx context.Context, d time.Duration) {
	if total, ok := ctx.Value(waitsKey{}).(*time.Duration); ok {
		*total += d
	}
}
