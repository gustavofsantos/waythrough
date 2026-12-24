package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gustavofsantos/waythrough/internal/config"
	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// doctorSettle is how long doctor listens after a server is ready. A server
// can report a setting it rejects only after it has answered the handshake.
const doctorSettle = 500 * time.Millisecond

// doctorAnswerMax is what doctor allows, past --timeout, for a ready server
// to take in the file.
const doctorAnswerMax = 30 * time.Second

// errDoctorFailed ends doctor with status 1 once the report has said why.
var errDoctorFailed = errors.New("doctor found problems; see waythrough help config")

func newDoctorCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "doctor [FILE]",
		Short: "Test the configuration, and explain what is wrong",
		Long: "Check the configuration file, and that each server's command exists. With FILE, " +
			"also start the server that answers for FILE, wait until it is ready, and show its " +
			"errors and warnings.\n\n" +
			"The server is a fresh one, apart from any shared daemon, and is stopped at the " +
			"end.\n\n" +
			"Each line is ok, warn, or FAIL. Exit status is 1 when any line is FAIL.\n\n" +
			"--format json prints {\"ok\", \"findings\": [{\"level\", \"subject\", " +
			"\"message\"}]}, and --format csv the header level,subject,message, then a row " +
			"for each finding. A level is ok, warn, or fail.",
		Example: "  waythrough doctor\n  waythrough doctor internal/cli/cli.go",
		Args:    cobra.MaximumNArgs(1),
	}
	timeout := cmd.Flags().Duration("timeout", defaultQueryTimeout,
		"how long to wait for the server to be ready")
	format := addFormatFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if *timeout <= 0 {
			return fmt.Errorf("--timeout must be more than 0, got %s", *timeout)
		}
		file := ""
		if len(args) == 1 {
			file = args[0]
		}
		chosen, err := format()
		if err != nil {
			return err
		}
		return runDoctor(cmd.OutOrStdout(), chosen, file, *timeout)
	}
	return cmd
}

// doctorFinding is the outcome of one check. Subject is what was checked:
// the configuration, a file, or a server by name.
type doctorFinding struct {
	Level   string `json:"level"`
	Subject string `json:"subject"`
	Message string `json:"message"`
}

// doctorReport collects findings and remembers whether one failed. Text is
// printed as it is found, because a server can take minutes to start; the
// other formats are one document, printed by finish. A write error is kept,
// and ends the command as a failure.
type doctorReport struct {
	stdout   io.Writer
	format   outputFormat
	findings []doctorFinding
	failed   bool
	writeErr error
}

func (r *doctorReport) add(level, subject, format string, arguments ...any) {
	finding := doctorFinding{
		Level: level, Subject: subject, Message: fmt.Sprintf(format, arguments...),
	}
	r.findings = append(r.findings, finding)
	if r.format == formatText {
		if level == "fail" {
			level = "FAIL"
		}
		r.writeText(level, finding.Subject+": "+finding.Message)
	}
}

func (r *doctorReport) writeText(label, text string) {
	// Continuation lines are indented, so that every finding starts a line.
	text = strings.ReplaceAll(text, "\n", "\n      ")
	if _, err := fmt.Fprintf(r.stdout, "%-4s  %s\n", label, printableLines(text)); err != nil {
		r.writeErr = err
	}
}

func (r *doctorReport) ok(subject, format string, arguments ...any) {
	r.add("ok", subject, format, arguments...)
}

func (r *doctorReport) warn(subject, format string, arguments ...any) {
	r.add("warn", subject, format, arguments...)
}

func (r *doctorReport) fail(subject, format string, arguments ...any) {
	r.failed = true
	r.add("fail", subject, format, arguments...)
}

// finish prints the formats that are one document, and returns the error
// the command ends with. checkErr is what stopped the checks, if anything
// did: the findings before it are printed all the same.
func (r *doctorReport) finish(checkErr error) error {
	switch r.format {
	case formatJSON:
		r.writeErr = writeJSON(r.stdout, struct {
			OK       bool            `json:"ok"`
			Findings []doctorFinding `json:"findings"`
		}{OK: !r.failed && checkErr == nil, Findings: r.findings})
	case formatCSV:
		rows := make([][]string, len(r.findings))
		for index, finding := range r.findings {
			rows[index] = []string{finding.Level, finding.Subject, finding.Message}
		}
		r.writeErr = writeCSV(r.stdout, []string{"level", "subject", "message"}, rows)
	case formatText:
	}
	switch {
	case checkErr != nil:
		return checkErr
	case r.writeErr != nil:
		return fmt.Errorf("write report: %w", r.writeErr)
	case r.failed:
		return errDoctorFailed
	default:
		return nil
	}
}

