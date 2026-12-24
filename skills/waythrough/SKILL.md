---
name: waythrough
description: Navigate and change code through the Waythrough MCP tools, which answer from the project's language servers instead of from text search. Use when you need to find where a symbol is defined, every place it is used, who calls a function or what it calls, which argument a call takes, the edits a rename needs, or the errors in a file, in any language the user configured Waythrough for. Use it before grepping for a symbol's usages or reading files to trace one.
allowed-tools: mcp__waythrough__get_definition, mcp__waythrough__list_references, mcp__waythrough__signature_help, mcp__waythrough__get_call_hierarchy, mcp__waythrough__rename_symbol, mcp__waythrough__get_diagnostics, mcp__waythrough__restart_server, mcp__waythrough__get_status
---

# Waythrough

Waythrough runs the project's language servers and answers through MCP tools
(`mcp__waythrough__get_definition`, ...). They resolve symbols the way an IDE
does. Text search only matches strings. It cannot tell a definition from a
comment, a method from a field with the same name, or one package's `New`
from another's.

If the tools are not connected but you have a shell, ask with the commands
below, which use the same servers. If `waythrough` is not installed either,
tell the user and continue with text search.
Waythrough connects to Claude Code with this command:

```sh
claude mcp add --scope user waythrough -- waythrough serve --shared
```

## Ask from a shell

```sh
waythrough def path/to/file.go:14:Name     # where Name, on line 14, is defined
waythrough refs path/to/file.go:14:Name    # every use, and the declaration
```

Each result is `FILE:LINE:COLUMN: SOURCE`, which is also a position to ask
about next. `def`, `refs`, `status`, `doctor`, `restart`, and `validate` take
`--format text`, `json`, or `csv`. Text is the shortest. Choose `json` or
`csv` to process the results with another program. `WAYTHROUGH_FORMAT` sets
the default. Notes and errors are text on stderr, so read stderr as well: it
says when `--limit` left results out.

## Set up or repair the configuration

1. `waythrough help config` describes every field, with an example.
2. `waythrough init --server gopls` writes a starter file, if there is none.
3. `waythrough doctor path/to/file.go` starts the server for that file. Each
   line is `ok`, `warn` or `FAIL`, with the cause: a field name, a missing
   command, or what the server wrote before it exited. It exits 1 on `FAIL`.
4. Fix what it names and run it again. It always tests the file as it is now.

Read the `warn` lines too. A server that rejects a setting, or cannot load the
project's dependencies, still starts, and then its answers are incomplete.

## Pick the tool by the question

| Question | Tool | Extra arguments |
| --- | --- | --- |
| Where is this defined? | `get_definition` | |
| Where is this used? | `list_references` | |
| Who calls this, or what does it call? | `get_call_hierarchy` | `direction`: `incoming` or `outgoing` |
| Which argument goes here? | `signature_help` | |
| What must change to rename this? | `rename_symbol` | `new_name` |
| What is wrong in this file? | `get_diagnostics` | none: takes only `file` |
| Did a call fail or answer slowly? | `get_status` | none: takes no arguments |
| Do the answers no longer match the code? | `restart_server` | none: takes only `server` |

Every tool in the first five rows takes `file`, `line` and `column`.

Search text to find a name. Use these tools to learn what the name means.
For example, to find the callers of `parseHeader`, grep once to find its
definition, then call `get_call_hierarchy` on it. Do not grep for
`parseHeader(` and read every hit.

## Give a position

- Pass `file` as an absolute path. A relative path works only inside a git
  checkout.
- `line` and `column` are 1-based. Put them on the symbol itself, not on the
  start of its line. In `func (s *Server) Start(ctx context.Context)`, to
  ask about `Start`, give the column of the `S` in `Start`.
- To find a position, grep with line numbers for the name. Then count the
  characters before the name on that line and add 1. A tab counts as one
  character.
- A file type with no configured language server has no answers here. The
  error says so. Use text search for that file.

## Work with the answers

- **References.** `list_references` includes the declaration. Use it, not a
  text search, to decide whether a change is safe. It finds every use of the
  symbol and nothing that only shares its name.
- **Call hierarchy.** One call returns one level. To trace deeper, call it
  again on the callers you need, and stop when you have answered the
  question. Static hierarchies can miss calls through interfaces, function
  values and reflection, so check those with `list_references`.
- **Rename.** `rename_symbol` returns edits and writes nothing. Apply every
  edit it returns with your editing tools, then call `get_diagnostics` on the
  files you changed. Columns are a byte-offset approximation, so check edits
  on lines with non-ASCII characters before the symbol.
- **Diagnostics.** `get_diagnostics` works with servers that answer for
  diagnostics and with servers that publish them, such as `clojure-lsp`
  and `gopls`. When the call says the server published no diagnostics in
  time, run the project's own build or checks instead.
- Answers come from the files on disk. Save your edits before you ask about
  them.

## When a call fails or is slow

- **"Still starting."** The server is still indexing. Wait a few seconds and
  call again once. If it still fails, call `get_status`.
- **Call `get_status`** when a call fails in a way you do not understand, or
  takes much longer than the others. It shows, for each server, whether it is
  `ready`, still `starting`, or `failed`, and gives a health word, its recent
  failures and latency, and its last error.
  - A server marked `failing` has given up after repeated crashes. Call
    `restart_server` once. If it fails again, tell the user and show them the
    last error.
  - A server marked `degraded` still answers. Read its last error before you
    decide anything.
  - A server marked `idle` has not started yet. A request for one of its
    files starts it.
- **Stale answers.** A definition that points at a line that no longer holds
  the symbol, or references to code you deleted, mean the index is out of
  date. This happens most after a branch switch or a large generated change.
  Call `restart_server` with the server's configured name, which
  `get_status` lists. A restart reaches every session that shares the
  server, so do it only when the answers are wrong.
- You can follow a definition into a dependency, such as a file in the Go
  module cache. The server you used last answers for a file outside every
  git checkout. A file in another project that no root marker claims fails,
  and the error says why.
