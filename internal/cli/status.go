package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/gustavofsantos/waythrough/internal/daemon"
	"github.com/gustavofsantos/waythrough/internal/lsp"
	"github.com/gustavofsantos/waythrough/internal/status"
)

const (
	// statusDaemonsMax bounds how many daemons one status command reads.
	// One user runs a daemon per workspace and configuration, so a real
	// count is a handful.
	statusDaemonsMax = 64
	// statusReadTimeout bounds the wait for each daemon. A live daemon
	// answers at once, so a timeout means it is hung, which is itself the
	// answer. Daemons are read in parallel, so one hung daemon costs the
	// command this much, not this much per daemon.
	statusReadTimeout = 2 * time.Second
)

func newStatusCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the running shared daemons, their sessions, and their language servers",
		Long: "Show every daemon that serve --shared started for this user: its workspace, " +
			"its sessions, its health, and for each language server its process, " +
			"startup time, memory, request latency, failures, and crashes.\n\n" +
			"Reading the status never counts as a session, so it never keeps a daemon alive.\n\n" +
			"--format json prints everything. --format csv prints one row for each language " +
			"server, and names a daemon that did not answer on stderr.",
		Args: cobra.NoArgs,
	}
	format := addFormatFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		chosen, err := format()
		if err != nil {
			return err
		}
		return runStatus(cmd.OutOrStdout(), cmd.ErrOrStderr(), chosen)
	}
	return cmd
}

// daemonStatus is what one status read found: a report, or why none came.
type daemonStatus struct {
	key    string
	paths  daemon.Paths
	report status.Report
	err    error
	// staleRemoved means no daemon held the key's lock, so its sockets
	// were left by one that was killed, and this read removed them.
	staleRemoved bool
}

func runStatus(stdout, stderr io.Writer, format outputFormat) error {
	runtimeDir, err := daemon.RuntimeDir()
	if err != nil {
		return err
	}
	keys, omitted, err := daemon.DaemonKeys(runtimeDir, statusDaemonsMax)
	if err != nil {
		return err
	}
	statuses, err := readStatuses(runtimeDir, keys)
	if err != nil {
		return err
	}
	switch format {
	case formatJSON:
		return writeStatusJSON(stdout, statuses, omitted)
	case formatCSV:
		return writeStatusCSV(stdout, stderr, statuses, omitted)
	case formatText:
	}
	return writeStatusText(stdout, statuses, omitted, time.Now())
}

// readStatuses reads every daemon at once, so the command waits for the
// slowest daemon rather than for the sum. len(keys) is at most
// statusDaemonsMax, which bounds the goroutines.
func readStatuses(runtimeDir string, keys []string) ([]daemonStatus, error) {
	statuses := make([]daemonStatus, len(keys))
	for index, key := range keys {
		paths, err := daemon.PathsFor(runtimeDir, key)
		if err != nil {
			return nil, err
		}
		statuses[index] = daemonStatus{key: key, paths: paths}
	}

	deadline := time.Now().Add(statusReadTimeout)
	var reads sync.WaitGroup
	for index := range statuses {
		reads.Add(1)
		go func() {
			defer reads.Done()
			read := &statuses[index]
			read.report, read.err = daemon.ReadStatus(read.paths.Status, deadline)
			if !errors.Is(read.err, daemon.ErrNotRunning) {
				return
			}
			// No daemon listens. Either one was killed and left its sockets,
			// or one is stopping its language servers after closing them;
			// only the second still holds the daemon lock.
			removed, err := daemon.RemoveStaleSockets(read.paths)
			if err != nil {
				read.err = err
				return
			}
			read.staleRemoved = removed
		}()
	}
	reads.Wait()
	return statuses, nil
}

// statusOutput is the JSON form of the status command. Daemons holds each
// report as the daemon sent it.
type statusOutput struct {
	Daemons     []status.Report     `json:"daemons"`
	Unreachable []unreachableDaemon `json:"unreachable"`
	// Omitted counts the daemons past statusDaemonsMax that were not read.
	Omitted int `json:"omitted"`
}

