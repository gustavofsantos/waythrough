# Architecture

This document describes the file layout of Waythrough, and how a
request flows through the code. Read
[CONTRIBUTING.md](../CONTRIBUTING.md) first for how to set up your
tools and check a change.

## File layout

| Path | Content |
| --- | --- |
| `cmd/waythrough/` | The `main` package. It only calls `cli.Execute`. |
| `internal/cli/` | The `waythrough` command-line interface: the query commands `def` and `refs`, `restart`, `init`, `doctor`, `instructions`, `validate`, `serve`, `status`, and the hidden `daemon` that `serve --shared` starts. `output_format.go` holds the `--format` choice that every command with a result shares. |
| `internal/config/` | The user configuration schema, loader, validator, and init-only language-server presets. |
| `internal/lsp/` | Process lifecycle for each configured language server, and the LSP client that talks to it. |
| `internal/lsp/fakelsp/` | A small language server built only for `internal/lsp` tests. |
| `internal/daemon/` | Shared mode: the workspace key, the private runtime directory, the locks, the daemon's session registry, its status socket, and the client's attach and proxy. |
| `internal/editor/` | The MCP server. It turns each MCP tool call into an LSP request, and the LSP response back into MCP output. It also serves the `get_status` report and its MCP Apps page. |
| `internal/status/` | The status report that `get_status` and `waythrough status` share, and the health rule that joins its parts. |
| `.claude-plugin/`, `skills/waythrough/` | The Claude Code plugin and its marketplace entry, and the skill that steers Claude to the tools. `internal/cli/plugin_skill_test.go` checks that the skill names every registered tool. |
| `scripts/` | `check.sh`, the check script, and `install-git-hooks.sh`, the hook installer. |
| `.github/workflows/` | The CI workflow and the release workflow. |
| `.tools/` | A gitignored directory. It holds the pinned `golangci-lint` binary. |
| `.goreleaser.yaml` | The GoReleaser config for the release build and the Homebrew tap. |

## How a request flows

1. A coding agent starts `waythrough serve` over stdio, as an MCP
   server.
2. `internal/cli` loads `~/.waythrough.yaml` and validates it through
   `internal/config`. If the file is missing, the command fails and points
   to `waythrough init`. The user file is the complete runtime configuration.
3. `internal/cli` starts an `internal/lsp` manager. Every configured server
   starts on the first request routed to it, once for each project root that
   its root markers find. A file that no marker claims uses the workspace
   root, which is the working directory. A file outside the workspace that
   no marker claims fails. Concurrent first requests for one root share one
   supervisor. An explicit restart before the first file request starts the
   server at the workspace root. Each server gates requests until ready.
4. `internal/cli` builds the MCP server from `internal/editor`. This
   step registers the `get_definition`, `list_references`,
   `rename_symbol`, `signature_help`, `get_call_hierarchy`,
   `get_diagnostics`, `restart_server`, `get_status`, `analyze_impact`,
   `find_symbol`, `list_file_symbols`, `list_implementations`,
   `get_hints`, and `wait_until_ready` tools, and the
   `ui://waythrough/status` page that goes with `get_status`.
5. The MCP server serves tool calls until the agent's session ends.
   `internal/editor` routes each call, by the file extension in the
   call, to the language server that handles it. It sends the LSP
   request through the `internal/lsp` manager, and it turns the LSP
   response into the tool's output shape. File synchronization accepts only
   regular source files up to 16 MiB. LSP response frames have an 8 KiB header
   limit and a 64 MiB body limit. Call hierarchy performs one prepare
   request, then directed requests in batches of at most four for up to 16
   prepared roots. Each directed result has an 8 MiB decoder limit. After the
   server is ready, one 30-second deadline covers file synchronization,
   prepare, and all directed requests. The result is also capped at 4,096
   calls and 16,384 call sites.
   `restart_server` is the one tool that names its language server instead,
   because it acts on a whole server rather than on a file.
6. When `serve` exits, it shuts down every language server the
   manager started.

