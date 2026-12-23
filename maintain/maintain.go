// Package maintain brings Go repositories up to a standard and keeps them there.
//
// A [Task] is one named unit of work on a repository — format the code, update
// the dependencies, write a licence. A [Runner] applies a sequence of them to a
// repository, committing after each task that changed something and pushing once
// at the end, and reports what happened as a [Result].
//
// The package supplies the machinery and a few tasks general enough to be worth
// sharing; which tasks to run, and in what order, is the caller's decision.
//
// A Runner is safe to share between goroutines maintaining different
// repositories, and serialises the steps that cannot run concurrently.
package maintain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MarkRosemaker/devtool-engine/event"
)

// Spec is the state a repository is expected to be in.
type Spec struct {
	// Description and Topics are pushed to the repository's GitHub metadata.
	Description string
	Topics      []string

	// Coverage is the test coverage recorded by the previous run, used to
	// report the change this run produced.
	Coverage float64

	// CoverageFloor, where set, is the coverage a repository has to stay at
	// once it has reached it: a run that takes it from the floor or above to
	// below fails with [ErrCoverageFell]. One that was below already is left
	// to the caller, since failing every run on it reports nothing new.
	CoverageFloor float64

	// PublicCoverage, where set, is the coverage a public repository has to
	// have: every run of one below it fails with [ErrPublicCoverage]. A
	// private repository is not held to it.
	PublicCoverage float64

	// LintInTests marks a repository whose own test suite invokes the linter.
	// Its tests then have to be serialised along with everything else that
	// lints, or two linters end up running at once.
	LintInTests bool

	// Test, where set, tests the repository in place of its Go tests and
	// returns the coverage figure to record. A repository that is not Go
	// code, such as a Hugo module, supplies its own: a build of its example
	// site, say. It runs wherever the Go tests would.
	Test func(ctx context.Context) (float64, error)

	// Unchanged, where set, reports that nothing in the repository since its
	// last clean run, committed or not, could change what its tests or a
	// [Task.Pure] task finds. Where it holds, the test going in and the pure
	// tasks are skipped, a task's change is committed untested, and the
	// coverage recorded stands. It is asked again before each, since a task
	// can change that.
	Unchanged func(ctx context.Context) bool

	// Pulled marks a repository the caller pulled already this run, to read
	// what it depends on, say. The first attempt does not pull it again; one
	// that starts over, because the remote moved, does.
	Pulled bool
}

// unchanged reports whether spec says the repository is as its last clean run left it.
func (s Spec) unchanged(ctx context.Context) bool {
	return s.Unchanged != nil && s.Unchanged(ctx)
}

// Task is one named unit of work on a repository.
type Task struct {
	// Name identifies the task in logs and is used as its commit message.
	Name string

	// Short is the abbreviated name shown in a progress table, where space is
	// scarce. It falls back to Name when empty.
	Short string

	// Run performs the work. A task that finds nothing to do should make no
	// changes and return nil: an unchanged worktree is what tells the runner
	// there is nothing to commit.
	Run func(ctx context.Context) error

	// Describe names what a commit of this task amounted to, from the files
	// it changed. A task doing several things as one commit uses it to say
	// which of them happened, and those names are what the run reports as
	// committed. Nil, or an empty answer, reports the task's own label.
	Describe func(files []string) []string

	// Repair marks a task that can make a failing repository pass again, such
	// as one rewriting what a new toolchain dropped. Where the test going in
	// fails, the repairs run first, and their changes are committed if the
	// test then passes and discarded if it does not. A repair must find
	// nothing to do on what it has already repaired: it runs again in its
	// place in the sequence, like any other task.
	Repair bool

	// Pure marks a task whose outcome depends only on what [Spec.Unchanged]
	// looks at, such as a linter on code and pins that have not moved, so it
	// is skipped while that holds.
	Pure bool

	// Unchanged, where set, says in place of [Spec.Unchanged] whether a pure
	// task would find nothing new: a linter, say, that does not read the
	// generated code [Spec.Unchanged] has to count.
	Unchanged func(ctx context.Context) bool
}

// unchanged reports whether a pure task would find nothing new.
func (t Task) unchanged(ctx context.Context, spec Spec) bool {
	if t.Unchanged != nil {
		return t.Unchanged(ctx)
	}

	return spec.unchanged(ctx)
}

// label returns the name to show for the task in a progress table.
func (t Task) label() string {
	if t.Short != "" {
		return t.Short
	}

	return t.Name
}