type unreachableDaemon struct {
	Key string `json:"key"`
	Log string `json:"log"`
	// Stale means the daemon was killed and left its sockets behind, and
	// this read removed them.
	Stale bool `json:"stale"`
	// Stopping means the daemon has closed its sockets and is stopping its
	// language servers.
	Stopping bool   `json:"stopping"`
	Error    string `json:"error"`
}

func writeStatusJSON(stdout io.Writer, statuses []daemonStatus, omitted int) error {
	output := statusOutput{
		Daemons:     []status.Report{},
		Unreachable: []unreachableDaemon{},
		Omitted:     omitted,
	}
	for _, read := range statuses {
		if read.err == nil {
			output.Daemons = append(output.Daemons, read.report)
			continue
		}
		notRunning := errors.Is(read.err, daemon.ErrNotRunning)
		output.Unreachable = append(output.Unreachable, unreachableDaemon{
			Key:      read.key,
			Log:      read.paths.Log,
			Stale:    notRunning && read.staleRemoved,
			Stopping: notRunning && !read.staleRemoved,
			Error:    read.err.Error(),
		})
	}
	return writeJSON(stdout, output)
}

// statusCSVHeader names one row for each language server. The columns that
// describe its daemon come first and repeat.
var statusCSVHeader = []string{
	"daemon_root", "daemon_pid", "daemon_state", "daemon_health",
	"server", "root", "status", "health", "pid", "startup_ms", "resident_bytes",
	"open_documents", "requests_total", "requests_failed", "recent_count", "recent_failed",
	"recent_duration_ms_p50", "recent_duration_ms_p95", "recent_duration_ms_max",
	"crashes_in_window", "crash_limit", "last_error", "last_failure",
}

// writeStatusCSV prints the language servers to stdout. A daemon that did
// not answer has none to list, so it goes to stderr rather than go unsaid.
func writeStatusCSV(stdout, stderr io.Writer, statuses []daemonStatus, omitted int) error {
	var rows [][]string
	for _, read := range statuses {
		if read.err != nil {
			continue
		}
		for _, server := range read.report.LanguageServers {
			rows = append(rows, statusCSVRow(read.report, server))
		}
	}
	if err := writeCSV(stdout, statusCSVHeader, rows); err != nil {
		return err
	}
	var notes strings.Builder
	writeUnreadText(&notes, statuses, omitted)
	if _, err := io.WriteString(stderr, notes.String()); err != nil {
		return fmt.Errorf("write status notes: %w", err)
	}
	return nil
}

func statusCSVRow(report status.Report, server lsp.InstanceStats) []string {
	requests := server.Requests
	return []string{
		// ReadStatus refuses a daemon report with no sessions.
		report.Root, strconv.Itoa(report.PID), string(report.Sessions.State),
		string(report.Health),
		server.Name, server.Root, server.Status, string(server.Health),
		strconv.Itoa(server.PID), strconv.FormatInt(server.StartupMilliseconds, 10),
		strconv.FormatUint(server.ResidentBytes, 10), strconv.Itoa(server.OpenDocuments),
		strconv.FormatUint(requests.Total, 10), strconv.FormatUint(requests.Failed, 10),
		strconv.Itoa(requests.RecentCount), strconv.Itoa(requests.RecentFailed),
		strconv.FormatInt(requests.RecentDurationMillisecondsP50, 10),
		strconv.FormatInt(requests.RecentDurationMillisecondsP95, 10),
		strconv.FormatInt(requests.RecentDurationMillisecondsMax, 10),
		strconv.Itoa(server.CrashesInWindow), strconv.Itoa(server.CrashLimit),
		requests.LastError, server.LastFailure,
	}
}