func runDoctor(stdout io.Writer, format outputFormat, file string, timeout time.Duration) error {
	report := &doctorReport{stdout: stdout, format: format, findings: []doctorFinding{}}
	return report.finish(diagnose(report, file, timeout))
}

// diagnose runs the checks, and returns an error only when it cannot run one.
func diagnose(report *doctorReport, file string, timeout time.Duration) error {
	cfg, path, err := loadUserConfig()
	if err == nil {
		err = config.Validate(cfg)
	}
	if err != nil {
		report.fail("config", "%s", err)
		return nil
	}
	report.ok("config", "%s", path)

	if file == "" {
		for _, entry := range cfg.LanguageServers {
			checkCommand(report, entry)
		}
		if report.format == formatText {
			report.writeText("next", "waythrough doctor FILE starts the server for FILE")
		}
		return nil
	}

	entry, found := entryForFile(cfg, file)
	if !found {
		report.fail(file, "no language server for extension %q; configured extensions: %s",
			filepath.Ext(file), strings.Join(configuredExtensions(cfg), ", "))
		return nil
	}
	if checkCommand(report, entry) {
		if err := probeServer(report, entry, file, timeout); err != nil {
			return err
		}
	}
	return nil
}

func entryForFile(cfg config.Config, file string) (config.LanguageServer, bool) {
	for _, entry := range cfg.LanguageServers {
		if _, handles := entry.Filetypes[filepath.Ext(file)]; handles {
			return entry, true
		}
	}
	return config.LanguageServer{}, false
}

func configuredExtensions(cfg config.Config) []string {
	var extensions []string
	for _, entry := range cfg.LanguageServers {
		extensions = slices.AppendSeq(extensions, maps.Keys(entry.Filetypes))
	}
	slices.Sort(extensions)
	return extensions
}

func checkCommand(report *doctorReport, entry config.LanguageServer) bool {
	path, err := exec.LookPath(entry.Command)
	if err != nil {
		report.fail(entry.Name, "command not found: %s\nPATH is %s", err, os.Getenv("PATH"))
		return false
	}
	report.ok(entry.Name, "command %s", path)
	return true
}

// probeServer starts entry's server for file in a manager of its own. A
// shared daemon could hold a server started from an earlier configuration,
// or one that already gave up.
func probeServer(
	report *doctorReport, entry config.LanguageServer, file string, timeout time.Duration,
) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout+doctorAnswerMax)
	defer cancel()
	workingDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(workingDirectory, file)
	}
	root, err := queryRoot(ctx, file, workingDirectory)
	if err != nil {
		return err
	}

	manager := lsp.NewManager(root, []config.LanguageServer{entry},
		lsp.WithLogger(slog.New(slog.DiscardHandler)), lsp.WithDemandStart(),
		lsp.WithReadinessTimeout(timeout))
	if err := manager.Start(context.Background()); err != nil {
		return err
	}
	defer func() { _ = shutdownManager(manager) }()
	// Sending a file to a server that stopped reading ignores ctx. Stopping
	// the server is what ends it, so the end of ctx has to do that itself.
	defer context.AfterFunc(ctx, func() { _ = shutdownManager(manager) })()

	server, err := manager.Probe(ctx, entry.Name, file)
	if err != nil {
		report.fail(entry.Name, "%s", err)
	} else {
		select {
		case <-time.After(doctorSettle):
		case <-ctx.Done():
			return fmt.Errorf("doctor: %w", ctx.Err())
		}
		server, err = manager.Probe(ctx, entry.Name, file)
		switch {
		case err != nil:
			report.fail(entry.Name, "stopped answering: %s", err)
		case server.CrashesTotal > 0:
			report.fail(entry.Name, "crashed %d times, and was restarted: %s",
				server.CrashesTotal, server.LastFailure)
		default:
			report.ok(entry.Name, "ready in %s, root %s",
				formatDuration(time.Duration(server.StartupMilliseconds)*time.Millisecond),
				server.Root)
		}
	}
	for _, message := range server.Messages {
		report.warn(entry.Name, "the server says: %s", message)
	}
	return nil
}

// printableLines is printable for text of several lines.
func printableLines(text string) string {
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		lines[index] = printablePath(strings.ReplaceAll(line, "\t", "  "))
	}
	return strings.Join(lines, "\n")
}