// describe is what a commit of this task reports, given the files it changed.
func (t Task) describe(files []string) []string {
	if t.Describe != nil {
		if names := t.Describe(files); len(names) > 0 {
			return names
		}
	}

	return []string{t.label()}
}

// Sequence produces the tasks to run against a repository.
//
// It is called once per repository so that tasks can close over the repository
// they act on, given the runner so that tasks needing serialisation can ask for
// it, and given the spec so that a task can render what the run already knows
// about the repository — the coverage figure a README badge shows, say.
type Sequence func(r *Runner, repo Repo, spec Spec) []Task

// Runner applies task sequences to repositories.
//
// The zero value is ready to use. A Runner must be shared, not copied, between
// the goroutines maintaining different repositories: the serialisation it
// provides is only meaningful across a single instance.
type Runner struct {
	// Inert reports that a change to this path cannot alter what the tests
	// do, so a task that only touched such files need not be tested before it
	// is committed, and leaves the coverage last measured standing.
	//
	// The caller supplies it because only the caller knows what it writes:
	// a README, a Makefile and a set of documentation fragments are inert in
	// most repositories and embedded in some. Left nil, nothing is inert and
	// every change is tested, which is the safe reading.
	Inert func(path string) bool

	// lint serialises everything that shells out to golangci-lint. The linter
	// is memory-hungry and does its own parallelism, so a second concurrent
	// invocation slows both down rather than finishing sooner.
	lint sync.Mutex

	// tests holds a slot for each repository whose tests run, made on first use.
	tests     chan struct{}
	testsOnce sync.Once

	// sleep waits between attempts; nil is [wait]. A test sets it to not wait.
	sleep func(ctx context.Context, d time.Duration) error
}

// maxTests is how many repositories' tests run at once: more slowed each past what its timed tests allow.
const maxTests = 2

// Serialise wraps run so that it holds the lint lock while it executes.
//
// Use it for anything that invokes golangci-lint, directly or otherwise.
func (r *Runner) Serialise(run func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		queued := time.Now()

		r.lint.Lock()
		defer r.lint.Unlock()

		waited(ctx, time.Since(queued))

		return run(ctx)
	}
}

// TestCover measures the repository's test coverage, with [Spec.Test] where
// the spec has one and the repository's Go tests otherwise.
//
// At most [maxTests] repositories' tests run at once; the rest wait their
// turn, or for ctx to end. Repositories whose tests invoke the linter are
// serialised along with the linting tasks, since running their tests means
// running the linter.
func (r *Runner) TestCover(ctx context.Context, repo Repo, spec Spec) (float64, error) {
	queued := time.Now()

	if spec.LintInTests {
		r.lint.Lock()
		defer r.lint.Unlock()
	}

	r.testsOnce.Do(func() { r.tests = make(chan struct{}, maxTests) })

	select {
	case r.tests <- struct{}{}:
		defer func() { <-r.tests }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}

	waited(ctx, time.Since(queued))

	if spec.Test != nil {
		return spec.Test(ctx)
	}

	return repo.GoTestCover(ctx)
}

// Update brings one repository up to standard and reports what happened.
//
// Failures are returned inside the [Result] rather than as an error: one
// repository failing is an outcome to report, not something that should stop a
// run covering many.
//
// A push the remote refuses because its branch moved, with [ErrRemoteMoved],
// such as a pull request merged while the run worked, starts the repository
// again: preparing discards what the run committed and pulls the branch as
// the remote has it. So does a failure that may pass on its own, such as the
// network dropping, after a wait: the repository still holds its place in the
// run, so nothing that depends on it has gone ahead. At most [maxAttempts]
// times in all.
func (r *Runner) Update(
	ctx context.Context, repo Repo, spec Spec, seq Sequence, events Emitter,
) Result {
	Emit(events, Event{Kind: RepoStart, Repo: repo.String()})

	var (
		res Result
		err error
	)

	for attempt := 1; ; attempt++ {
		res = Result{
			Owner:        repo.Owner(),
			Name:         repo.Name(),
			PrevCoverage: spec.Coverage,
		}

		err = r.update(ctx, repo, spec, seq, events, &res)

		// The caller's pull is the first attempt's alone: another starts from the remote as it is now.
		spec.Pulled = false

		if attempt == maxAttempts {
			break
		}

		if errors.Is(err, ErrRemoteMoved) {
			slog.InfoContext(ctx, "the remote's branch moved during the run, starting again from it",
				"repo", repo.String(), "attempt", attempt+1)

			continue
		}

		if !transient(err) {
			break
		}

		slog.WarnContext(ctx, "a failure that may pass, starting the repository again",
			"repo", repo.String(), "attempt", attempt+1, "error", err)

		if r.pause(ctx, time.Duration(attempt)*transientWait) != nil {
			break
		}
	}

	if err != nil {
		res.Err = err

		slog.ErrorContext(ctx, "maintaining repository failed",
			"repo", repo.String(), "error", err)
	} else {
		res.Err = coverageErr(repo, spec, res)
	}

	done := Event{
		Kind:         RepoDone,
		Repo:         repo.String(),
		Coverage:     res.Coverage,
		PrevCoverage: res.PrevCoverage,
		Commits:      res.Commits,
		Pushed:       res.Pushed,
	}

	if res.Err != nil {
		done.Err = res.Err.Error()
	}

	Emit(events, done)

	return res
}

