package maintain

import "context"

// measuredKey is where a run keeps the coverage it last measured, for the
// tasks it runs.
type measuredKey struct{}

// withMeasuredCoverage hands the tasks of a run the coverage it measures, as
// it measures it: coverage is the run's own figure, which each test after a
// task moves on.
func withMeasuredCoverage(ctx context.Context, coverage *float64) context.Context {
	return context.WithValue(ctx, measuredKey{}, coverage)
}

// MeasuredCoverage is the coverage the run measured going in, before any task
// changed the code, for a task that reports it, such as one writing a
// coverage badge: the tests run again only once the tasks are done. Outside a
// run, or before its first measurement, there is none, and the task falls back
// to the figure recorded before the run.
func MeasuredCoverage(ctx context.Context) (float64, bool) {
	coverage, ok := ctx.Value(measuredKey{}).(*float64)
	if !ok {
		return 0, false
	}

	return *coverage, true
}
