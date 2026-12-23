package maintain

import (
	"context"
	"testing"
)

// TestTasksSeeTheMeasuredCoverage: a task reads the coverage this run measured
// going in, rather than what the run before recorded. The tests run once more,
// after the tasks, so a later task sees that figure too, and the result is
// what the tests measured at the end.
func TestTasksSeeTheMeasuredCoverage(t *testing.T) {
	repo := &fakeRepo{coverage: 82.5}

	var seen []float64

	look := func(name string) Task {
		return Task{Name: name, Run: func(ctx context.Context) error {
			coverage, ok := MeasuredCoverage(ctx)
			if !ok {
				t.Errorf("%s saw no measured coverage", name)
			}

			seen = append(seen, coverage)

			return nil
		}}
	}

	seq := func(*Runner, Repo, Spec) []Task {
		return []Task{
			look("first"),
			// More tests, measured after the tasks.
			{Name: "test more", Run: func(context.Context) error { repo.dirty, repo.coverage = true, 91.0; return nil }},
			look("last"),
		}
	}

	res := (&Runner{}).Update(t.Context(), repo, Spec{Coverage: 70}, seq, nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}

	if len(seen) != 2 || seen[0] != 82.5 || seen[1] != 82.5 || res.Coverage != 91.0 {
		t.Errorf("the tasks saw %v and the run reports %v, want [82.5 82.5] and 91: measured, not the 70 recorded before",
			seen, res.Coverage)
	}
}

func TestNoMeasuredCoverageOutsideARun(t *testing.T) {
	if coverage, ok := MeasuredCoverage(t.Context()); ok {
		t.Errorf("measured %v outside a run", coverage)
	}
}
