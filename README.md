# subako-function-sdk-go

Write Subako function packages in Go with the [official MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk). Each tool you add becomes a function an agent can call.

```go
func main() {
	server := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "repo", Description: "A GitHub repository's stars, forks and open issues."}, repo)
	subakofn.Serve(server)
}
```

- `subakofn.Serve` replaces `server.Run(ctx, &mcp.StdioTransport{})`, which stalls under WASI.
- `net/http` works as usual; requests go through the worker, which applies the function's network and credentials. `subakofn.Do` reaches what net/http cannot, such as volume files as bodies.
- `subakofn.ImageResult` and `subakofn.ImageFile` show the model an image from `/volume`.
- `subakofn.NewEvent` makes an event a session can subscribe to; see [Events](#events).

## Events

A package can also tell a session when something happens, with nobody calling a tool: it offers events in MCP's [Events extension](https://modelcontextprotocol.io/extensions/events/overview), and an agent that is allowed to subscribes its session to one. The official SDK does not serve the extension, so pass the events to `Serve`, which answers them beside the server.

```go
type Watch struct {
	Repo string `json:"repo" jsonschema:"owner/name"`
}

var issueOpened = subakofn.NewEvent("issue.opened", "A new issue is opened in the repository.",
	// Where a subscription starts: the newest issue there is now.
	func(ctx context.Context, w Watch) (string, error) {
		latest, err := latestIssue(ctx, w.Repo)
		return strconv.Itoa(latest), err
	},
	// The issues opened since the one cursor names.
	func(ctx context.Context, w Watch, cursor string) (subakofn.Polled[Issue], error) {
		since, _ := strconv.Atoi(cursor)
		found, err := issuesAfter(ctx, w.Repo, since)
		polled := subakofn.Polled[Issue]{Cursor: cursor}
		for _, issue := range found {
			polled.Events = append(polled.Events, subakofn.Occurred[Issue]{ID: fmt.Sprint(issue.Number), Data: issue})
			polled.Cursor = strconv.Itoa(issue.Number)
		}
		return polled, err
	},
	// Optional: wait 2 minutes after a poll that finds nothing, doubling up to an hour.
).BackingOff(subakofn.Backoff{First: 2 * time.Minute, Longest: time.Hour})

func main() {
	server := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "0.1.0"}, nil)
	// mcp.AddTool(server, ...)
	subakofn.Serve(server, issueOpened)
}
```

- Subako runs `start` once when a session subscribes and keeps the cursor it answers, so a subscription never replays what happened before it. From then on it runs `poll` with the cursor the run before answered, a minute after it unless the package asks for longer with `Polled.PollAgainIn` or `BackingOff`.
- The cursor is all a poll keeps: no volume is mounted. An occurrence's `ID` must be the same every time it is reported, since a poll whose answer was lost is asked again from the same cursor. `Occurred.At` (RFC 3339) says when it happened; left empty, it is when the poll ran.
- Either function runs for 20 seconds at most, and a poll reports at most 20 occurrences; with more waiting, report 20 and the cursor after them with `More: true`.
- An error from `poll` fails that poll, which is asked again later with the same cursor. From `start`, or arguments that do not match the input's schema, it refuses the subscription, and the agent reads its message.
- Every poll is charged, and a subscription goes on until it is ended, so an event that can wait longer between polls should say so.

## Building and uploading

Build and upload, with `subako-package.json` holding `{"abi": 1, "name": ..., "description": ...}`:

```sh
GOOS=wasip1 GOARCH=wasm go build -o dist/module.wasm .
cp subako-package.json dist/
subako function create dist   # or: subako function push <function-id> dist
```

See [examples/github](examples/github). Requires Go 1.25.

## License

Licensed under either of [Apache License, Version 2.0](LICENSE-APACHE) or [MIT license](LICENSE-MIT) at your option.