// ErrRemoteMoved marks a push the remote refused because its branch has
// commits the run's has not. A [Repo]'s Push wraps it, as only the Repo knows
// how its host says so.
var ErrRemoteMoved = errors.New("the remote's branch moved during the run")

// maxAttempts is how often [Runner.Update] runs a repository whose remote
// keeps moving, or that keeps failing in a way that may pass: a merge or a
// blip or two during a run is ordinary, more is not.
const maxAttempts = 3

// ErrCoverageFell and ErrPublicCoverage mark a run whose coverage misses
// [Spec.CoverageFloor] or [Spec.PublicCoverage]. Its work is done and pushed;
// the failure is the report.
var (
	ErrCoverageFell   = errors.New("coverage fell below")
	ErrPublicCoverage = errors.New("a public repository needs")
)

// coverageErr is what a run's coverage misses, nil where it misses nothing.
func coverageErr(repo Repo, spec Spec, res Result) error {
	var errs []error

	if fell(spec.CoverageFloor, res.PrevCoverage, res.Coverage) {
		errs = append(errs, fmt.Errorf("%w %g%%: %.1f%% → %.1f%%",
			ErrCoverageFell, spec.CoverageFloor, res.PrevCoverage, res.Coverage))
	}

	if spec.PublicCoverage > 0 && !repo.Private() && res.Coverage < spec.PublicCoverage {
		errs = append(errs, fmt.Errorf("%w %g%% coverage, and this has %.1f%%",
			ErrPublicCoverage, spec.PublicCoverage, res.Coverage))
	}

	return errors.Join(errs...)
}

// fell reports whether coverage went from at or above floor to below it. A
// previous figure of zero is none recorded, so nothing to fall from.
func fell(floor, prev, cur float64) bool {
	return floor > 0 && prev >= floor && cur < floor
}

// steps emits a repository's progress through its sequence.
//
// Everything the runner does is a step, not just the tasks the caller
// configured: preparing, the test before anything changes, the push and the
// test after are most of a repository's time, and a reader watching only the
// tasks watches the fast part and sees nothing during the slow one.
//
// The count is fixed before the first step, so the fraction it reports never
// moves under the reader. Steps that turn out to have nothing to do — a push
// with no commits — are still announced and finished, because "nothing to
// push" is worth reading and because leaving them out would make the count a
// lie.
type steps struct {
	events Emitter
	repo   string
	index  int
	count  int

	// label is the step under way.
	label string

	// waited is how long the step under way has waited its turn so far.
	waited time.Duration
}

func (s *steps) start(label string) {
	s.index++
	s.waited = 0
	s.label = label

	Emit(s.events, Event{
		Kind: TaskStart, Repo: s.repo, Task: label,
		TaskIndex: s.index, TaskCount: s.count,
	})
}

// within announces a step that runs inside the one already under way, keeping
// its parent's position: the test a task triggers is a minute of silence
// otherwise, and it is not a step of the sequence in its own right.
func (s *steps) within(label string) {
	Emit(s.events, Event{
		Kind: TaskStart, Repo: s.repo, Task: label,
		TaskIndex: s.index, TaskCount: s.count,
	})
}

func (s *steps) done(label string) {
	Emit(s.events, Event{
		Kind: TaskDone, Repo: s.repo, Task: label, Waited: s.waited.Seconds(),
		TaskIndex: s.index, TaskCount: s.count,
	})
}

