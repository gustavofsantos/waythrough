package cli

import "github.com/spf13/cobra"

// configReference is what an agent reads to write or repair the file. A test
// checks that its example is valid and names every field.
const configReference = `The configuration file lists the language servers Waythrough runs, and the
files each one answers for. It is ~/.waythrough.yaml, or the absolute path in
WAYTHROUGH_CONFIG. Waythrough has no built-in servers and reads no other file.

Steps that work without a terminal:

  1. waythrough init --server gopls    write a starter file; init --help lists names
  2. waythrough doctor                 check the file and that each command exists
  3. waythrough doctor path/to/a.go    start the server for that file, show its errors
  4. waythrough refs path/to/a.go:12:Name    ask a real question

Repeat step 3 after each change. It always starts a fresh server, so it tests
the file as it is now. Nothing needs a restart after an edit: the next command
uses the new file. A connected MCP session keeps the old one until it
reconnects.

An entry with every field; only name, command, and filetypes are required:

language_servers:
  - name: gopls                  # any unique name; restart takes it
    command: gopls               # on PATH, or an absolute path
    args: ["serve"]              # flags that make it speak LSP over stdio
    filetypes:                   # last extension, with its dot: LSP language id
      .go: go                    # one extension belongs to one server
    root_markers:                # files that mark a project root, best first
      - go.work
      - [go.mod, .git]           # a nested list has equal priority; nearest wins
    env:                         # added to the environment of the server
      GOFLAGS: "-mod=mod"
    initialization_options:      # the server's own settings, in its own format
      buildFlags: ["-tags=integration"]
    hints:                       # what "waythrough hints" warns about in new code
      - pattern: '\.MethodByName\('   # a regular expression (Go syntax), per line
        message: use an interface     # what to write instead
    readiness: progress          # or handshake, for a server that never indexes

When something is wrong:

  command not found          install the server, or give an absolute path
  failed to start            read the stderr output in the error; run the command by hand
  no language server for     add the extension under filetypes
  still starting             it is indexing; pass a longer --timeout
  results are missing        read the server's messages in doctor; check root and
                             initialization_options
  answers are wrong          waythrough restart NAME; if they stay wrong with doctor
                             passing, it may be a Waythrough bug. Running
                             waythrough serve --debug logs each request to stderr.
`

// newConfigTopic has no RunE, so cobra lists it as a help topic, and both
// "waythrough config" and "waythrough help config" print it.
func newConfigTopic() *cobra.Command {
	topic := &cobra.Command{
		Use:   "config",
		Short: "How to write and test the configuration file",
		Long:  configReference,
	}
	return topic
}
