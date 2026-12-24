// Package cli implements the waythrough command-line interface.
package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
)

// Execute runs the waythrough CLI with args and returns the process exit
// code. It writes normal output to stdout and errors to stderr.
func Execute(args []string, stdout, stderr io.Writer) int {
	return ExecuteWithInput(args, os.Stdin, stdout, stderr)
}

// ExecuteWithInput runs the CLI with an explicit input stream. The main
// binary uses Execute, while tests and other callers can drive interactive
// commands without replacing the process stdin.
func ExecuteWithInput(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	root := newRootCommand()
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SilenceUsage = true
	root.SilenceErrors = true

	if err := root.Execute(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "waythrough",
		Short: "Waythrough manages configured LSP servers for coding agents",
		Long: "Waythrough answers questions about code from the project's language servers.\n\n" +
			"Ask from a shell, or connect an MCP client to serve. " +
			"Both can share one background daemon per workspace.\n\n" +
			"Before changing a function others depend on, run impact. In a large repository, " +
			"run wait first: it blocks until the servers can answer.\n\n" +
			"To set it up: init --server NAME, then doctor FILE, which starts the server for " +
			"FILE and explains what is wrong. help config describes the file.\n\n" +
			"Commands that print a result take --format text, json, or csv. " + formatVariable +
			" sets the default. Notes and errors are always text, on stderr.",
		Version: version,
	}

	root.AddCommand(newDefinitionCommand())
	root.AddCommand(newReferencesCommand())
	root.AddCommand(newImplementationsCommand())
	root.AddCommand(newImpactCommand())
	root.AddCommand(newSymbolsCommand())
	root.AddCommand(newOutlineCommand())
	root.AddCommand(newCallsCommand())
	root.AddCommand(newCheckCommand())
	root.AddCommand(newHintsCommand())
	root.AddCommand(newWaitCommand())
	root.AddCommand(newRestartCommand())
	root.AddCommand(newInitCommand())
	root.AddCommand(newInstructionsCommand())
	root.AddCommand(newValidateCommand())
	root.AddCommand(newDoctorCommand())
	root.AddCommand(newConfigTopic())
	root.AddCommand(newServeCommand())
	root.AddCommand(newStatusCommand())
	root.AddCommand(newDaemonCommand())

	return root
}
