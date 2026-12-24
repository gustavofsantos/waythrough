package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/gustavofsantos/waythrough/internal/daemon"
	"github.com/gustavofsantos/waythrough/internal/editor"
	"github.com/gustavofsantos/waythrough/internal/lsp"
)

const (
	// defaultQueryLinger is longer than a session's linger, because every
	// query is a whole session: the servers must outlive the time an agent
	// spends thinking between two commands.
	defaultQueryLinger = 10 * time.Minute
	// defaultQueryTimeout covers a cold index of a large repository.
	defaultQueryTimeout = 5 * time.Minute
	defaultQueryLimit   = 200
	startingRetryPause  = 500 * time.Millisecond
)

// queryOptions are the flags every query command shares.
type queryOptions struct {
	format  outputFormat
	limit   int
	timeout time.Duration
	linger  time.Duration
}

func (options queryOptions) validate() error {
	if options.limit < 0 {
		return fmt.Errorf("--limit must be at least 0, got %d", options.limit)
	}
	if options.timeout <= 0 {
		return fmt.Errorf("--timeout must be more than 0, got %s", options.timeout)
	}
	if options.linger < 0 || options.linger > maxLinger {
		return fmt.Errorf("--linger must be between 0 and %s, got %s", maxLinger, options.linger)
	}
	return nil
}

func newDefinitionCommand() *cobra.Command {
	return newLocationsCommand("def", "get_definition", "Find where a symbol is defined")
}

func newImplementationsCommand() *cobra.Command {
	return newLocationsCommand("impls", "list_implementations",
		"List what implements an interface, a protocol, or a multimethod")
}

func newReferencesCommand() *cobra.Command {
	return newLocationsCommand("refs", "list_references",
		"List every use of a symbol, and its declaration")
}

// newRestartCommand recovers a server that gave up after repeated crashes,
// for example because its binary was not installed yet, or one whose answers
// no longer match the code. The daemon outlives each command, so without
// this the failure would outlive its cause.
func newRestartCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restart SERVER",
		Short: "Restart one language server in this workspace",
		Long: "Restart one configured language server, by name, in the workspace of the " +
			"current directory, and wait until it can answer.\n\n" +
			"Use it after installing a missing server, or when answers no longer match the " +
			"code. Every session that shares the server sees the restart.",
		Example: "  waythrough restart gopls",
		Args:    cobra.ExactArgs(1),
	}
	format := addFormatFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		chosen, err := format()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), defaultQueryTimeout)
		defer cancel()
		workingDirectory, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve working directory: %w", err)
		}
		root, found, err := lsp.CheckoutRoot(ctx, workingDirectory)
		if err != nil {
			return err
		}
		if !found {
			root = workingDirectory
		}
		options := queryOptions{timeout: defaultQueryTimeout, linger: defaultQueryLinger}
		call := daemonCall{tool: "restart_server", arguments: map[string]any{"server": args[0]}}
		var answer restartAnswer
		if err := callDaemonTool(ctx, root, options, call, &answer); err != nil {
			return err
		}
		return answer.write(cmd.OutOrStdout(), chosen)
	}
	return cmd
}

type restartAnswer struct {
	Server string `json:"server"`
	Status string `json:"status"`
}

func (a restartAnswer) write(stdout io.Writer, format outputFormat) error {
	switch format {
	case formatJSON:
		return writeJSON(stdout, a)
	case formatCSV:
		return writeCSV(stdout, []string{"server", "status"}, [][]string{{a.Server, a.Status}})
	case formatText:
	}
	if _, err := fmt.Fprintf(stdout, "%s: %s\n", a.Server, a.Status); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}

// newLocationsCommand builds a command that asks tool about one position and
// prints the locations it answers with.
func newLocationsCommand(name, tool, short string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   name + " FILE:LINE:SYMBOL",
		Short: short,
		Long: short + ". The answer comes from the project's language server, not from text " +
			"search.\n\n" +
			"Give the symbol's name as it appears on that line, or its 1-based column. " +
			"Each result is one line, FILE:LINE:COLUMN: SOURCE, so a result is also a " +
			"position to ask about next.\n\n" +
			"--format json prints {\"locations\": [{\"file\", \"line\", \"column\", " +
			"\"text\"}], \"total\"}. --format csv prints the header file,line,column,text, " +
			"then a row for each result. Both use absolute paths.\n\n" +
			"The first call in a repository starts a background daemon and waits for the " +
			"index. Later calls reuse it.\n\n" +
			"Exit status is 0 when the server answered, even with no results, and 1 on error.",
		Example: "  waythrough " + name + " internal/cli/cli.go:14:Execute\n" +
			"  waythrough " + name + " internal/cli/cli.go:14:6 --format csv",
	}
	var options queryOptions
	format := addFormatFlags(cmd)
	cmd.Flags().IntVar(&options.limit, "limit", defaultQueryLimit,
		"most results to print; 0 prints all")
	cmd.Flags().DurationVar(&options.timeout, "timeout", defaultQueryTimeout,
		"how long to wait for an answer, including the first index")
	cmd.Flags().DurationVar(&options.linger, "linger", defaultQueryLinger,
		"how long a daemon this command starts stays after its last use")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return fmt.Errorf("%s takes one position, such as %s main.go:14:Execute; got %d",
				name, name, len(args))
		}
		var err error
		if options.format, err = format(); err != nil {
			return err
		}
		if err := options.validate(); err != nil {
			return err
		}
		return runLocations(cmd.OutOrStdout(), cmd.ErrOrStderr(), tool, args[0], options)
	}
	return cmd
}