// skipped closes a step that did not run, since the repository is as its last
// clean run left it.
func (s *steps) skipped(label string) {
	Emit(s.events, Event{
		Kind: TaskDone, Repo: s.repo, Task: label, Skipped: true,
		TaskIndex: s.index, TaskCount: s.count,
	})
}

// committed closes a step that committed, naming what the commit carried.
func (s *steps) committed(label string, files []string, modules []event.ModuleChange) {
	Emit(s.events, Event{
		Kind: TaskDone, Repo: s.repo, Task: label, Waited: s.waited.Seconds(),
		Committed: true, Files: files, Modules: modules,
		TaskIndex: s.index, TaskCount: s.count,
	})
}

// failed closes the step that stopped the repository, so the stream names it
// rather than leaving a reader to find it in the error's prose.
func (s *steps) failed(label string, err error) error {
	Emit(s.events, Event{
		Kind: TaskDone, Repo: s.repo, Task: label, Err: err.Error(), Waited: s.waited.Seconds(),
		TaskIndex: s.index, TaskCount: s.count,
	})

	return err
}

// update does the work of [Runner.Update], writing what it learns into res and
// returning the first error that stops it.
//
// Keeping the error path here, as ordinary returns, is what lets Update record
// the failure in exactly one place.
func (r *Runner) update(
	ctx context.Context, repo Repo, spec Spec, seq Sequence, events Emitter, res *Result,
) error {
	tasks := seq(r, repo, spec)

	// The four beyond the tasks: preparing, the test going in, the test of what
	// the tasks changed, and the push.
	st := &steps{events: events, repo: repo.String(), count: len(tasks) + 4}
	ctx = withSteps(ctx, st)

	st.start("prepare")

	if err := r.prepare(ctx, repo, spec); err != nil {
		return st.failed("prepare", err)
	}

	st.done("prepare")

	// Establish that the repository is healthy before changing anything, so a
	// pre-existing failure is not reported against the first task that runs.
	// A repository as its last clean run left it passed then.
	st.start("test")

	var (
		fixed    repaired
		coverage = spec.Coverage
		err      error
	)

	if spec.unchanged(ctx) {
		st.skipped("test")
	} else {
		coverage, err = r.TestCover(ctx, repo, spec)
		if err != nil {
			if fixed, coverage, err = r.repair(ctx, repo, spec, tasks, st, err); err != nil {
				return st.failed("test", err)
			}

			res.Commits = append(res.Commits, fixed.names...)
		}

		st.done("test")
	}

	ctx = withMeasuredCoverage(ctx, &coverage)

	// Each task's change is committed untested, and the suite runs once over
	// all of them at the end (retest), rather than once per task: a slow suite
	// otherwise ran as often as there were tasks that changed something.
	var untested []untestedCommit

	for _, task := range tasks {
		// A repair committed on the way in is told at its own step.
		if slices.Contains(fixed.names, task.label()) {
			st.start(task.label())
			st.committed(task.label(), fixed.files, nil)

			continue
		}

		if task.Pure && task.unchanged(ctx, spec) {
			st.start(task.label())
			st.skipped(task.label())

			continue
		}

		committed, pending, err := r.apply(ctx, repo, spec, task, st)
		if err != nil {
			return err
		}

		res.Commits = append(res.Commits, committed...)

		if pending != nil {
			untested = append(untested, *pending)
		}
	}

	if err := r.retest(ctx, repo, spec, st, untested, &coverage); err != nil {
		return err
	}

	st.start("push")

	if len(res.Commits) > 0 {
		if err := repo.Push(ctx); err != nil {
			return st.failed("push", fmt.Errorf("pushing: %w", err))
		}

		res.Pushed = true

		slog.InfoContext(ctx, "pushed",
			"repo", repo.String(), "commits", res.Commits)

		Emit(events, Event{
			Kind: RepoPushed, Repo: repo.String(), Commits: res.Commits,
		})
	}

	// Not Committed: the push moved commits, it did not make one. RepoPushed
	// above is what says it happened.
	st.done("push")

	res.Coverage = coverage

	slog.InfoContext(ctx, "repository is up to date",
		"repo", repo.String(), "coverage", coverage)

	return nil
}