func writeStatusText(stdout io.Writer, statuses []daemonStatus, omitted int, now time.Time) error {
	var text strings.Builder
	shown := 0
	for _, read := range statuses {
		if read.err != nil {
			continue
		}
		if shown > 0 {
			text.WriteString("\n")
		}
		writeDaemonText(&text, read, now)
		shown++
	}
	if len(statuses) == 0 {
		text.WriteString("No waythrough daemon is running for this user.\n" +
			"A daemon runs while a `waythrough serve --shared` session needs it.\n")
	}
	writeUnreadText(&text, statuses, omitted)

	if _, err := io.WriteString(stdout, text.String()); err != nil {
		return fmt.Errorf("write status: %w", err)
	}
	return nil
}

// writeUnreadText describes the daemons that have no report, and why.
func writeUnreadText(text *strings.Builder, statuses []daemonStatus, omitted int) {
	for _, read := range statuses {
		if read.err == nil {
			continue
		}
		if !errors.Is(read.err, daemon.ErrNotRunning) {
			fmt.Fprintf(text, "\nunreachable daemon %s: %s\n  log: %s\n",
				read.key, printable(read.err.Error()), read.paths.Log)
			continue
		}
		if read.staleRemoved {
			fmt.Fprintf(text, "\nremoved the sockets of daemon %s, which was killed "+
				"without removing them.\n  log: %s\n", read.key, read.paths.Log)
			continue
		}
		fmt.Fprintf(text, "\ndaemon %s is stopping its language servers.\n  log: %s\n",
			read.key, read.paths.Log)
	}
	if omitted > 0 {
		fmt.Fprintf(text, "\n%d more daemons not shown; the limit is %d.\n",
			omitted, statusDaemonsMax)
	}
}

func writeDaemonText(text *strings.Builder, read daemonStatus, now time.Time) {
	report := read.report
	// ReadStatus refuses a daemon report with no sessions.
	sessions := *report.Sessions
	fmt.Fprintf(text, "%s  [%s]\n", printable(report.Root), report.Health)
	fmt.Fprintf(text, "  daemon    pid %d, waythrough %s, up %s, %s\n",
		report.PID, report.Version, formatDuration(now.Sub(report.StartedAt)),
		describeState(sessions, now))
	fmt.Fprintf(text, "  sessions  %d active of %d, %d since start, %d refused\n",
		sessions.Active, sessions.Max, sessions.AdmittedTotal,
		sessions.RefusedBusy+sessions.RefusedPeer)
	fmt.Fprintf(text, "  runtime   %d goroutines, %s heap, %s total\n",
		report.Runtime.Goroutines, formatBytes(report.Runtime.HeapBytes),
		formatBytes(report.Runtime.TotalBytes))
	fmt.Fprintf(text, "  log       %s\n\n", read.paths.Log)

	table := tabwriter.NewWriter(text, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "  SERVER\tROOT\tSTATUS\tHEALTH\tPID\tUP\tSTARTUP\tRSS\tDOCS\t"+
		"REQUESTS\tFAILED\tRECENT FAILED\tP50\tP95\tMAX\tCRASHES")
	for _, server := range report.LanguageServers {
		writeServerRow(table, report.Root, server, now)
	}
	_ = table.Flush()

	for _, server := range report.LanguageServers {
		for _, message := range server.Messages {
			fmt.Fprintf(text, "  %s says: %s\n", printable(server.Name), printable(message))
		}
		if server.Requests.LastError == "" {
			continue
		}
		fmt.Fprintf(text, "  last error from %s at %s, %s ago: %s\n",
			printable(server.Name), displayRoot(report.Root, server.Root),
			formatDuration(now.Sub(server.Requests.LastErrorAt)),
			printable(server.Requests.LastError))
	}
}

