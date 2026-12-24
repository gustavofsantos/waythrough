package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// queryView is one answer, ready to print in every format.
type queryView struct {
	header []string
	rows   [][]string
	text   string
	// notes go to stderr in text and CSV. JSON already holds what they say.
	notes []string
}

// projectQuery describes a command that asks the shared daemon one question
// and prints the answer.
type projectQuery struct {
	use, short, long, example string
	arguments                 cobra.PositionalArgs
	timeout                   time.Duration
	linger                    time.Duration
	// addFlags adds the command's own flags, and may be nil.
	addFlags func(cmd *cobra.Command)
	// call builds the tool call, and says which directory or file chooses
	// the workspace.
	call func(ctx context.Context, args []string, directory string) (daemonCall, string, error)
	// view reads the tool's JSON answer.
	view func(answer json.RawMessage, directory string) (queryView, error)
	// verdict turns an answer that was printed into a failure, and may be nil.
	verdict func(answer json.RawMessage) error
}

func (q projectQuery) command() *cobra.Command {
	cmd := &cobra.Command{
		Use: q.use, Short: q.short, Long: q.long, Example: q.example, Args: q.arguments,
	}
	options := queryOptions{}
	format := addFormatFlags(cmd)
	cmd.Flags().DurationVar(&options.timeout, "timeout", q.timeout,
		"how long to wait for an answer, including the first index")
	cmd.Flags().DurationVar(&options.linger, "linger", q.linger,
		"how long a daemon this command starts stays after its last use")
	if q.addFlags != nil {
		q.addFlags(cmd)
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		var err error
		if options.format, err = format(); err != nil {
			return err
		}
		if err := options.validate(); err != nil {
			return err
		}
		return q.run(cmd.OutOrStdout(), cmd.ErrOrStderr(), args, options)
	}
	return cmd
}

func (q projectQuery) run(
	stdout, stderr io.Writer, args []string, options queryOptions,
) error {
	ctx, cancel := context.WithTimeout(context.Background(), options.timeout)
	defer cancel()
	directory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	call, file, err := q.call(ctx, args, directory)
	if err != nil {
		return err
	}
	root, err := queryRoot(ctx, file, directory)
	if err != nil {
		return err
	}
	call.repeatWhileStarting = true
	if call.reportsStarting {
		call.onStarting = func(state string) {
			_, _ = fmt.Fprintln(stderr, printable(state))
		}
	}
	var answer json.RawMessage
	if err := callDaemonTool(ctx, root, options, call, &answer); err != nil {
		return err
	}
	if err := q.print(stdout, stderr, answer, directory, options.format); err != nil {
		return err
	}
	if q.verdict == nil {
		return nil
	}
	return q.verdict(answer)
}

func (q projectQuery) print(
	stdout, stderr io.Writer, answer json.RawMessage, directory string, format outputFormat,
) error {
	if format == formatJSON {
		return writeJSON(stdout, answer)
	}
	view, err := q.view(answer, directory)
	if err != nil {
		return err
	}
	if format == formatCSV {
		err = writeCSV(stdout, view.header, view.rows)
	} else if _, writeErr := io.WriteString(stdout, view.text); writeErr != nil {
		err = fmt.Errorf("write results: %w", writeErr)
	}
	if err != nil {
		return err
	}
	for _, note := range view.notes {
		if _, err := fmt.Fprintln(stderr, note); err != nil {
			return fmt.Errorf("write note: %w", err)
		}
	}
	return nil
}

// positionCall builds the call of a tool that takes one position.
func positionCall(
	tool string, extra func() map[string]any,
) func(context.Context, []string, string) (daemonCall, string, error) {
	return func(
		ctx context.Context, args []string, directory string,
	) (daemonCall, string, error) {
		position, err := parsePosition(ctx, args[0], directory)
		if err != nil {
			return daemonCall{}, "", err
		}
		arguments := map[string]any{
			"file": position.file, "line": position.line, "column": position.column,
		}
		if extra != nil {
			for name, value := range extra() {
				arguments[name] = value
			}
		}
		return daemonCall{tool: tool, arguments: arguments}, position.file, nil
	}
}

// fileCall builds the call of a tool about a file, or about the project
// when no file is given.
func fileCall(tool string) func(context.Context, []string, string) (daemonCall, string, error) {
	return func(_ context.Context, args []string, directory string) (daemonCall, string, error) {
		if len(args) == 0 {
			return daemonCall{tool: tool, arguments: map[string]any{}},
				filepath.Join(directory, "project"), nil
		}
		file := absoluteFile(args[0], directory)
		return daemonCall{tool: tool, arguments: map[string]any{"file": file}}, file, nil
	}
}

func absoluteFile(file, directory string) string {
	if filepath.IsAbs(file) {
		return filepath.Clean(file)
	}
	return filepath.Join(directory, file)
}

func decodeAnswer(answer json.RawMessage, into any) error {
	if err := json.Unmarshal(answer, into); err != nil {
		return fmt.Errorf("decode answer: %w", err)
	}
	return nil
}

// placeText is a location as FILE:LINE:COLUMN, which every command that
// takes a position accepts.
func placeText(directory, file string, line, column int) string {
	return fmt.Sprintf("%s:%d:%d", printablePath(displayFile(directory, file)), line, column)
}

// startingText is the server's own words up to the advice that only makes
// sense to someone who can act on it now.
func startingText(state string) string {
	before, _, _ := strings.Cut(state, "\n")
	if index := strings.Index(before, lsp.StillStarting); index >= 0 {
		return "waiting: " + before[:index+len(lsp.StillStarting)]
	}
	return "waiting: " + before
}
