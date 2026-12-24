`devtool-engine` is the machinery behind
[`devtool`](https://github.com/MarkRosemaker/devtool), which keeps many Go
repositories up to one standard. It is for a program that does the same with
tasks of its own, or that shows what such a run is doing, as
[`patchpal`](https://github.com/MarkRosemaker/patchpal) does in a Telegram chat.

Which tasks a run has is not decided here: the engine tests a repository, applies the
tasks it is given, commits what each changed, tests again and pushes, and says
what it does as it goes.

| Package | What it does |
| --- | --- |
| [`maintain`](https://pkg.go.dev/github.com/MarkRosemaker/devtool-engine/maintain) | applies a sequence of tasks to a repository |
| [`event`](https://pkg.go.dev/github.com/MarkRosemaker/devtool-engine/event) | writes and reads the events of a run, and draws a table from them |
| [`depgraph`](https://pkg.go.dev/github.com/MarkRosemaker/devtool-engine/depgraph) | runs work in the order of its dependencies, as parallel as that allows |
| [`selfupdate`](https://pkg.go.dev/github.com/MarkRosemaker/devtool-engine/selfupdate) | keeps a binary installed with `go install` on its latest version |

A run is followed by reading its events, one JSON object per line, such as
those `devtool update --json` writes:

```go
var board *event.Board

err := event.Read(os.Stdin, func(ev event.Event) {
	switch ev.Kind {
	case event.RunStart:
		board = event.NewBoardFor(ev.Repos)
	case event.RepoDone:
		board.Apply(ev)
		fmt.Println(ev.Repo, "is done, pushed:", ev.Pushed)
	}
})
if err != nil {
	log.Fatal(err)
}

fmt.Println(board.Render()) // the outcome of every repository, as an HTML table
```
