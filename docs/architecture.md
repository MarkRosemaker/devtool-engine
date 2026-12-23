# Architecture

The machinery behind `devtool`: what a run does to one repository, how it
reports, and how the binary keeps itself current. Which tasks run, and what
standard they hold a repository to, is the caller's.

## Packages

| | |
| --- | --- |
| `maintain` | the [`Repo`](../maintain/repo.go) a run works on, the `Task`, and the `Runner` that applies a sequence of them |
| `event` | the event stream between a run and whatever reports on it, and the table built from it |
| `depgraph` | orders repositories by their dependencies and runs them as parallel as that allows |
| `selfupdate` | keeps a `go install`ed binary on its module's latest version |

## A run over one repository

`Runner.Update` takes a repository from wherever it is to the standard the
caller's sequence describes, in steps it reports as it goes:

1. **Prepare.** Push the description and topics the caller gives (an empty
   one leaves the host's as it is), discard whatever an interrupted run left
   in the worktree, and pull, unless the caller pulled already (`Spec.Pulled`).
   That counts for the first attempt only: one that starts over because the
   remote moved pulls. Changes a reset cannot clear stop the run rather than
   being committed as its work. Then the branch goes to the remote's: what an
   earlier run committed and did not push, untested where its test at the end
   failed, is dropped, and the run that follows makes it again. Kept, it would
   fail the test going in and be reported as the remote's own failure. A
   branch on no remote yet stays where it is.
2. **Bootstrap.** A repository with no Go module is given one, committed and
   pushed, and the run carries on: the same run lays down the rest of the
   scaffolding, so development can begin straight away.
3. **Test.** The suite runs once before anything changes, so a failure that
   was already there is not blamed on the first task. The suite is the
   repository's Go tests, unless its `Spec` sets `Test`: a repository that is
   not Go code, such as a Hugo module, brings its own, and its figure is
   recorded as the coverage.

   Where it fails, the sequence's repairs (`Task.Repair`) run first: tasks
   that can cure a repository a new toolchain broke, such as one rewriting a
   template Hugo dropped. The suite runs again, and their changes are
   committed together if it passes. If it does not, they are discarded and
   the failure stands, with what the repairs left failing. A run never gets
   past a failing test going in, and a repair is no exception: it is kept
   only where it is the cure. On a repository that passes, a repair runs in
   its place in the sequence like any task, so a repair that breaks one is
   blamed as any task would be. One that has already run is not run again;
   its step reports its commit.

   Where `Spec.Unchanged` reports the repository as its last clean run left
   it, in all that could change what its tests find, the suite is skipped:
   it passed on that code, and the coverage recorded stands.
4. **Tasks.** Each task that changes something is committed on its own,
   untested. A task that changed nothing leaves no commit. A `Task.Pure`
   task, whose outcome depends only on what `Spec.Unchanged` looks at, such
   as a linter, is skipped while it holds, or while its own `Task.Unchanged`
   does where it brings one. It is asked afresh before each, so once a task
   changes something that matters, everything after it runs. A task can tell
   the parts of its work apart with `Part`, each a `task_start` and
   `task_done` inside its step.
5. **Retest.** The suite runs once over everything the tasks committed, and
   its figure is the coverage. A commit of files `Runner.Inert` names, or
   one that left `Spec.Unchanged` holding, is not counted, and with nothing
   else the step is skipped. Where the suite fails, each counted commit but
   the last is tested in turn, and the first it fails on is blamed: the run
   fails with that task's name, what its commit changed and the test output,
   and nothing is pushed. Testing once rather than after each task is what
   keeps a slow suite from running as often as there are tasks.
6. **Push,** once, if anything was committed. Where the remote refuses it
   because its branch moved during the run, as when a pull request is merged
   meanwhile, the `Repo`'s `Push` wraps `ErrRemoteMoved` and the repository
   starts again from step 1: preparing discards what the run committed and
   pulls the branch as the remote has it. Three runs in all, then the refusal
   is the result. The stream still has one `repo_start` and one `repo_done`.

A failure is an outcome, not an error: it comes back in the `Result` and in
the run's `repo_done`, so one repository failing does not stop a run over
many. Every step names itself in the error it fails with.

A failure that may pass on its own (`transient.go`), such as the network
dropping, a host answering 5xx or git cut off halfway, starts the repository
again from step 1 after a wait of 30 seconds, then a minute, within the same
three runs. A failing test is never one, whatever its output says. The
repository still holds its place in the run while it waits, so nothing that
depends on it has gone ahead.

The coverage figure is the last one measured, which ran on exactly the code
that was pushed. Two optional checks act on it after a successful run:
`Spec.CoverageFloor` fails a run that takes coverage from at or above it to
below, and `Spec.PublicCoverage` fails every run of a public repository below
it. Either failure is the report; the work is already pushed.

Each step's `task_done` says what it spent waiting its turn for what the
run shares (`waited`, in seconds): the linter, which `Runner.Serialise` lets
one repository run at a time, and the slots that let two repositories test at
once. The rest of the step's time is work. A skipped step says so
(`skipped`).

A task sees the figure this run measured going in: `MeasuredCoverage(ctx)`
is the coverage of the code before any task changed it. A task that reports
coverage, such as one writing a badge, then shows this run's figure rather
than the one recorded before it. A task run before the first measurement, by
a repair, sees none.

Everything that runs golangci-lint, including the tests of a repository whose
tests lint (`Spec.LintInTests`), holds one lock on the `Runner`, so two
linters never run at once.

At most two repositories' tests run at once (`maxTests`); the rest wait their
turn. A run maintains repositories in parallel, and every suite at once slowed
each so far that tests with a time limit failed. Two at a time finished four
apps' suites about as soon as all four at once, since a suite waits on timers
and servers as much as it computes.

## Self-update

`selfupdate` asks the toolchain for the module's latest version and, where it
is newer than the running build, runs `go install module@version`: the command
that installed the binary in the first place. The version installed is the one
compared against, pinned, never a later `@latest`. A new build takes effect
at the next invocation.

What it rests on:

- **No tags needed.** An untagged module resolves to a pseudo-version naming
  the commit.
- **Private modules work.** It shells out to `go list -m` rather than writing a
  proxy request by hand, so whatever `GOPROXY`, `GOPRIVATE` and git credentials
  the machine has are the ones that apply.
- **The question is asked from outside any module.** Inside one that vendors
  its dependencies the toolchain refuses it ("cannot query module due to
  `-mod=vendor`"), and that is where self-update gets run: from a repository
  somebody is working in, which vendors. `go install pkg@version` ignores the
  current module by design.
- **The proxy caches.** `proxy.golang.org` can name the commit before the
  latest for the best part of an hour after a push. `Updater.Direct` bypasses
  the proxy for this one module, leaving the toolchain download, which only
  the proxy serves, on it. It also carries `GOPRIVATE` across, since setting
  `GONOPROXY` or `GONOSUMDB` overrides it.
- **A local build is left alone,** in either shape the toolchain stamps:
  `(devel)` with no version information, or a commit with `+dirty`.
- **It never goes backwards.** A build newer than the latest published one,
  such as a clean commit not yet merged, is left alone too: installing the
  latest would replace it with an older build.
- **A shadowing copy is named.** `go install` writes to `GOBIN`, or
  `GOPATH/bin`, which need not be what `PATH` finds first; an older copy ahead
  of it is reported, since it is the one that will run.