// prepare gets the repository into a state where tasks can run: metadata in
// sync, worktree clean, and up to date with the remote.
//
// A spec with no description or no topics has nothing to say about them, so
// whatever the host holds is left as it is. Pushing the empty value instead
// would clear a description somebody set by hand on every run.
func (r *Runner) prepare(ctx context.Context, repo Repo, spec Spec) error {
	if spec.Description != "" {
		if err := repo.SetDescription(ctx, spec.Description); err != nil {
			return fmt.Errorf("setting description: %w", err)
		}
	}

	if len(spec.Topics) > 0 {
		if err := repo.SetTopics(ctx, spec.Topics); err != nil {
			return fmt.Errorf("setting topics: %w", err)
		}
	}

	if err := discardLocalChanges(repo); err != nil {
		return err
	}

	if !spec.Pulled {
		if err := repo.Pull(ctx); err != nil {
			return fmt.Errorf("pulling latest changes: %w", err)
		}
	}

	if err := startFromRemote(ctx, repo); err != nil {
		return fmt.Errorf("starting from the remote: %w", err)
	}

	// A repository with no Go module yet cannot be linted or tested, so give it
	// one and carry on: the same run lays down the rest of the scaffolding.
	if ok, err := repo.IsGoRepo(); err != nil {
		return fmt.Errorf("checking for a Go module: %w", err)
	} else if !ok {
		slog.InfoContext(ctx, "not a Go repository yet, initialising it",
			"repo", repo.String())

		return initGoModule(ctx, repo)
	}

	return nil
}

// repaired is what the repairs committed on a repository whose test going in
// failed: the labels of those that changed something, and the commit's files.
type repaired struct {
	names []string
	files []string
}

// repair runs the repairs among tasks on a repository whose test going in
// failed, and tests again. Where the test then passes it commits their
// changes, as one commit, and returns the coverage measured. Where it does
// not, it discards them and returns the failure, with what the repairs left
// failing.
func (r *Runner) repair(
	ctx context.Context, repo Repo, spec Spec, tasks []Task, st *steps, failure error,
) (repaired, float64, error) {
	failure = fmt.Errorf("testing before any changes: %w", failure)

	var (
		fixed repaired
		files []string
	)

	for _, task := range tasks {
		if !task.Repair {
			continue
		}

		st.within("test → " + task.label())

		if err := task.Run(ctx); err != nil {
			return repaired{}, 0, unrepaired(repo, failure, fmt.Errorf("%s: %w", task.Name, err))
		}

		changed, err := repo.GetChangedFiles()
		if err != nil {
			return repaired{}, 0, unrepaired(repo, failure, fmt.Errorf("%s: getting changed files: %w", task.Name, err))
		}

		// Files are compared, not counted: a repair can change only what an
		// earlier one changed, and is then not told apart from it.
		if !slices.Equal(changed, files) {
			fixed.names = append(fixed.names, task.label())
			files = changed
		}
	}

	if len(fixed.names) == 0 {
		return repaired{}, 0, failure
	}

	names := strings.Join(fixed.names, ", ")

	st.within(names + " → test")

	coverage, err := r.TestCover(ctx, repo, spec)
	if err != nil {
		return repaired{}, 0, unrepaired(repo, failure, fmt.Errorf("after %s, still failing: %w", names, err))
	}

	if err := repo.CommitAll(names); err != nil {
		return repaired{}, 0, fmt.Errorf("%s: committing: %w", names, err)
	}

	slog.InfoContext(ctx, "repaired", "repo", repo.String(), "tasks", fixed.names, "files", len(files))

	fixed.files = collapseVendor(files)

	return fixed, coverage, nil
}

// unrepaired discards what the repairs changed and reports the failure going
// in, which stands, with why they did not cure it.
func unrepaired(repo Repo, failure, why error) error {
	if err := discardLocalChanges(repo); err != nil {
		return errors.Join(failure, why, err)
	}

	return fmt.Errorf("%w\n\n%w", failure, why)
}