func writeServerRow(table io.Writer, daemonRoot string, server lsp.InstanceStats, now time.Time) {
	requests := server.Requests
	up := "-"
	if server.PID != 0 {
		up = formatDuration(now.Sub(server.AttemptStartedAt))
	}
	startup := "-"
	if server.StartupMilliseconds > 0 {
		startup = formatDuration(time.Duration(server.StartupMilliseconds) * time.Millisecond)
	}
	latency := func(milliseconds int64) string {
		if requests.RecentCount == 0 {
			return "-"
		}
		return formatDuration(time.Duration(milliseconds) * time.Millisecond)
	}
	const rowFormat = "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t" +
		"%d\t%d\t%d/%d\t%s\t%s\t%s\t%d/%d\n"
	_, _ = fmt.Fprintf(table, rowFormat,
		printable(server.Name), displayRoot(daemonRoot, server.Root),
		server.Status, server.Health,
		formatPID(server.PID), up, startup, formatResident(server.ResidentBytes),
		server.OpenDocuments, requests.Total, requests.Failed,
		requests.RecentFailed, requests.RecentCount,
		latency(requests.RecentDurationMillisecondsP50),
		latency(requests.RecentDurationMillisecondsP95),
		latency(requests.RecentDurationMillisecondsMax),
		server.CrashesInWindow, server.CrashLimit)
}

func describeState(sessions status.SessionStats, now time.Time) string {
	state := string(sessions.State)
	if sessions.DrainAt.IsZero() {
		return state
	}
	return fmt.Sprintf("%s, drains in %s", state, formatDuration(sessions.DrainAt.Sub(now)))
}

// displayRoot shortens a server's root to a path relative to the daemon's,
// when it is inside it, since most servers run at the workspace root.
func displayRoot(daemonRoot, serverRoot string) string {
	if serverRoot == "" {
		return "-"
	}
	relative, err := filepath.Rel(daemonRoot, serverRoot)
	if err != nil || relative == ".." || strings.HasPrefix(relative, "../") {
		return printable(serverRoot)
	}
	return printable(relative)
}

// printable keeps text to one line of the report, and replaces every
// character a terminal would act on rather than show. An error message
// comes from a language server, and a path from the filesystem, so either
// could carry an escape sequence.
func printable(text string) string {
	oneLine := strings.Join(strings.Fields(text), " ")
	return strings.Map(func(character rune) rune {
		if unicode.IsPrint(character) {
			return character
		}
		return '?'
	}, oneLine)
}

func formatPID(pid int) string {
	if pid == 0 {
		return "-"
	}
	return strconv.Itoa(pid)
}

// formatResident shows zero as unknown: a running process always has some
// memory resident, so zero means the platform could not say.
func formatResident(residentBytes uint64) string {
	if residentBytes == 0 {
		return "-"
	}
	return formatBytes(residentBytes)
}

// formatDuration rounds a duration to the two largest units a person
// reads at a glance. A negative duration, from clock skew, reads as zero.
func formatDuration(duration time.Duration) string {
	duration = max(duration, 0)
	switch {
	case duration < time.Second:
		return fmt.Sprintf("%dms", duration.Milliseconds())
	case duration < time.Minute:
		return fmt.Sprintf("%.1fs", duration.Seconds())
	case duration < time.Hour:
		minutes := duration / time.Minute
		return fmt.Sprintf("%dm%02ds", minutes, (duration-minutes*time.Minute)/time.Second)
	case duration < 24*time.Hour:
		hours := duration / time.Hour
		return fmt.Sprintf("%dh%02dm", hours, (duration-hours*time.Hour)/time.Minute)
	default:
		days := duration / (24 * time.Hour)
		return fmt.Sprintf("%dd%02dh", days, (duration-days*24*time.Hour)/time.Hour)
	}
}

// formatBytes shows a size in binary units with one decimal.
func formatBytes(size uint64) string {
	const kibibyte = 1 << 10
	switch {
	case size < kibibyte:
		return fmt.Sprintf("%d B", size)
	case size < kibibyte<<10:
		return fmt.Sprintf("%.1f KiB", float64(size)/kibibyte)
	case size < kibibyte<<20:
		return fmt.Sprintf("%.1f MiB", float64(size)/(kibibyte<<10))
	default:
		return fmt.Sprintf("%.1f GiB", float64(size)/(kibibyte<<20))
	}
}
