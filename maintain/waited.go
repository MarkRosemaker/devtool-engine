package maintain

import (
	"context"
	"time"
)

type stepsKey struct{}

// withSteps lets what runs under ctx report to st: what it waited, and its parts.
func withSteps(ctx context.Context, st *steps) context.Context {
	return context.WithValue(ctx, stepsKey{}, st)
}

// waited records that the step under way waited d for its turn. Outside a run
// there is nothing to add it to.
func waited(ctx context.Context, d time.Duration) {
	if st, ok := ctx.Value(stepsKey{}).(*steps); ok {
		st.waited += d
	}
}

// Part announces a part of the task under way, such as one command of several,
// so its time is told apart from the rest of the step's. Call what it returns
// when the part is done. Outside a run it does nothing.
func Part(ctx context.Context, name string) (done func()) {
	st, ok := ctx.Value(stepsKey{}).(*steps)
	if !ok {
		return func() {}
	}

	label := st.label + " → " + name
	waitedBefore := st.waited

	st.within(label)

	return func() {
		Emit(st.events, Event{
			Kind: TaskDone, Repo: st.repo, Task: label, Waited: (st.waited - waitedBefore).Seconds(),
			TaskIndex: st.index, TaskCount: st.count,
		})
	}
}