// apply runs one task and commits what it changed, reporting what the commit
// amounted to, or nothing where there was none. Where it tests, it records the
// coverage it measured in coverage.
//
// A task that leaves the worktree clean had nothing to do, which is the normal
// case once a repository is in good shape.
func (r *Runner) apply(
	ctx context.Context, repo Repo, spec Spec, task Task, st *steps,
) (committed []string, pending *untestedCommit, err error) {
	st.start(task.label())

	// Read before the task runs, so a commit can say which modules it moved.
	goMod := readGoMod(repo.Fs())

	if err := task.Run(ctx); err != nil {
		return nil, nil, st.failed(task.label(), fmt.Errorf("%s: %w", task.Name, err))
	}

	files, err := repo.GetChangedFiles()
	if err != nil {
		return nil, nil, st.failed(task.label(),
			fmt.Errorf("%s: getting changed files: %w", task.Name, err))
	}

	if len(files) == 0 {
		st.done(task.label())

		return nil, nil, nil
	}

	modules := moduleChanges(goMod, readGoMod(repo.Fs()))

	if err := repo.CommitAll(task.Name); err != nil {
		return nil, nil, st.failed(task.label(),
			fmt.Errorf("%s: committing: %w", task.Name, err))
	}

	slog.InfoContext(ctx, "committed",
		"repo", repo.String(), "task", task.Name, "files", len(files))

	// A task that rewrote only inert files has nothing to break, nor one that
	// left the repository as its last clean run did in all that matters.
	if r.relevant(spec, files) && !spec.unchanged(ctx) {
		rev, err := head(ctx, repo)
		if err != nil {
			return nil, nil, st.failed(task.label(), fmt.Errorf("%s: %w", task.Name, err))
		}

		pending = &untestedCommit{task: task, rev: rev, files: files, modules: modules}
	}

	st.committed(task.label(), collapseVendor(files), modules)

	return task.describe(files), pending, nil
}

// untestedCommit is a task's commit the tests have not run on yet.
type untestedCommit struct {
	task    Task
	rev     string
	files   []string
	modules []event.ModuleChange
}

// retest runs the tests once over what the tasks committed, and takes their
// figure. Where they fail, it finds the first commit they fail on, testing
// each in turn, and blames that task, so a task that breaks the build is
// reported against it and its damage is never pushed.
func (r *Runner) retest(
	ctx context.Context, repo Repo, spec Spec, st *steps, untested []untestedCommit, coverage *float64,
) error {
	st.start("retest")

	if len(untested) == 0 {
		st.skipped("retest")

		return nil
	}

	measured, err := r.TestCover(ctx, repo, spec)
	if err == nil {
		*coverage = measured

		st.done("retest")

		return nil
	}

	culprit, err := r.culprit(ctx, repo, spec, st, untested, err)
	if err != nil {
		return st.failed("retest", err)
	}

	// The changes are what to look at first, and the next run discards them,
	// so the failure is the only place they are still told — ahead of the
	// test output, which can run to hundreds of lines.
	return st.failed(culprit.task.label(), fmt.Errorf("%s: testing after changes:\n%s\n%w",
		culprit.task.Name, describeChanges(culprit.files, culprit.modules), culprit.err))
}

// blamed is the commit the tests first fail on, and how.
type blamed struct {
	untestedCommit
	err error
}

// culprit tests each untested commit but the last, which failed already, in
// order, and returns the first that fails. The worktree is left at the last.
func (r *Runner) culprit(
	ctx context.Context, repo Repo, spec Spec, st *steps, untested []untestedCommit, last error,
) (blamed, error) {
	tip := untested[len(untested)-1]

	for _, c := range untested[:len(untested)-1] {
		st.within("retest → " + c.task.label())

		if err := checkout(ctx, repo, c.rev); err != nil {
			return blamed{}, err
		}

		if _, err := r.TestCover(ctx, repo, spec); err != nil {
			return blamed{c, err}, checkout(ctx, repo, tip.rev)
		}
	}

	return blamed{tip, last}, checkout(ctx, repo, tip.rev)
}

// head is the commit the repository is at.
func head(ctx context.Context, repo Repo) (string, error) {
	out, err := repo.ExecCommand(ctx, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("reading the commit: %w", err)
	}

	return strings.TrimSpace(string(out)), nil
}

// checkout moves the branch and worktree to rev.
func checkout(ctx context.Context, repo Repo, rev string) error {
	if _, err := repo.ExecCommand(ctx, "git", "reset", "-q", "--hard", rev); err != nil {
		return fmt.Errorf("checking out %s: %w", rev, err)
	}

	return nil
}

// relevant reports whether a set of changed files is worth testing over.
//
// A repository whose own test suite runs the linter is the exception with no
// exceptions: the linter reads configuration, documentation and whatever else
// it is pointed at, so nothing there can be called inert.
func (r *Runner) relevant(spec Spec, files []string) bool {
	if r.Inert == nil || spec.LintInTests {
		return true
	}

	for _, path := range files {
		if !r.Inert(path) {
			return true
		}
	}

	return false
}

// pause waits d before a repository runs again, or until ctx is done.
func (r *Runner) pause(ctx context.Context, d time.Duration) error {
	if r.sleep != nil {
		return r.sleep(ctx, d)
	}

	return wait(ctx, d)
}