With `--shared`, the daemon does steps 2 through 6, and each `serve`
relays its stdio to the daemon. See [Shared mode](#shared-mode).

### Request sequence

This sequence shows the runtime path for a navigation request. The same
boundary applies to the other tools, with their LSP method and output shape
changed as appropriate.

```mermaid
sequenceDiagram
  participant D as Developer
  participant A as AI agent
  participant W as Waythrough
  participant M as LSP manager
  participant L as Language server
  participant R as Repository

  D->>A: Ask for a code change
  A->>W: get_definition(file, line, column)
  W->>W: Route by file extension
  W->>M: Request definition
  M->>M: Resolve project root from file
  M->>L: Start on demand or await readiness
  L->>R: Read and index source
  L-->>M: Definition locations
  M-->>W: LSP response
  W-->>A: MCP result
  A->>R: Edit files and run tests
  A-->>D: Explain result and evidence
```

## Readiness

An LSP server's process can start before the server can answer a
request. `internal/lsp` gates on one of two readiness signals, set
per server in `~/.waythrough.yaml`:

- `progress` — the default. The manager waits for every LSP
  `workDoneProgress` token the server opens to close.
- `handshake` — an opt-in for a server with no background indexing.
  The manager treats the server as ready as soon as the
  initialize and initialized handshake completes.

A restart passes the same gate. The manager stops the old process,
starts a new one, and reports ready only when that new process
passes the gate itself.

Each start of a process is one attempt, and the manager numbers
them. A stopped process can still send messages while its
replacement starts, so every readiness signal carries the attempt
that produced it. The manager drops a signal from an attempt it has
already replaced. Without this, a message from the stopped process
would report the replacement ready before that server had indexed
anything.

## Server lifecycle

A configured server runs one instance for each project root that a request
needs, up to four. Each instance has a fixed root. Two worktrees are two
roots, so they never share an index. `pickInstance` in `internal/lsp`
documents the order in which a file finds its instance: a nested module
shares its repository's instance, and a file in no git checkout, such as
a module cache, uses the instance that the last request used. Once an instance starts, one goroutine
owns it through shutdown. An instance has no goroutine until its first file
request. The manager's single-flight gate lets exactly one such request
create the owner.

The owner goroutine starts the process, runs the handshake, and waits for the
process to exit. Then it starts another process, unless the server has exited
more often than the restart limit allows. A server in that state waits for a
restart without releasing its owner.

This has two results. Every process starts on the context `Start`
received, so no single tool call can end a language server when
that call returns. And a restart of a server that gave up needs no
new goroutine.

The lifecycle can also be read as this state machine:

```mermaid
stateDiagram-v2
  [*] --> Idle
  [*] --> Starting: Entry without root markers starts eagerly

  Idle --> Starting: First file request or explicit restart
  Starting --> Ready: Handshake and readiness gate
  Ready --> Starting: Recoverable crash
  Ready --> Starting: restart_server
  Ready --> Failed: Restart budget exhausted
  Starting --> Failed: Startup failures exhausted
  Failed --> Starting: Explicit restart_server

  Ready --> Stopped: serve exits
  Starting --> Stopped: serve exits
  Failed --> Stopped: serve exits
  Stopped --> [*]
```

## Shared mode

`serve --shared` moves steps 2 through 6 of the request flow into a
daemon. One daemon serves each workspace. Each `serve` only attaches to
the daemon and copies bytes between its own stdio and the daemon's
socket. The daemon runs the same `lsp.Manager` and the same
`editor.New` server as a plain `serve`. It serves one MCP session for
each connection, and every session uses the one server.

```mermaid
flowchart LR
  a1["Agent 1"] <-->|stdio| p1["serve --shared"]
  a2["Agent 2"] <-->|stdio| p2["serve --shared"]
  p1 <-->|unix socket| d["waythrough daemon<br/>lsp.Manager + mcp.Server"]
  p2 <-->|unix socket| d
  d --> ls["language servers"]
```

Each daemon has a workspace key. The key is a hash of the `waythrough`
build, the working directory, the configuration bytes, and `PATH`.
`internal/daemon/workspace.go` explains why each input is part of it.
The socket, the two lock files, and the log for each key are in a
private runtime directory. `internal/daemon/runtimedir.go` refuses that
directory unless the current user owns it, it is not a symlink, and no
other user can enter it. Both ends of each connection also check the
peer's uid.

A session attaches in these steps:

1. It dials the key's socket. A daemon answers with one greeting line,
   and it sends that line only after it has counted the session.
2. If no daemon greets, the client takes the key's spawn lock and dials
   again. If still no daemon greets, it starts `waythrough daemon` in
   a new session, with `setsid`, and dials until the daemon greets.
3. One 30-second deadline covers all of these steps.

The daemon holds the key's daemon lock for its whole life. The kernel
releases a `flock` on any exit, so at most one daemon is alive for a key,
and a crash never leaves a stale lock. A new daemon waits on this lock
while its predecessor drains. Only after it takes the lock does it
remove a stale socket or truncate the log.

The registry in `internal/daemon/registry.go` makes the drain decision.
In one hold of its lock, it checks that no session is connected and that
the timer that fired is the current one. In the same hold, it marks the
daemon draining and closes the listener. A daemon therefore never admits
a session after it decides to stop. The client of a draining daemon
reads EOF in place of a greeting, and it attaches again.

```mermaid
stateDiagram-v2
  [*] --> Locking
  Locking --> Listening: daemon lock acquired
  Listening --> Serving: first session
  Listening --> Draining: startup grace expired
  Serving --> Lingering: last session left
  Lingering --> Serving: a session arrived
  Lingering --> Draining: linger expired
  Serving --> Draining: SIGTERM or SIGINT
  Draining --> [*]: servers shut down, lock released
```

The startup grace lasts until the attach deadline of the session that
started the daemon. Another session can attach and leave before that
session dials, and a short linger can then drain the daemon. A daemon
that drains exits cleanly, and every failure exits with an error. A
clean exit therefore tells the session that started the daemon to start
another one, and its deadline bounds how often that can happen.

A session counts as gone when its client's end of the socket closes. If
a call is stuck writing to a language server that stopped reading, the
daemon still uncounts the session five seconds later. Otherwise one
stuck call would keep every server running with no client left. The
stuck call ends when the drain stops that server.

The decrement for each session is registered before any step that can
fail. A client that leaves before its greeting therefore cannot leave a
count that keeps the daemon alive.

Each daemon also listens on a second socket, `<key>.status`. It
answers each connection with one JSON report and a newline, then
closes the connection. `waythrough status` reads every such socket in
the runtime directory, in parallel, with a 2-second deadline. The
status socket is separate from the session socket for two reasons. A
status read never enters the registry, so it can neither stop nor
re-arm the drain timer. And it still answers while the session socket
refuses sessions at its limit. The daemon answers at most four status
connections at once and closes any others unanswered. It closes the
status socket last, after the sessions drain. During those seconds, a
reader sees the daemon as `draining` rather than gone. When no daemon
answers, `status` takes the key's daemon lock without waiting. If it
gets the lock, the daemon was killed, so `status` removes the sockets
it left, as `Listen` would. If another process holds the lock, the
daemon is stopping its language servers, and `status` says so.

`internal/status` defines the report. The status socket and the
`get_status` MCP tool both serve it, so the two can never disagree. A
plain `serve` builds its report from a `status.Source` with no
sessions. A daemon is built in two steps, `daemon.New` and then
`Daemon.Serve`. The MCP server can then take `Daemon.Report` before
the first session arrives, and an agent's `get_status` reports the
sessions it shares its servers with.

`get_status` points to its page through `_meta.ui.resourceUri`, as the
MCP Apps extension specifies. The page, `internal/editor/status_app.html`,
is embedded in the binary. It talks to the host over `postMessage`
JSON-RPC: `ui/initialize`, then the tool result, then `tools/call` for
each refresh. It loads nothing from the network, and it writes every
report value as text. A spec checks both.

The report joins three sources. The registry gives the session counts
and the state. `runtime/metrics` gives the daemon's own goroutines and
memory, without stopping the world. `lsp.Manager.Stats` gives each
server instance. Each instance keeps its counters under a lock of its
own, so recording a request never waits behind a lifecycle transition.
The recent request figures come from a fixed ring of 64 samples.
`internal/lsp/stats.go` defines the health rules.

Two changes keep shared state safe:

- `syncFileOnAttempt` holds a one-slot channel for each attempt. Two
  sessions that sync one file therefore never send `didOpen` twice, and
  never send one version with two texts. The slot is a channel, so a
  caller queued behind a hung server can still give up when its context
  ends.
- `internal/editor/recover.go` turns a panic in a handler into an error
  for that request. Without it, one faulty call would end every session
  in the workspace.

## Impact analysis

`Manager.Impact` in `internal/lsp/impact.go` searches breadth first from a
symbol's definitions. For each level it:

1. searches the text of the checkout once for the names of that level;
2. opens each file that holds one and that the server has not indexed;
3. asks for the references of each symbol, and for the definition of each
   mention in the text that no reference covers. A mention that resolves to
   the symbol is a use the server's references missed. One that resolves to
   something else is dropped. One that resolves to nothing is reported;
4. maps each use to the symbol whose body holds it, which is the next level.

Two shapes need help, because a server gives a name without a body, or a type
without its methods. Clojure's `defmethod` and `defrecord` are examples. The
analysis then takes the declaration above the use, or the nearest word that
implements a method declared elsewhere.

A server can list a call through an interface only under the interface, as
`gopls` does. The text search finds that call too. When it resolves to a method
that the affected one implements, it counts as a use.

Every limit that stops part of the work adds a line to `gaps`: 500 affected
symbols by default and 10,000 at most, 5,000 occurrences of one name, 20,000
occurrences checked, and 1,000 unresolved mentions, of which 10 for each
affected symbol. A file that cannot be searched, a server error, and an edit
made while the analysis runs add one too, so an empty `gaps` means that every
step finished. One request opens at most 2,000 unindexed files, and fails past
that.

`Manager.Hints` in `internal/lsp/hints.go` runs the same analysis one level
deep, for each function declared on a changed line. One that has no user, but a
mention in a string without spaces or in a data file, is a hidden use. It holds
no rule about any language: those are the `hints` patterns of the
configuration. A function whose references are not empty is skipped first. One
request analyzes at most 500 of the others.

`internal/lsp/symbol_index.go` keeps which files each server process is known
to have indexed. References, rename, and call hierarchy use the same step 2.

## Debug logging

`serve --debug` builds one `*slog.Logger` in `internal/cli/debug.go`
and hands it to both `internal/lsp` and `internal/editor`. Without
the flag, that constructor returns a logger over `slog.DiscardHandler`
instead, and every component checks `Enabled` before doing work only
a record would use.

The logger writes to the command's stderr and is refused outright if
handed `os.Stdout`. `serve` speaks MCP over stdio, so stdout carries
JSON-RPC frames and nothing else; one log byte written there
desynchronizes the framing and the session is lost. That is a
programmer mistake rather than a runtime failure, so
`internal/cli/debug.go` panics rather than returning an error.

Three sources feed it:

- `internal/editor/logging.go` installs MCP receiving middleware that
  records each request, its arguments, its duration, and its answer.
  It returns the wrapped handler's result and error untouched.
- `internal/lsp/manager.go` records each server's lifecycle
  transitions.
- `internal/lsp/serverlog.go` turns a language server's own stderr
  into one record per line. Waythrough sets `cmd.Stderr` to
  `io.Discard` when debug logging is off, so a server's output costs
  nothing to ignore.

Both the tool answers and the stderr lines are capped, because
neither a language server's output nor an agent's arguments have a
size Waythrough controls.

Waythrough writes the records to stderr and offers no way to write
them anywhere else. A `--log-file` flag was considered and rejected:
it would be a second way to do what a shell redirect already does,
and two ways to reach one behaviour is one way too many. README.md
shows the redirect.

## Configure language servers

`internal/config/presets.go` provides init-only presets for clojure-lsp,
gopls, typescript-language-server for JavaScript and TypeScript,
rust-analyzer, and pyright-langserver. These five entries form a fixed bound
for the interactive initializer. They are not runtime defaults. Each preset
uses marker priorities derived from Neovim when file names can represent the
policy.

Root discovery checks at most 64 configured markers at each ancestor.
It stops at the filesystem root and observes request cancellation. Concurrent
first requests share one discovery pass. Only a server selected by a tool
call starts and indexes the workspace.

Run `waythrough init` to select presets and create `~/.waythrough.yaml`, then
edit that file to customize startup, root markers, or any other language
server. The next `serve` start reads it as the complete configuration. See
the `language_servers` schema in `internal/config/config.go`.

## Add an MCP tool

Add the tool to `internal/editor/editor.go`, and add the LSP call it
needs to `internal/lsp/manager.go`. Add tests at both levels: an
`internal/lsp` test against `fakelsp`, and an `internal/editor` test
for the tool's input and output shape.