func runLocations(
	stdout, stderr io.Writer, tool, argument string, options queryOptions,
) error {
	ctx, cancel := context.WithTimeout(context.Background(), options.timeout)
	defer cancel()

	workingDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	position, err := parsePosition(ctx, argument, workingDirectory)
	if err != nil {
		return err
	}
	root, err := queryRoot(ctx, position.file, workingDirectory)
	if err != nil {
		return err
	}

	var answer struct {
		Locations []sourceLocation `json:"locations"`
	}
	arguments := map[string]any{
		"file": position.file, "line": position.line, "column": position.column,
	}
	call := daemonCall{tool: tool, arguments: arguments, repeatWhileStarting: true}
	if err := callDaemonTool(ctx, root, options, call, &answer); err != nil {
		return err
	}

	total := len(answer.Locations)
	locations := selectLocations(answer.Locations, options.limit)
	if err := addSourceText(ctx, locations); err != nil {
		return err
	}
	switch options.format {
	case formatJSON:
		return writeLocationsJSON(stdout, locations, total)
	case formatCSV:
		return writeLocationsCSV(stdout, stderr, locations, total)
	case formatText:
	}
	return writeLocationsText(stdout, stderr, locations, total, workingDirectory)
}

// queryRoot picks the workspace whose daemon answers for file: the file's
// own checkout, so that every directory an agent works from reaches one
// daemon. A file in no checkout, such as a module cache's, goes to the
// project the agent is in, whose server knows how the project uses it. A
// dependency that is itself a git clone counts as a checkout of its own.
func queryRoot(ctx context.Context, file, workingDirectory string) (string, error) {
	for _, directory := range []string{filepath.Dir(file), workingDirectory} {
		root, found, err := lsp.CheckoutRoot(ctx, directory)
		if err != nil {
			return "", err
		}
		if found {
			return root, nil
		}
	}
	return workingDirectory, nil
}

// daemonCall is one MCP tool call. repeatWhileStarting is for a question,
// which is safe to ask again; repeating a restart would restart the server
// that the first call is still waiting for.
type daemonCall struct {
	tool                string
	arguments           map[string]any
	repeatWhileStarting bool
	// reportsStarting makes a command say on stderr that it is waiting, and
	// onStarting is how: it is called each time the server is not ready yet.
	reportsStarting bool
	onStarting      func(state string)
}

// callDaemonTool makes one call on root's shared daemon, starting the
// daemon when none runs, and decodes its answer. The daemon has this
// binary's build, because the build is part of its key, so the tool and its
// answer always have the shape this command expects.
//
// Precondition: ctx has a deadline.
func callDaemonTool(
	ctx context.Context, root string, options queryOptions,
	call daemonCall, answer any,
) error {
	deadline, bounded := ctx.Deadline()
	if !bounded {
		panic("cli: callDaemonTool needs a context with a deadline")
	}
	attachDeadline := time.Now().Add(daemon.AttachTimeout)
	if deadline.Before(attachDeadline) {
		attachDeadline = deadline
	}
	attached, err := attachOrStart(root, attachDeadline, slog.New(slog.DiscardHandler),
		sharedOptions{linger: options.linger})
	if err != nil {
		return err
	}
	defer func() { _ = attached.Conn.Close() }()

	// The handler is installed only now, because attaching does not watch
	// ctx: until here, a signal ends this process at once, as it should.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := mcp.NewClient(&mcp.Implementation{Name: "waythrough-cli", Version: version}, nil)
	transport := &mcp.IOTransport{Reader: sessionReader{attached}, Writer: attached.Conn}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("connect to shared daemon: %w", err)
	}
	defer func() { _ = session.Close() }()

	text, err := callUntilReady(ctx, session, call)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("no answer within --timeout %s; see waythrough status: %w",
				options.timeout, err)
		}
		return err
	}
	if err := json.Unmarshal([]byte(text), answer); err != nil {
		return fmt.Errorf("decode %s answer: %w", call.tool, err)
	}
	return nil
}

// callUntilReady repeats a call whose server is still starting, so that a
// cold index makes a command slow rather than makes it fail. Every other
// error is an answer and returns at once.
//
// The loop ends with ctx. The daemon holds each call for its own readiness
// timeout before it answers that a server is starting; the pause keeps the
// loop from spinning should a server's own error ever carry the same words.
func callUntilReady(
	ctx context.Context, session *mcp.ClientSession, call daemonCall,
) (string, error) {
	tool := call.tool
	for {
		result, err := session.CallTool(ctx,
			&mcp.CallToolParams{
				Meta: mcp.Meta{editor.ReportWaitingMeta: true},
				Name: tool, Arguments: call.arguments,
			})
		if err != nil {
			return "", fmt.Errorf("call %s: %w", tool, err)
		}
		if len(result.Content) != 1 {
			return "", fmt.Errorf("%s answered with %d parts, want 1", tool, len(result.Content))
		}
		content, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			return "", fmt.Errorf("%s answered with %T, want text", tool, result.Content[0])
		}
		if !result.IsError {
			return content.Text, nil
		}
		if !call.repeatWhileStarting || !strings.Contains(content.Text, lsp.StillStarting) {
			return "", errors.New(content.Text)
		}
		if call.onStarting != nil {
			call.onStarting(startingText(content.Text))
		}
		select {
		case <-ctx.Done():
			return "", errors.New(content.Text)
		case <-time.After(startingRetryPause):
		}
	}
}

// sessionReader reads a session through the buffer that may hold bytes sent
// right after the greeting, and closes the connection beneath it.
type sessionReader struct{ session daemon.Session }

func (r sessionReader) Read(buffer []byte) (int, error) {
	//nolint:wrapcheck // The MCP transport compares this error with io.EOF.
	return r.session.Reader.Read(buffer)
}

func (r sessionReader) Close() error {
	if err := r.session.Conn.Close(); err != nil {
		return fmt.Errorf("close daemon session: %w", err)
	}
	return nil
}
