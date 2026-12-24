// Package lsp starts and tracks the language-server subprocesses Waythrough
// manages, and gates readiness on each server's own signal that it can
// answer a request, not merely that its process has started.
package lsp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/gustavofsantos/waythrough/internal/config"
)

// defaultProgressDebounce is a placeholder, not a measured value. The real
// constant is an open question pending measurement against real clojure-lsp
// and lua-language-server runs (see the initial-bundle issue's Q1).
const defaultProgressDebounce = 250 * time.Millisecond

const (
	defaultRestartLimit     = 3
	defaultRestartWindow    = 60 * time.Second
	defaultShutdownGrace    = 5 * time.Second
	defaultReadinessTimeout = 30 * time.Second
	// goodbyeMax bounds the wait for a server to answer a shutdown request,
	// before the shutdown grace for its process to exit begins.
	goodbyeMax                  = 10 * time.Second
	defaultCallHierarchyTimeout = 30 * time.Second
	maxCallHierarchyRoots       = 16
	maxCallHierarchyCalls       = 4096
	maxCallHierarchySites       = 16384
	// maxWorkspaceRootsPerServer bounds how many processes one configured
	// server may run at once, one per workspace root. Each process indexes
	// its whole root, and a language server such as gopls can hold gigabytes
	// for one large repository, so a session that wanders across many
	// worktrees must hit an explicit error rather than exhaust memory.
	maxWorkspaceRootsPerServer = 4
)

const maxConcurrentCallHierarchyRequests = 4

// StillStarting is the part of an error that says a request gave up waiting
// for a server that has neither become ready nor failed. An MCP tool error
// carries only text, so a client that wants to wait longer looks for it.
const StillStarting = "is still starting"

// Status is a language server's place in its own lifecycle.
type Status int

const (
	// StatusIdle means no supervisor attempt has begun for this configured
	// server yet.
	StatusIdle Status = iota
	// StatusStarting covers everything from process spawn through the
	// readiness gate: handshaking, and indexing when readiness is progress.
	StatusStarting
	// StatusReady means the server can answer a request.
	StatusReady
	// StatusFailed means the server crashed more times than the restart
	// limit allows within the restart window, and Waythrough has stopped
	// restarting it.
	StatusFailed
)

// Manager starts and tracks configured language-server subprocesses.
type Manager struct {
	root                 string
	logger               *slog.Logger
	progressDebounce     time.Duration
	restartLimit         int
	restartWindow        time.Duration
	shutdownGrace        time.Duration
	readinessTimeout     time.Duration
	callHierarchyTimeout time.Duration
	// pushDiagnosticsTimeout bounds the wait for a push-mode server to
	// publish a synced file's diagnostics. See awaitPushedDiagnostics.
	pushDiagnosticsTimeout time.Duration
	demandStart            bool

	mu          sync.Mutex
	lifetimeCtx context.Context
	// shuttingDown is set once by Shutdown. After it, no new instance is
	// created, so no process can start that Shutdown did not see.
	shuttingDown bool
	servers      map[string]*configuredServer
}

// configuredServer is one configured language-server entry and the
// processes it runs, one per workspace root a request has needed. Files
// from two worktrees reach two processes, each indexing its own tree, rather
// than one process that silently answers for a tree it never loaded. See
// pickInstance for how a file finds its process.
//
// instances is guarded by Manager.mu. An instance, once created, stays until
// Shutdown: its process may crash and restart, but its root never changes.
type configuredServer struct {
	entry     config.LanguageServer
	instances map[string]*serverProcess
	// lastUsed is the instance the latest request reached. A file outside
	// every checkout goes to it: see pickInstance.
	lastUsed *serverProcess
}

// Location is a position in a file, 1-based to match how a coding agent
// reads line and column numbers.
type Location struct {
	File   string
	Line   int
	Column int
}

// Symbol identifies one callable declaration in a call hierarchy. Location
// is the selection the server says should be revealed, rather than the whole
// declaration range, so a caller can use it as the next hierarchy position.
type Symbol struct {
	Name     string
	Kind     string
	Detail   string
	Location Location
}

// CallDirection is the one directed half of an LSP call hierarchy request.
type CallDirection string

const (
	CallDirectionIncoming CallDirection = "incoming"
	CallDirectionOutgoing CallDirection = "outgoing"
)

// Call is one direct edge from a hierarchy root. CallSites names every
// source position that contributes that edge.
type Call struct {
	Symbol    Symbol
	CallSites []Location
}

// CallHierarchy groups one prepared root with its direct calls. A position
// can prepare more than one root, and no root is selected silently.
type CallHierarchy struct {
	Symbol Symbol
	Calls  []Call
}

// Edit is a range replacement in a file, 1-based to match Location. Unlike
// Location it names both ends of the range a rename must replace, since a
// single point cannot say how much text to remove.
type Edit struct {
	File        string
	StartLine   int
	StartColumn int
	EndLine     int
	EndColumn   int
	NewText     string
}

// Signature is one callable form a symbol takes at a call site: the form
// itself, its doc comment, and the label of each parameter it accepts.
type Signature struct {
	Label         string
	Documentation string
	Parameters    []string
}

// SignatureHelp is what a language server knows about the call the cursor
// sits inside: every signature the call could match, and which one, and
// which of its parameters, the cursor is on.
//
// ActiveSignature indexes Signatures, and ActiveParameter indexes that
// signature's Parameters. Both are 0-based, unlike Location's line and
// column, because both are list indices rather than file positions. Neither
// means anything when Signatures is empty.
type SignatureHelp struct {
	Signatures      []Signature
	ActiveSignature int
	ActiveParameter int
}

// Diagnostic is one problem a language server reports in a file: where it
// is, how serious it is, and what it says. Its range is 1-based, to match
// Location and Edit.
//
// Severity, Source and Code are each empty when the server left them out.
// The spec urges a server to always set a severity, but does not require it.
type Diagnostic struct {
	StartLine   int
	StartColumn int
	EndLine     int
	EndColumn   int
	Severity    string
	Message     string
	Source      string
	Code        string
}

// Option configures a Manager.
type Option func(*Manager)

// WithProgressDebounce overrides how long a `progress`-mode server has,
// after the initialize/initialized handshake, to open its first
// WorkDoneProgress token before Waythrough treats it as having none to
// report and marks it ready.
func WithProgressDebounce(d time.Duration) Option {
	return func(m *Manager) { m.progressDebounce = d }
}

// WithRestartLimit overrides how many times a server may exit within
// window before Waythrough stops restarting it and marks it failed.
func WithRestartLimit(limit int, window time.Duration) Option {
	return func(m *Manager) {
		m.restartLimit = limit
		m.restartWindow = window
	}
}

// WithShutdownGrace overrides how long Shutdown waits for a server to exit
// on its own, after `shutdown` and `exit`, before killing its process.
func WithShutdownGrace(d time.Duration) Option {
	return func(m *Manager) { m.shutdownGrace = d }
}

// WithReadinessTimeout overrides how long a request waits for its language
// server to become ready before giving up. It does not bound the LSP operation
// after readiness.
func WithReadinessTimeout(d time.Duration) Option {
	return func(m *Manager) { m.readinessTimeout = d }
}

// WithToolCallTimeout is kept for compatibility.
// Deprecated: use WithReadinessTimeout.
func WithToolCallTimeout(d time.Duration) Option {
	return WithReadinessTimeout(d)
}

// WithCallHierarchyTimeout overrides the one deadline covering file sync,
// prepare, and every directed request in a call hierarchy operation.
func WithCallHierarchyTimeout(d time.Duration) Option {
	return func(m *Manager) { m.callHierarchyTimeout = d }
}

// WithPushDiagnosticsTimeout overrides how long Diagnostics waits, after
// syncing a file, for a server that pushes diagnostics to publish them.
func WithPushDiagnosticsTimeout(d time.Duration) Option {
	return func(m *Manager) { m.pushDiagnosticsTimeout = d }
}

// WithLogger routes this Manager's lifecycle records, and the stderr of
// every language server it starts, to logger. Both are written at debug
// level, so a logger with no debug handler — the default — leaves a
// server's stderr discarded exactly as it was before.
//
// Precondition: logger is not nil. A Manager always holds a logger it can
// call, so nothing here has to guard a log statement.
func WithLogger(logger *slog.Logger) Option {
	return func(m *Manager) {
		if logger == nil {
			panic("lsp: WithLogger needs a logger, got nil")
		}
		m.logger = logger
	}
}

// WithDemandStart makes Start record the manager lifetime without spawning
// every configured server. The first waiter for a server starts its one
// supervisor, so unrelated configured servers do not index the same root.
func WithDemandStart() Option {
	return func(m *Manager) { m.demandStart = true }
}

// NewManager builds a Manager for entries. root is the workspace directory:
// relative file paths resolve against it, and a file inside it that no root
// marker claims is served by a process rooted there. A file outside it that
// no root marker claims is refused.
//
// Precondition: config.Validate returned no error for the config entries
// came from. servers is keyed by entry name, so two entries sharing a name
// would collapse into one here, in silence, and the second would never
// start. config.Validate is the one enforcer of that uniqueness.
func NewManager(root string, entries []config.LanguageServer, opts ...Option) *Manager {
	if !filepath.IsAbs(root) {
		panic(fmt.Sprintf("lsp: NewManager needs an absolute workspace root, got %q", root))
	}
	m := &Manager{
		// A clean root is one spelling of it, so a marker root found by
		// climbing to the same directory keys the same instance.
		root:                 filepath.Clean(root),
		logger:               slog.New(slog.DiscardHandler),
		progressDebounce:     defaultProgressDebounce,
		restartLimit:         defaultRestartLimit,
		restartWindow:        defaultRestartWindow,
		shutdownGrace:        defaultShutdownGrace,
		readinessTimeout:     defaultReadinessTimeout,
		callHierarchyTimeout: defaultCallHierarchyTimeout,
		servers:              make(map[string]*configuredServer, len(entries)),

		pushDiagnosticsTimeout: defaultPushDiagnosticsTimeout,
	}
	for _, opt := range opts {
		opt(m)
	}
	for _, entry := range entries {
		m.servers[entry.Name] = &configuredServer{
			entry:     entry,
			instances: make(map[string]*serverProcess, 1),
		}
	}
	return m
}

// newServerProcess builds the tracking state for one configured language
// server at one workspace root, before any attempt to spawn it.
//
// It exists so that no caller has to remember the logger: a serverProcess
// records its own lifecycle, so one built without a logger would nil-panic
// on the first transition it made rather than at the point of the mistake.
func newServerProcess(
	entry config.LanguageServer, workspaceRoot, checkout string, logger *slog.Logger,
) *serverProcess {
	if logger == nil {
		panic("lsp: newServerProcess needs a logger, got nil")
	}
	if !filepath.IsAbs(workspaceRoot) {
		panic(fmt.Sprintf("lsp: workspace root must be absolute, got %q", workspaceRoot))
	}

	return &serverProcess{
		entry:      entry,
		root:       workspaceRoot,
		checkout:   checkout,
		logger:     logger,
		readyCh:    make(chan struct{}),
		retiredCh:  make(chan struct{}),
		exitedCh:   make(chan struct{}),
		restartCh:  make(chan struct{}, 1),
		stoppingCh: make(chan struct{}),
	}
}

// Start records ctx as the lifetime of every process and, unless demand-start
// mode is enabled, starts one supervisor for every configured entry. It
// returns once the supervisors have been launched, not once every server is
// ready — use WaitReady for that. A server that exits unexpectedly is
// restarted; one that exits too often is not — see WithRestartLimit.
//
// ctx is the lifetime of every process this Manager owns, the ones a
// Restart spawns included: runServer is the only code that spawns, and it
// runs from here until Shutdown. No single tool call's context can
// therefore end a language server when that call returns.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.lifetimeCtx == nil {
		m.lifetimeCtx = ctx
	}
	lifetimeCtx := m.lifetimeCtx
	if m.demandStart {
		m.mu.Unlock()
		return nil
	}
	names := make([]string, 0, len(m.servers))
	for name, server := range m.servers {
		if len(server.entry.RootMarkers) > 0 {
			continue
		}
		names = append(names, name)
	}
	m.mu.Unlock()

	for _, name := range names {
		proc, err := m.instanceFor(ctx, name, m.root)
		if err != nil {
			return err
		}
		m.startSupervisor(lifetimeCtx, proc)
	}
	return nil
}

// startSupervisor is the single spawn gate for one server instance. The
// process-level reservation makes concurrent first requests single-flight.
func (m *Manager) startSupervisor(ctx context.Context, proc *serverProcess) bool {
	if ctx == nil || !proc.beginSupervision() {
		return false
	}
	go m.runServer(ctx, proc)
	return true
}

// ensureSupervisor finds the instance of name that serves directory,
// creating it when no request has needed it yet, and starts it on the
// Manager lifetime captured by Start. Eager managers reach this with an
// existing supervisor, so the same call is safe on every request without
// branching on startup mode.
func (m *Manager) ensureSupervisor(
	ctx context.Context, name, directory string,
) (*serverProcess, error) {
	proc, err := m.instanceFor(ctx, name, directory)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start language server after root discovery: %w", err)
	}
	m.mu.Lock()
	lifetimeCtx := m.lifetimeCtx
	m.mu.Unlock()
	m.startSupervisor(lifetimeCtx, proc)
	return proc, nil
}

// instanceRoute is what the filesystem says about one directory, gathered
// before Manager.mu is taken so that no lock is held across a stat.
type instanceRoute struct {
	directory string
	// markerRoot is the nearest root the entry's root markers find, and is
	// empty when none matches.
	markerRoot string
	// checkout is the nearest ancestor holding a .git file or directory, and
	// is empty when the directory belongs to no checkout.
	checkout string
}

// instanceFor returns the instance of name that serves directory, and
// creates its tracking state when none does. Creation spawns nothing;
// startSupervisor does that. The count of instances per server is bounded,
// and none is created once Shutdown has begun, so Shutdown always sees every
// process it must stop.
func (m *Manager) instanceFor(
	ctx context.Context, name, directory string,
) (*serverProcess, error) {
	server, err := m.configuredNamed(name)
	if err != nil {
		return nil, err
	}
	route, err := routeFor(ctx, directory, server.entry.RootMarkers)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	proc, root := m.pickInstance(server, route)
	if proc != nil {
		server.lastUsed = proc
		return proc, nil
	}
	if root == "" {
		return nil, fmt.Errorf(
			"%s is outside the workspace %s, and no root marker of language server %q "+
				"matches it; use a file inside the workspace, or add a root marker "+
				"for this project to the server's configuration",
			directory, m.root, name)
	}
	if m.shuttingDown {
		return nil, fmt.Errorf("language server %q is shutting down", name)
	}
	if len(server.instances) >= maxWorkspaceRootsPerServer {
		return nil, fmt.Errorf(
			"language server %q already runs for %d project roots (%s), the maximum; "+
				"%s needs another, so close every session in this workspace to free them",
			name, len(server.instances), strings.Join(sortedRoots(server.instances), ", "),
			root)
	}
	proc = newServerProcess(server.entry, root, route.checkout, m.logger)
	server.instances[root] = proc
	server.lastUsed = proc
	return proc, nil
}

// pickInstance decides which instance serves route, in this order:
//
//  1. The instance at the marker root, when one runs there.
//  2. The deepest instance whose root contains the directory and which
//     belongs to the same checkout. A nested module shares its repository's
//     process, but a worktree nested inside a repository, which has a .git
//     of its own, never reaches the repository's process.
//  3. When the directory belongs to no checkout, the instance used last. A
//     module cache or a toolchain's sources is no project of its own: an
//     agent reaches one by following a definition out of its project, and
//     the process it came from knows how its project uses that code.
//  4. Otherwise, a new instance at the marker root, or at the Manager's root
//     for a directory inside it that no marker claims.
//
// It returns the chosen instance, or nil and the root to create one at. An
// empty root means the directory has no workspace, and the caller refuses
// it. Called only while m.mu is held.
func (m *Manager) pickInstance(
	server *configuredServer, route instanceRoute,
) (*serverProcess, string) {
	if route.markerRoot != "" {
		if proc, ok := server.instances[route.markerRoot]; ok {
			return proc, ""
		}
	}

	var containing *serverProcess
	for root, proc := range server.instances {
		if proc.checkout != route.checkout || !pathWithin(route.directory, root) {
			continue
		}
		if containing == nil || len(root) > len(containing.root) {
			containing = proc
		}
	}
	if containing != nil {
		return containing, ""
	}
	if route.checkout == "" && server.lastUsed != nil {
		return server.lastUsed, ""
	}

	if route.markerRoot != "" {
		return nil, route.markerRoot
	}
	if pathWithin(route.directory, m.root) {
		return nil, m.root
	}
	return nil, ""
}

// routeFor gathers what pickInstance needs to know about directory. Each
// walk climbs from directory to the filesystem root, so the work is bounded
// by the directory's depth times one stat per marker, plus one stat per
// level for the checkout.
func routeFor(
	ctx context.Context, directory string, markers config.RootMarkers,
) (instanceRoute, error) {
	route := instanceRoute{directory: directory}
	if len(markers) > 0 {
		markerRoot, found, err := rootFromMarkers(ctx, directory, markers)
		if err != nil {
			return instanceRoute{}, err
		}
		if found {
			route.markerRoot = markerRoot
		}
	}
	checkout, found, err := rootFromMarkers(ctx, directory, checkoutMarkers)
	if err != nil {
		return instanceRoute{}, err
	}
	if found {
		route.checkout = checkout
	}
	return route, nil
}

// checkoutMarkers finds a version-control checkout. A git worktree holds a
// .git file rather than a directory, and a stat matches both.
var checkoutMarkers = config.RootMarkers{{".git"}}

func sortedRoots(instances map[string]*serverProcess) []string {
	roots := make([]string, 0, len(instances))
	for root := range instances {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	return roots
}

// pathWithin reports whether path is root or lies below it. Both are
// absolute and compared lexically, without resolving symbolic links.
func pathWithin(path, root string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// runServer owns proc's process from Start until Shutdown or a done ctx:
// spawn, handshake, wait for exit, and either restart or give up. A server
// that spends its crash budget parks here waiting for a restart rather than
// returning, so exactly one supervisor owns proc at every moment. It is the
// only caller of proc.wait, so it is the only goroutine that calls
// exec.Cmd.Wait for this process, which Go allows only once per process.
func (m *Manager) runServer(ctx context.Context, proc *serverProcess) {
	defer proc.endSupervision()

	var exits []time.Time

	for {
		// Scanned before the server reads anything, so a file that changes
		// while it indexes is reported to it rather than missed. It comes
		// before the attempt begins because it can take a while, and an
		// attempt with no process yet is one a restart cannot stop.
		files, scanErr := proc.scanBeforeStart(ctx)
		generation, spawning := proc.beginAttempt(files)
		if !spawning {
			return
		}

		m.logger.Debug("language server starting",
			slog.String("server", proc.entry.Name),
			slog.String("root", proc.root),
			slog.String("command", proc.entry.Command),
			slog.Any("args", proc.entry.Args),
			slog.Int("attempt", generation))

		// A start or handshake that fails is why a later tool call reports
		// the server still starting, so it is recorded here rather than
		// left for the caller of that tool to guess at.
		if err := proc.startScanned(ctx, generation, scanErr); err != nil {
			m.logger.Warn("language server failed to start",
				slog.String("server", proc.entry.Name),
				slog.Int("attempt", generation),
				slog.String("error", truncateForLog(err.Error())))
			proc.recordFailure(generation, err, nil)
		} else {
			handshakeErr := proc.handshake(ctx, proc.root)
			if handshakeErr != nil {
				m.logger.Warn("language server handshake failed",
					slog.String("server", proc.entry.Name),
					slog.Int("attempt", generation),
					slog.String("error", truncateForLog(handshakeErr.Error())))
			} else {
				go proc.negotiateReadiness(ctx, m.progressDebounce, generation)
			}
			proc.awaitExit(generation, handshakeErr)
			m.logger.Debug("language server exited",
				slog.String("server", proc.entry.Name),
				slog.Int("attempt", generation))
		}

		if proc.shutdownRequested() {
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}

		// A stop this Manager asked for is not a crash, so it leaves the
		// budget holding exactly the crashes that came before it.
		if proc.takeRestartRequest() {
			proc.counters.recordRequestedRestart()
			proc.clearFailure()
			continue
		}

		exits = withinWindow(append(exits, time.Now()), m.restartWindow)
		proc.counters.recordCrashes(exits)
		if len(exits) <= m.restartLimit {
			continue
		}

		proc.markFailed(generation)
		if !proc.awaitRestart(ctx) {
			return
		}
		// A restart of a server that already gave up is a fresh start, so
		// the crashes that spent the budget stop counting against it.
		exits = nil
		proc.counters.clearCrashes()
		proc.clearFailure()
	}
}

func withinWindow(times []time.Time, window time.Duration) []time.Time {
	cutoff := time.Now().Add(-window)
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

// WaitReady starts the instance of the named server that serves the
// Manager's root if it is not running yet, and blocks until it is ready, fails permanently, the
// context is done, or timeout elapses, whichever comes first.
func (m *Manager) WaitReady(ctx context.Context, name string, timeout time.Duration) error {
	proc, err := m.ensureSupervisor(ctx, name, m.root)
	if err != nil {
		return err
	}

	// Every started server is on attempt 1 or later, so "after attempt 0"
	// accepts whichever attempt the server happens to be on.
	return m.waitReady(ctx, proc, timeout, 0)
}

// Prestart starts the instance of the named server that serves the
// Manager's root, and returns without waiting for it to become ready. A
// server that takes long to index can then do so before the first request
// needs it, rather than inside that request. It starts the same supervisor
// a request at the root would, so a later request waits on it rather than
// starting another.
//
// It starts nothing, and returns false, for a server with root markers when
// none of them matches from the root. Such a workspace holds no project of
// that server's at its root, maybe several below it. A process at the root
// would contain every one of them, and requests from each would reach it
// rather than a process at their own marker root, as they do on demand.
//
// Precondition: Start was called. Before it there is no lifetime to start a
// process on, and the server would stay cold in silence.
func (m *Manager) Prestart(ctx context.Context, name string) (bool, error) {
	m.mu.Lock()
	started := m.lifetimeCtx != nil
	m.mu.Unlock()
	if !started {
		panic("lsp: Prestart called before Start")
	}

	server, err := m.configuredNamed(name)
	if err != nil {
		return false, err
	}
	if len(server.entry.RootMarkers) > 0 {
		route, err := routeFor(ctx, m.root, server.entry.RootMarkers)
		if err != nil {
			return false, err
		}
		if route.markerRoot == "" {
			return false, nil
		}
	}
	if _, err := m.ensureSupervisor(ctx, name, m.root); err != nil {
		return false, err
	}
	return true, nil
}

// Restart stops every running instance of the named server, one per
// workspace root, and returns once each replacement has passed its own
// readiness gate. A stale index is as likely in one worktree as in another,
// and the caller names a server rather than a root, so every root restarts.
// A demand-started server no request has used yet is started for the
// Manager's root instead, as a request there would start it, because it has
// no process to replace. A server that
// already spent its crash budget takes a restart too: that is the state a
// restart is most needed in. Waythrough cannot see that a server answers
// from a stale index, so the caller is the only judge of when a restart is
// due.
//
// The replacement spawns on the lifetime context Start was given, never on
// ctx. ctx bounds only the wait: how long the stop and the new readiness
// gate may take before Restart gives up on them.
//
// One narrow case answers late. An attempt that has claimed its place but
// not yet published a process has nothing to stop, so a Restart that lands
// inside those few instructions leaves that attempt running and waits out
// readinessTimeout before reporting the server still starting. The server
// itself is unharmed, and the request it queued is spent on the next exit
// rather than lost. Closing this would cost a retry loop around a window
// no larger than one spawn, which is not a trade this design makes.
func (m *Manager) Restart(ctx context.Context, name string) error {
	procs, err := m.instancesNamed(name)
	if err != nil {
		return err
	}
	if len(procs) == 0 {
		proc, err := m.instanceFor(ctx, name, m.root)
		if err != nil {
			return err
		}
		procs = []*serverProcess{proc}
	}

	// Each instance restarts on its own goroutine, so the wait is bounded by
	// one readiness gate rather than by one per root. The count of instances
	// is bounded by maxWorkspaceRootsPerServer.
	errs := make([]error, len(procs))
	var wait sync.WaitGroup
	for index, proc := range procs {
		wait.Add(1)
		go func() {
			defer wait.Done()
			errs[index] = m.restartInstance(ctx, proc)
		}()
	}
	wait.Wait()
	return errors.Join(errs...)
}

// restartInstance restarts one instance of a server: see Restart.
func (m *Manager) restartInstance(ctx context.Context, proc *serverProcess) error {
	m.mu.Lock()
	lifetimeCtx := m.lifetimeCtx
	m.mu.Unlock()
	started := m.startSupervisor(lifetimeCtx, proc)
	if started || proc.snapshot().status == StatusIdle {
		// A demand-started server has no process to replace. Starting it is the
		// only transition that can satisfy the caller's request for a ready one.
		// Concurrent callers coalesce while the first supervisor claims attempt 1.
		return m.waitReady(ctx, proc, m.readinessTimeout, 0)
	}

	// The attempt read here is the one this call retires. Everything below
	// names it, so a restart can neither stop the replacement it asked for
	// nor mistake the retired attempt's readiness for the new one's.
	retired := proc.snapshot().generation
	m.logger.Debug("restarting language server",
		slog.String("server", proc.entry.Name),
		slog.String("root", proc.root),
		slog.Int("retired_attempt", retired))
	proc.requestRestart(retired)
	proc.stopAttempt(ctx, m.shutdownGrace, retired)
	return m.waitReady(ctx, proc, m.readinessTimeout, retired)
}

// waitReady blocks until proc is ready on an attempt later than
// afterGeneration. It loops because a server can move between attempts
// while a caller waits: each wake re-reads which attempt the server is on
// and waits on that attempt's channels instead of on a channel this
// generation has abandoned. The deadline bounds the loop, and each attempt
// closes its channels exactly once, so no wake can repeat.
func (m *Manager) waitReady(
	ctx context.Context, proc *serverProcess, timeout time.Duration, afterGeneration int,
) error {
	// The root is part of every message, so that an agent told one of
	// several instances failed can tell which project it serves.
	name := fmt.Sprintf("%s (%s)", strconv.Quote(proc.entry.Name), proc.root)
	deadline := time.Now().Add(timeout)

	for {
		state := proc.snapshot()

		// Until a later attempt begins, this server's status still answers
		// for the attempt the caller wants replaced, so the wait is for the
		// next attempt to start rather than for this one to settle.
		wake := state.retiredCh
		if state.generation > afterGeneration {
			switch state.status {
			case StatusReady:
				return nil
			case StatusFailed:
				return fmt.Errorf("language server %s failed to start%s; "+
					"once its cause is fixed, restart it by name", name, proc.failureSuffix())
			}
			wake = state.readyCh
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("language server %s %s%s", name, StillStarting, proc.failureSuffix())
		}

		timer := time.NewTimer(remaining)
		select {
		case <-wake:
			timer.Stop()
		case <-proc.stoppingCh:
			timer.Stop()
			return fmt.Errorf("language server %s is shutting down", name)
		case <-timer.C:
			return fmt.Errorf("language server %s %s%s", name, StillStarting, proc.failureSuffix())
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("waiting for language server %q: %w", name, ctx.Err())
		}
	}
}

// Status reports the lifecycle status of the named server's instance that
// serves the Manager's root, and StatusIdle when no request has started it.
func (m *Manager) Status(name string) (Status, error) {
	server, err := m.configuredNamed(name)
	if err != nil {
		return 0, err
	}
	route, err := routeFor(context.Background(), m.root, server.entry.RootMarkers)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	proc, _ := m.pickInstance(server, route)
	m.mu.Unlock()
	if proc == nil {
		return StatusIdle, nil
	}
	return proc.snapshot().status, nil
}

// Definition asks the named server for the definition at a 1-based
// line/column in file, waiting for the server to be ready first and
// syncing the file's current on-disk content to it before asking. file may
// be absolute, or relative to Manager's root as resolvePath allows.
func (m *Manager) Definition(
	ctx context.Context, name, file string, line, column int,
) (_ []Location, err error) {
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return nil, err
	}

	result, err := proc.currentServer().Definition(ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: textDocumentPosition(path, line, column),
	})
	if err != nil {
		return nil, fmt.Errorf("definition: %w", err)
	}
	locations, err := locationsFromDefinitionResult(path, result)
	if err != nil || len(locations) > 0 {
		return locations, err
	}

	// No answer can mean that the file that holds the definition is not
	// indexed.
	learned, err := proc.learnMentions(ctx, Location{File: path, Line: line, Column: column})
	if err != nil || learned == 0 {
		return locations, err
	}
	result, err = proc.currentServer().Definition(ctx, &protocol.DefinitionParams{
		TextDocumentPositionParams: textDocumentPosition(path, line, column),
	})
	if err != nil {
		return nil, fmt.Errorf("definition: %w", err)
	}
	return locationsFromDefinitionResult(path, result)
}

// References asks the named server for every reference to the symbol at a
// 1-based line/column in file, waiting for the server to be ready first and
// syncing the file's current on-disk content to it before asking. file may
// be absolute, or relative to Manager's root as resolvePath allows.
func (m *Manager) References(
	ctx context.Context, name, file string, line, column int,
) (_ []Location, err error) {
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return nil, err
	}

	if _, err := proc.learnMentions(ctx,
		Location{File: path, Line: line, Column: column}); err != nil {
		return nil, err
	}

	protocolLocations, err := proc.currentServer().References(ctx, &protocol.ReferenceParams{
		TextDocumentPositionParams: textDocumentPosition(path, line, column),
		Context:                    protocol.ReferenceContext{IncludeDeclaration: true},
	})
	if err != nil {
		return nil, fmt.Errorf("references: %w", err)
	}

	locations := make([]Location, len(protocolLocations))
	for i, loc := range protocolLocations {
		locations[i] = locationFromProtocol(loc)
	}
	return locations, nil
}

// Rename asks the named server for the workspace edit that renames the
// symbol at a 1-based line/column in file to newName, waiting for the
// server to be ready first and syncing the file's current on-disk content
// to it before asking. file may be absolute, or relative to Manager's root as resolvePath allows.
// Rename does not write the edit to disk; the caller applies it.
func (m *Manager) Rename(
	ctx context.Context, name, file string, line, column int, newName string,
) (_ []Edit, err error) {
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return nil, err
	}

	if _, err := proc.learnMentions(ctx,
		Location{File: path, Line: line, Column: column}); err != nil {
		return nil, err
	}

	result, err := proc.currentServer().Rename(ctx, &protocol.RenameParams{
		TextDocumentPositionParams: textDocumentPosition(path, line, column),
		NewName:                    newName,
	})
	if err != nil {
		return nil, fmt.Errorf("rename: %w", err)
	}
	return editsFromWorkspaceEdit(result)
}

// SignatureHelp asks the named server which signatures the call at a 1-based
// line/column in file could match, waiting for the server to be ready first
// and syncing the file's current on-disk content to it before asking. file
// may be absolute, or relative to Manager's root as resolvePath allows.
func (m *Manager) SignatureHelp(
	ctx context.Context, name, file string, line, column int,
) (_ SignatureHelp, err error) {
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return SignatureHelp{}, err
	}

	result, err := proc.currentServer().SignatureHelp(ctx, &protocol.SignatureHelpParams{
		TextDocumentPositionParams: textDocumentPosition(path, line, column),
	})
	if err != nil {
		return SignatureHelp{}, fmt.Errorf("signatureHelp: %w", err)
	}
	return signatureHelpFromProtocol(result)
}

// CallHierarchy asks the named server for the direct calls in direction from
// every symbol prepared at a 1-based position. The prepared item is sent back
// verbatim because its Data field belongs to the language server.
func (m *Manager) CallHierarchy(
	ctx context.Context, name, file string, line, column int, direction CallDirection,
) (_ []CallHierarchy, err error) {
	started := time.Now()
	switch direction {
	case CallDirectionIncoming, CallDirectionOutgoing:
	default:
		return nil, fmt.Errorf(
			"call hierarchy direction must be incoming or outgoing, got %q", direction)
	}

	path, err := m.resolvePath(ctx, file)
	if err != nil {
		return nil, err
	}
	proc, err := m.ensureSupervisor(ctx, name, filepath.Dir(path))
	defer func() { proc.recordRequest(started, err) }()
	if err != nil {
		return nil, err
	}
	if err := m.waitReady(ctx, proc, m.readinessTimeout, 0); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, m.callHierarchyTimeout)
	defer cancel()
	attempt, err := proc.callHierarchyAttempt(name)
	if err != nil {
		return nil, err
	}
	proc.beginUse(path)
	defer proc.endUse(path)
	if err := proc.syncForCallHierarchy(ctx,
		Location{File: path, Line: line, Column: column}, attempt); err != nil {
		return nil, err
	}

	items, err := attempt.server.PrepareCallHierarchy(ctx, &protocol.CallHierarchyPrepareParams{
		TextDocumentPositionParams: textDocumentPosition(path, line, column),
	})
	if err != nil {
		return nil, fmt.Errorf("prepare call hierarchy: %w", err)
	}
	if err := proc.validateCallHierarchyAttempt(name, attempt); err != nil {
		return nil, err
	}
	if len(items) > maxCallHierarchyRoots {
		return nil, fmt.Errorf(
			"prepare call hierarchy returned %d roots; maximum is %d",
			len(items), maxCallHierarchyRoots)
	}
	sort.Slice(items, func(left, right int) bool {
		leftSymbol := callHierarchySymbol(items[left])
		rightSymbol := callHierarchySymbol(items[right])
		return symbolLess(leftSymbol, rightSymbol)
	})

	hierarchies, err := directedCallHierarchies(
		ctx, proc, name, attempt, items, direction)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("call hierarchy: %w", err)
	}
	sort.Slice(hierarchies, func(left, right int) bool {
		return callHierarchyLess(hierarchies[left], hierarchies[right])
	})
	if err := proc.validateCallHierarchyAttempt(name, attempt); err != nil {
		return nil, err
	}
	return hierarchies, nil
}

type directedCallResponse struct {
	incoming []protocol.CallHierarchyIncomingCall
	outgoing []protocol.CallHierarchyOutgoingCall
}

type directedCallRequester func(
	context.Context, protocol.CallHierarchyItem, CallDirection,
) (directedCallResponse, error)

func directedCallHierarchies(
	ctx context.Context,
	proc *serverProcess,
	name string,
	attempt serverAttempt,
	items []protocol.CallHierarchyItem,
	direction CallDirection,
) ([]CallHierarchy, error) {
	hierarchies := make([]CallHierarchy, len(items))
	budget := callHierarchyBudget{}
	request := func(
		ctx context.Context, item protocol.CallHierarchyItem, direction CallDirection,
	) (directedCallResponse, error) {
		return requestDirectedCall(ctx, attempt.conn, item, direction)
	}
	for start := 0; start < len(items); start += maxConcurrentCallHierarchyRequests {
		end := min(start+maxConcurrentCallHierarchyRequests, len(items))
		responses, err := requestDirectedCallBatch(
			ctx, request, items[start:end], direction)
		if err != nil {
			return nil, err
		}
		if err := proc.validateCallHierarchyAttempt(name, attempt); err != nil {
			return nil, err
		}
		for offset, response := range responses {
			index := start + offset
			item := items[index]
			if direction == CallDirectionIncoming {
				if err := budget.acceptIncoming(item.Name, response.incoming); err != nil {
					return nil, err
				}
				hierarchies[index] = incomingCallHierarchy(item, response.incoming)
				continue
			}
			if err := budget.acceptOutgoing(item.Name, response.outgoing); err != nil {
				return nil, err
			}
			hierarchies[index] = outgoingCallHierarchy(item, response.outgoing)
		}
	}
	return hierarchies, nil
}

func requestDirectedCallBatch(
	ctx context.Context,
	request directedCallRequester,
	items []protocol.CallHierarchyItem,
	direction CallDirection,
) ([]directedCallResponse, error) {
	if len(items) > maxConcurrentCallHierarchyRequests {
		return nil, fmt.Errorf(
			"directed call batch has %d roots; maximum is %d",
			len(items), maxConcurrentCallHierarchyRequests)
	}
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	responses := make([]directedCallResponse, len(items))
	firstError := make(chan error, 1)
	var wait sync.WaitGroup
	for index := range items {
		index := index
		wait.Add(1)
		go func() {
			defer wait.Done()
			response, err := request(batchCtx, items[index], direction)
			if err != nil {
				select {
				case firstError <- err:
					cancel()
				default:
				}
				return
			}
			responses[index] = response
		}()
	}
	wait.Wait()
	select {
	case err := <-firstError:
		return nil, err
	default:
		return responses, nil
	}
}

func requestDirectedCall(
	ctx context.Context,
	conn jsonrpc2.Conn,
	item protocol.CallHierarchyItem,
	direction CallDirection,
) (directedCallResponse, error) {
	if err := ctx.Err(); err != nil {
		return directedCallResponse{}, fmt.Errorf("call hierarchy: %w", err)
	}
	switch direction {
	case CallDirectionIncoming:
		calls, err := requestIncomingCalls(ctx, conn, item)
		if err != nil {
			return directedCallResponse{}, fmt.Errorf("incoming calls for %q: %w", item.Name, err)
		}
		if err := ctx.Err(); err != nil {
			return directedCallResponse{}, fmt.Errorf("call hierarchy: %w", err)
		}
		return directedCallResponse{incoming: calls}, nil
	case CallDirectionOutgoing:
		calls, err := requestOutgoingCalls(ctx, conn, item)
		if err != nil {
			return directedCallResponse{}, fmt.Errorf(
				"outgoing calls for %q: %w", item.Name, err)
		}
		if err := ctx.Err(); err != nil {
			return directedCallResponse{}, fmt.Errorf("call hierarchy: %w", err)
		}
		return directedCallResponse{outgoing: calls}, nil
	default:
		return directedCallResponse{}, fmt.Errorf(
			"call hierarchy direction invariant violated: %q", direction)
	}
}

// Diagnostics asks the named server what is wrong in file, waiting for the
// server to be ready first and syncing the file's current on-disk content to
// it before asking. file may be absolute, or relative to Manager's root as resolvePath allows. A
// diagnostic belongs to the file as a whole, so this takes no position.
//
// A server that advertised pull diagnostics at its handshake is asked for
// them. Any other server can only push them, as clojure-lsp and gopls do, so
// for one of those this waits until the server publishes diagnostics for the
// content just synced, and fails if it publishes none within
// pushDiagnosticsTimeout rather than report a clean file it never checked.
func (m *Manager) Diagnostics(
	ctx context.Context, name, file string,
) (_ []Diagnostic, err error) {
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return nil, err
	}
	pull, err := proc.diagnosticsArePulled(name)
	if err != nil {
		return nil, err
	}

	if !pull {
		items, err := proc.awaitPushedDiagnostics(ctx, name, path, m.pushDiagnosticsTimeout)
		if err != nil {
			return nil, err
		}
		return diagnosticsFromProtocol(items), nil
	}

	result, err := proc.currentServer().Diagnostic(ctx, &protocol.DocumentDiagnosticParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
	})
	if err != nil {
		return nil, fmt.Errorf("diagnostic: %w", err)
	}
	return diagnosticsFromReport(path, result)
}

// prepare resolves file, waits for name's server to be ready, and syncs
// file's current on-disk content to it — the setup every LSP position
// request needs before it can ask the server anything.
//
// Once it has chosen an instance, it returns that instance even with an
// error, so the caller can count the failure against the server it reached.
// The instance is nil only when the request failed before reaching one.
//
// A returned path that is not empty is in use until the caller calls
// endUse, which it must do once the request is over. See beginUse.
func (m *Manager) prepare(
	ctx context.Context, name, file string,
) (_ *serverProcess, _ string, err error) {
	path, err := m.resolvePath(ctx, file)
	if err != nil {
		return nil, "", err
	}
	proc, err := m.ensureSupervisor(ctx, name, filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	if err := m.waitReady(ctx, proc, m.readinessTimeout, 0); err != nil {
		return proc, "", err
	}

	// A ready server has completed a handshake, so it holds a connection.
	// Checking that here keeps a readiness signal that escaped its own
	// attempt from being read as an invitation to talk to nothing.
	if proc.currentServer() == nil {
		return proc, "", fmt.Errorf("language server %q reported ready with no connection", name)
	}

	proc.beginUse(path)
	defer func() {
		if err != nil {
			proc.endUse(path)
		}
	}()
	if err := proc.syncWorkspace(ctx, path); err != nil {
		return proc, "", err
	}
	if err := proc.syncFile(ctx, path); err != nil {
		return proc, "", fmt.Errorf("sync %s: %w", path, err)
	}
	return proc, path, nil
}

func textDocumentPosition(path string, line, column int) protocol.TextDocumentPositionParams {
	return protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
		Position:     protocol.Position{Line: uint32(line - 1), Character: uint32(column - 1)},
	}
}

// resolvePath makes file absolute and clean, so that the root it selects
// and the containment checks in pickInstance both see one spelling of it.
//
// A relative file resolves against the Manager's root only when that root
// is inside a git checkout. An agent started from a global configuration
// can run Waythrough in a home directory or in /, where a relative path
// names no file the agent meant, so such a path fails and asks for an
// absolute one rather than reach whatever file it happens to name. The
// check climbs from the root once per relative request, one stat a level,
// so a checkout created after Waythrough started is seen.
func (m *Manager) resolvePath(ctx context.Context, file string) (string, error) {
	if filepath.IsAbs(file) {
		return filepath.Clean(file), nil
	}
	_, inCheckout, err := rootFromMarkers(ctx, m.root, checkoutMarkers)
	if err != nil {
		return "", err
	}
	if !inCheckout {
		return "", fmt.Errorf(
			"relative path %q needs a workspace, but the working directory %s "+
				"is not inside a git checkout; pass an absolute path",
			file, m.root)
	}
	return filepath.Join(m.root, file), nil
}

// CheckoutRoot returns the nearest git checkout holding directory. found is
// false when directory belongs to none.
//
// Precondition: directory is absolute.
func CheckoutRoot(ctx context.Context, directory string) (root string, found bool, err error) {
	return rootFromMarkers(ctx, directory, checkoutMarkers)
}

// rootFromMarkers walks from startDirectory to the filesystem root once per
// marker group, in priority order, and reports the first directory holding
// a marker. found is false when no group matches. The walk is bounded by the
// directory's depth times the marker count, one stat each.
//
// Precondition: startDirectory is absolute.
func rootFromMarkers(
	ctx context.Context, startDirectory string, markers config.RootMarkers,
) (root string, found bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, fmt.Errorf("discover root from %s: %w", startDirectory, err)
	}

	for groupIndex, group := range markers {
		for directory := startDirectory; ; directory = filepath.Dir(directory) {
			for _, marker := range group {
				if err := ctx.Err(); err != nil {
					return "", false, fmt.Errorf("discover root from %s: %w", startDirectory, err)
				}
				_, err := os.Stat(filepath.Join(directory, marker))
				if contextErr := ctx.Err(); contextErr != nil {
					return "", false, fmt.Errorf(
						"discover root from %s: %w", startDirectory, contextErr)
				}
				switch {
				case err == nil:
					return directory, true, nil
				case errors.Is(err, os.ErrNotExist):
					continue
				default:
					return "", false, fmt.Errorf(
						"inspect root_markers group %d from %s: %w",
						groupIndex, startDirectory, err)
				}
			}

			parent := filepath.Dir(directory)
			if parent == directory {
				break
			}
		}
	}
	return "", false, nil
}

func locationsFromDefinitionResult(
	requestedPath string, result protocol.DefinitionResult,
) ([]Location, error) {
	spans, err := spansFromResult(result)
	if err != nil {
		return nil, fmt.Errorf("definition for %s: %w", requestedPath, err)
	}
	locations := make([]Location, len(spans))
	for index, one := range spans {
		locations[index] = one.Location
	}
	return locations, nil
}

func incomingCallHierarchy(
	root protocol.CallHierarchyItem, incoming []protocol.CallHierarchyIncomingCall,
) CallHierarchy {
	hierarchy := CallHierarchy{
		Symbol: callHierarchySymbol(root),
		Calls:  make([]Call, len(incoming)),
	}
	for index, call := range incoming {
		hierarchy.Calls[index] = incomingCall(call)
	}
	sortCalls(hierarchy.Calls)
	return hierarchy
}

// incomingCall reads one caller. clojure-lsp puts the call where the
// caller's name belongs, the caller's name where its body belongs, and gives
// no ranges. A name outside its own body, which LSP forbids, tells that
// answer from a valid one.
func incomingCall(call protocol.CallHierarchyIncomingCall) Call {
	symbol := callHierarchySymbol(call.From)
	body := spanFromProtocol(protocol.Location{URI: call.From.URI, Range: call.From.Range})
	if len(call.FromRanges) == 0 && !body.contains(symbol.Location) {
		site := symbol.Location
		symbol.Location = body.Location
		return Call{Symbol: symbol, CallSites: []Location{site}}
	}
	return Call{
		Symbol:    symbol,
		CallSites: locationsFromRanges(call.From.URI, call.FromRanges),
	}
}

type callHierarchyBudget struct {
	calls int
	sites int
}

func (b *callHierarchyBudget) acceptIncoming(
	root string, calls []protocol.CallHierarchyIncomingCall,
) error {
	sites := 0
	for _, call := range calls {
		sites += len(call.FromRanges)
	}
	return b.accept(root, CallDirectionIncoming, len(calls), sites)
}

func (b *callHierarchyBudget) acceptOutgoing(
	root string, calls []protocol.CallHierarchyOutgoingCall,
) error {
	sites := 0
	for _, call := range calls {
		sites += len(call.FromRanges)
	}
	return b.accept(root, CallDirectionOutgoing, len(calls), sites)
}

func (b *callHierarchyBudget) accept(
	root string, direction CallDirection, calls, sites int,
) error {
	attemptedCalls := b.calls + calls
	if attemptedCalls > maxCallHierarchyCalls {
		return fmt.Errorf(
			"%s calls for root %q would raise total to %d; maximum is %d",
			direction, root, attemptedCalls, maxCallHierarchyCalls)
	}
	attemptedSites := b.sites + sites
	if attemptedSites > maxCallHierarchySites {
		return fmt.Errorf(
			"%s call sites for root %q would raise total to %d; maximum is %d",
			direction, root, attemptedSites, maxCallHierarchySites)
	}
	b.calls = attemptedCalls
	b.sites = attemptedSites
	return nil
}

func outgoingCallHierarchy(
	root protocol.CallHierarchyItem, outgoing []protocol.CallHierarchyOutgoingCall,
) CallHierarchy {
	hierarchy := CallHierarchy{
		Symbol: callHierarchySymbol(root),
		Calls:  make([]Call, len(outgoing)),
	}
	for index, call := range outgoing {
		hierarchy.Calls[index] = Call{
			Symbol:    callHierarchySymbol(call.To),
			CallSites: locationsFromRanges(root.URI, call.FromRanges),
		}
	}
	sortCalls(hierarchy.Calls)
	return hierarchy
}

func locationsFromRanges(docURI uri.URI, ranges []protocol.Range) []Location {
	locations := make([]Location, len(ranges))
	for index, sourceRange := range ranges {
		locations[index] = locationFromRange(docURI, sourceRange)
	}
	sort.Slice(locations, func(left, right int) bool {
		return locationLess(locations[left], locations[right])
	})
	return locations
}

func sortCalls(calls []Call) {
	sort.Slice(calls, func(left, right int) bool {
		return callLess(calls[left], calls[right])
	})
}

func symbolLess(left, right Symbol) bool {
	if left.Location != right.Location {
		return locationLess(left.Location, right.Location)
	}
	if left.Name != right.Name {
		return left.Name < right.Name
	}
	if left.Kind != right.Kind {
		return left.Kind < right.Kind
	}
	return left.Detail < right.Detail
}

func locationLess(left, right Location) bool {
	if left.File != right.File {
		return left.File < right.File
	}
	if left.Line != right.Line {
		return left.Line < right.Line
	}
	return left.Column < right.Column
}

func callLess(left, right Call) bool {
	if symbolLess(left.Symbol, right.Symbol) {
		return true
	}
	if symbolLess(right.Symbol, left.Symbol) {
		return false
	}
	for index := 0; index < min(len(left.CallSites), len(right.CallSites)); index++ {
		if left.CallSites[index] != right.CallSites[index] {
			return locationLess(left.CallSites[index], right.CallSites[index])
		}
	}
	return len(left.CallSites) < len(right.CallSites)
}

func callHierarchyLess(left, right CallHierarchy) bool {
	if symbolLess(left.Symbol, right.Symbol) {
		return true
	}
	if symbolLess(right.Symbol, left.Symbol) {
		return false
	}
	for index := 0; index < min(len(left.Calls), len(right.Calls)); index++ {
		if callLess(left.Calls[index], right.Calls[index]) {
			return true
		}
		if callLess(right.Calls[index], left.Calls[index]) {
			return false
		}
	}
	return len(left.Calls) < len(right.Calls)
}

func callHierarchySymbol(item protocol.CallHierarchyItem) Symbol {
	detail := ""
	if item.Detail != nil {
		detail = *item.Detail
	}
	return Symbol{
		Name:     item.Name,
		Kind:     symbolKindName(item.Kind),
		Detail:   detail,
		Location: locationFromRange(item.URI, item.SelectionRange),
	}
}

// symbolKindNames follows LSP's contiguous SymbolKind values, 1 through 26.
// Slot zero and values beyond the table map to unknown.
var symbolKindNames = [...]string{
	"unknown", "file", "module", "namespace", "package", "class", "method",
	"property", "field", "constructor", "enum", "interface", "function", "variable",
	"constant", "string", "number", "boolean", "array", "object", "key", "null",
	"enum_member", "struct", "event", "operator", "type_parameter",
}

func symbolKindName(kind protocol.SymbolKind) string {
	if kind >= protocol.SymbolKind(len(symbolKindNames)) {
		return symbolKindNames[0]
	}
	return symbolKindNames[kind]
}

// signatureHelpFromProtocol converts a signature help result into the shape
// a coding agent reads. A server with nothing to say about the call site
// answers null, which is an empty result rather than a failure.
func signatureHelpFromProtocol(result *protocol.SignatureHelp) (SignatureHelp, error) {
	if result == nil || len(result.Signatures) == 0 {
		return SignatureHelp{}, nil
	}

	active := activeSignatureIndex(result)
	help := SignatureHelp{
		Signatures:      make([]Signature, len(result.Signatures)),
		ActiveSignature: active,
		ActiveParameter: activeParameterIndex(result, active),
	}
	for i, signature := range result.Signatures {
		labels, err := parameterLabels(signature)
		if err != nil {
			return SignatureHelp{}, err
		}
		help.Signatures[i] = Signature{
			Label:         signature.Label,
			Documentation: textFromTooltip(signature.Documentation),
			Parameters:    labels,
		}
	}
	return help, nil
}

// activeSignatureIndex reads which signature the server means. The spec
// defaults an omitted index, and one past the end of the server's own list,
// to the first signature.
//
// Precondition: result holds at least one signature, so the index it returns
// is always a valid one for callers to index Signatures with.
func activeSignatureIndex(result *protocol.SignatureHelp) int {
	if result.ActiveSignature == nil {
		return 0
	}
	index := int(*result.ActiveSignature)
	if index < 0 || index >= len(result.Signatures) {
		return 0
	}
	return index
}

// activeParameterIndex reads which parameter of the active signature the
// cursor is on. Since LSP 3.16 the active signature carries its own
// activeParameter, which takes precedence over the whole result's. Either
// one defaults to the first parameter when it is absent, and when it names a
// parameter the active signature does not hold.
//
// A server may also send an explicit null, meaning no parameter is active at
// all. That answer is only legal for a client that advertises
// noActiveParameterSupport, which Waythrough does not, so it reads as absent.
func activeParameterIndex(result *protocol.SignatureHelp, activeSignature int) int {
	signature := result.Signatures[activeSignature]

	index, ok := signature.ActiveParameter.Get()
	if !ok {
		index, ok = result.ActiveParameter.Get()
	}
	if !ok || int(index) >= len(signature.Parameters) {
		return 0
	}
	return int(index)
}

// parameterLabels reads each parameter's label. handshake() advertises no
// textDocument.signatureHelp capabilities, so a spec-compliant server must
// answer with a label string, not with a pair of offsets into the signature
// label.
func parameterLabels(signature protocol.SignatureInformation) ([]string, error) {
	labels := make([]string, len(signature.Parameters))
	for i, parameter := range signature.Parameters {
		label, ok := parameter.Label.(protocol.String)
		if !ok {
			return nil, fmt.Errorf(
				"signatureHelp for %q: unsupported parameter label shape %T "+
					"(labelOffsetSupport was not advertised)",
				signature.Label, parameter.Label)
		}
		labels[i] = string(label)
	}
	return labels, nil
}

// diagnosticsFromReport converts a pull diagnostic report into Diagnostics.
// It handles only the full report. An unchanged report says "the same as the
// report you already hold", which a server may only send in answer to a
// previousResultId, and Diagnostics never sends one.
func diagnosticsFromReport(
	requestedPath string, report protocol.DocumentDiagnosticReport,
) ([]Diagnostic, error) {
	full, ok := report.(*protocol.RelatedFullDocumentDiagnosticReport)
	if !ok {
		return nil, fmt.Errorf(
			"diagnostic for %s: unsupported report shape %T (no previousResultId was sent)",
			requestedPath, report)
	}

	// full.RelatedDocuments holds diagnostics for other files this one
	// affects. A caller asked about one file, so it gets one file's answer.
	return diagnosticsFromProtocol(full.Items), nil
}

// diagnosticsFromProtocol converts protocol diagnostics, whether pulled or
// pushed, into Diagnostics. It never returns nil, so a clean file is an
// empty list rather than a missing one.
func diagnosticsFromProtocol(items []protocol.Diagnostic) []Diagnostic {
	diagnostics := make([]Diagnostic, len(items))
	for i, item := range items {
		source, _ := item.Source.Get()
		diagnostics[i] = Diagnostic{
			StartLine:   int(item.Range.Start.Line) + 1,
			StartColumn: int(item.Range.Start.Character) + 1,
			EndLine:     int(item.Range.End.Line) + 1,
			EndColumn:   int(item.Range.End.Character) + 1,
			Severity:    severityName(item.Severity),
			Message:     textFromTooltip(item.Message),
			Source:      source,
			Code:        codeText(item.Code),
		}
	}
	return diagnostics
}

// severityName gives a severity the name a reader knows it by, rather than
// the number the protocol sends. A severity the server left out has no name.
func severityName(severity protocol.DiagnosticSeverity) string {
	switch severity {
	case protocol.DiagnosticSeverityError:
		return "error"
	case protocol.DiagnosticSeverityWarning:
		return "warning"
	case protocol.DiagnosticSeverityInformation:
		return "information"
	case protocol.DiagnosticSeverityHint:
		return "hint"
	default:
		return ""
	}
}

// codeText flattens a diagnostic's code, which the protocol allows as either
// a number or a string, into the text a coding agent reads. An absent code
// flattens to the empty string.
func codeText(code protocol.ProgressToken) string {
	switch v := code.(type) {
	case protocol.String:
		return string(v)
	case protocol.Integer:
		return strconv.Itoa(int(v))
	default:
		return ""
	}
}

// textFromTooltip flattens a field the protocol allows as either a plain
// string or MarkupContent — a signature's documentation, a diagnostic's
// message — into the text a coding agent reads. An absent field flattens to
// the empty string.
func textFromTooltip(tooltip protocol.InlayHintTooltip) string {
	switch v := tooltip.(type) {
	case protocol.String:
		return string(v)
	case *protocol.MarkupContent:
		if v == nil {
			return ""
		}
		return v.Value
	default:
		return ""
	}
}

// editsFromWorkspaceEdit converts a rename result into Edits, sorted by
// file then position so callers see a deterministic order regardless of
// Go's randomized map iteration over WorkspaceEdit.Changes. It handles only
// Changes: handshake() advertises no workspace.workspaceEdit capabilities,
// so a spec-compliant server must answer with Changes, not DocumentChanges.
func editsFromWorkspaceEdit(result *protocol.WorkspaceEdit) ([]Edit, error) {
	if result == nil {
		return nil, nil
	}
	if len(result.DocumentChanges) > 0 {
		return nil, errors.New(
			"rename: unsupported result shape: documentChanges " +
				"(workspace.workspaceEdit.documentChanges was not advertised)")
	}

	var edits []Edit
	for docURI, textEdits := range result.Changes {
		path := filePathFromURI(docURI)
		for _, te := range textEdits {
			edits = append(edits, Edit{
				File:        path,
				StartLine:   int(te.Range.Start.Line) + 1,
				StartColumn: int(te.Range.Start.Character) + 1,
				EndLine:     int(te.Range.End.Line) + 1,
				EndColumn:   int(te.Range.End.Character) + 1,
				NewText:     te.NewText,
			})
		}
	}
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].File != edits[j].File {
			return edits[i].File < edits[j].File
		}
		if edits[i].StartLine != edits[j].StartLine {
			return edits[i].StartLine < edits[j].StartLine
		}
		return edits[i].StartColumn < edits[j].StartColumn
	})
	return edits, nil
}

func filePathFromURI(docURI uri.URI) string {
	platform := uri.PlatformPOSIX
	if runtime.GOOS == "windows" {
		platform = uri.PlatformWindows
	}
	return uri.FsPathFor(docURI, platform, false)
}

func locationFromProtocol(loc protocol.Location) Location {
	return locationFromRange(loc.URI, loc.Range)
}

func locationFromRange(docURI uri.URI, sourceRange protocol.Range) Location {
	return Location{
		File:   filePathFromURI(docURI),
		Line:   int(sourceRange.Start.Line) + 1,
		Column: int(sourceRange.Start.Character) + 1,
	}
}

// configuredNamed finds the configured server called name. A name that matches
// none of them comes back with the names that would have matched: a coding
// agent picks a server by name, so the error it reads has to leave it able
// to make the call work, rather than guess again.
//
// servers is fixed by NewManager and never written again, so reading it
// needs no lock.
func (m *Manager) configuredNamed(name string) (*configuredServer, error) {
	server, ok := m.servers[name]
	if ok {
		return server, nil
	}
	if len(m.servers) == 0 {
		return nil, fmt.Errorf("no language server named %q: none is configured", name)
	}

	configured := make([]string, 0, len(m.servers))
	for configuredName := range m.servers {
		configured = append(configured, configuredName)
	}
	sort.Strings(configured)
	return nil, fmt.Errorf("no language server named %q; configured servers: %s",
		name, strings.Join(configured, ", "))
}

// instancesNamed lists every instance of the named server, one per
// workspace root a request has needed.
func (m *Manager) instancesNamed(name string) ([]*serverProcess, error) {
	server, err := m.configuredNamed(name)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	procs := make([]*serverProcess, 0, len(server.instances))
	for _, proc := range server.instances {
		procs = append(procs, proc)
	}
	return procs, nil
}

// Shutdown sends `shutdown` and `exit` to every running server and waits
// for its process to exit, killing it after shutdownGrace if it does not.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.shuttingDown = true
	procs := make([]*serverProcess, 0, len(m.servers))
	for _, server := range m.servers {
		for _, proc := range server.instances {
			procs = append(procs, proc)
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, proc := range procs {
		proc := proc
		wg.Add(1)
		go func() {
			defer wg.Done()
			proc.shutdown(ctx, m.shutdownGrace)
		}()
	}
	wg.Wait()
	return nil
}

// serverProcess is one managed language-server subprocess at one workspace
// root, across however many spawn attempts it takes: its current OS
// process, its LSP session, and its readiness state.
//
// entry, root, checkout, logger, restartCh and stoppingCh outlive every attempt and
// are never reassigned, so any goroutine may read them without the lock.
// Every other field here belongs to one attempt, and beginAttempt replaces
// it.
type serverProcess struct {
	entry config.LanguageServer
	root  string
	// checkout is the version-control checkout the request that created
	// this instance came from, and is empty for none. See pickInstance.
	checkout   string
	logger     *slog.Logger
	restartCh  chan struct{}
	stoppingCh chan struct{}
	// counters outlives every attempt and has its own lock.
	counters instanceCounters

	mu sync.Mutex
	// generation counts the attempts this server has made. The process of a
	// retired attempt can still speak while its replacement starts, so
	// every readiness signal carries the generation that produced it and
	// the signals from an older one are dropped.
	generation int
	cmd        *exec.Cmd
	// stderrLog is nil unless debug logging asked for this server's stderr.
	// It belongs to the attempt that spawned it, and only wait may flush it.
	stderrLog *serverLog
	// stderrTail and messages explain the current attempt, and lastFailure
	// the latest one that ended. See recordFailure and messageShown.
	stderrTail   *stderrTail
	messages     []string
	lastFailure  string
	server       protocol.Server
	conn         jsonrpc2.Conn
	capabilities protocol.ServerCapabilities
	status       Status
	// attemptStartedAt is when beginAttempt claimed this attempt, and
	// readyAt is when it passed its readiness gate, zero until then.
	attemptStartedAt time.Time
	readyAt          time.Time
	readyCh          chan struct{}
	retiredCh        chan struct{}
	exitedCh         chan struct{}
	active           map[string]bool
	everSawToken     bool
	retiring         bool
	shuttingDown     bool
	supervised       chan struct{}
	openFiles        map[string]openFile
	// pushed holds what a push-mode server published for each file this
	// attempt has synced, and stays nil for a server that pulls. See
	// pushedDiagnostics.
	pushed map[string]*pushedDiagnostics
	// syncSlot holds one token while a file sync of this attempt runs. Each
	// attempt gets its own, so a sync stuck writing to a retired process
	// never delays the replacement. It is a channel rather than a mutex so
	// that a caller can stop waiting when its context ends.
	syncSlot chan struct{}
	// workspaceFiles is what this attempt's server has been told about the
	// files on disk. See syncWorkspace.
	workspaceFiles map[string]fileStamp
	// indexed holds the files the current process is known to have read. See
	// symbolIndex.learn.
	indexed map[string]bool
	// revision counts the times changed files were reported to a server.
	revision int
	// inUse counts the requests about each file that are not over yet. See
	// beginUse.
	inUse map[string]int
}

// serverAttempt identifies one concrete LSP connection. A generation alone
// cannot prove identity while a replacement is published, and a connection
// alone cannot say whether its retirement has begun.
type serverAttempt struct {
	generation int
	server     protocol.Server
	conn       jsonrpc2.Conn
	syncSlot   chan struct{}
}

// attemptState is what a waiter needs to know about a server at one
// instant: which attempt it is on, how that attempt is doing, and the two
// channels that wake the waiter when either changes.
type attemptState struct {
	generation int
	status     Status
	// readyCh closes when this attempt reaches Ready or Failed, and when it
	// is retired while still starting.
	readyCh chan struct{}
	// retiredCh closes when a later attempt begins, which is the only wake
	// a caller gets when the attempt it is waiting past has already settled.
	retiredCh chan struct{}
}

// openFile is what the server was last told about a document Waythrough
// has synced to it, so syncFile can tell didOpen from didChange and bump
// the version LSP requires on every change.
type openFile struct {
	content string
	version int32
	// resend makes the next sync send the content even if it is the same.
	resend bool
	// closed keeps the version of a document the server no longer holds, so
	// that reopening it never reuses a version.
	closed bool
}

func (p *serverProcess) currentServer() protocol.Server {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.server
}

// diagnosticsArePulled reports whether this server answers requests for a
// file's diagnostics, rather than publishing them on its own.
//
// It reads the status in the same lock hold as the capability, because a
// restart clears what the retired attempt advertised: a server between two
// attempts has said nothing yet about what it supports, and reading that
// silence as push mode would wait for publications from an attempt that
// has not been told about the file.
func (p *serverProcess) diagnosticsArePulled(name string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.status != StatusReady {
		return false, fmt.Errorf("language server %q restarted while this call was in flight", name)
	}
	return !p.receivesPushedDiagnostics(), nil
}

// syncForCallHierarchy gives attempt the current state of the workspace and
// then of path. The callers it is about to list are usually in other files.
func (p *serverProcess) syncForCallHierarchy(
	ctx context.Context, place Location, attempt serverAttempt,
) error {
	path := place.File
	if err := p.syncWorkspace(ctx, path); err != nil {
		return err
	}
	if err := p.syncFileOnAttempt(ctx, path, attempt); err != nil {
		return fmt.Errorf("sync call hierarchy file: %w", err)
	}
	_, err := indexOn(p, attempt).learnMentions(ctx, place)
	return err
}

// callHierarchyAttempt captures the connection in the same lock hold that
// validates its status and capability. Every later hierarchy step validates
// this token again, so retirement cannot turn a stale response into success.
func (p *serverProcess) callHierarchyAttempt(name string) (serverAttempt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.status != StatusReady || p.retiring || p.shuttingDown ||
		p.server == nil || p.conn == nil {
		return serverAttempt{}, fmt.Errorf(
			"language server %q restarted while this call was in flight", name)
	}

	supported := false
	switch provider := p.capabilities.CallHierarchyProvider.(type) {
	case protocol.Boolean:
		supported = bool(provider)
	case *protocol.CallHierarchyOptions:
		supported = provider != nil
	case *protocol.CallHierarchyRegistrationOptions:
		supported = provider != nil
	}
	if !supported {
		return serverAttempt{}, refused(fmt.Errorf(
			"language server %q does not support call hierarchy", name))
	}
	return serverAttempt{
		generation: p.generation,
		server:     p.server,
		conn:       p.conn,
		syncSlot:   p.syncSlot,
	}, nil
}

func (p *serverProcess) validateCallHierarchyAttempt(
	name string, attempt serverAttempt,
) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.attemptIsCurrent(attempt) {
		return fmt.Errorf("language server %q restarted while this call was in flight", name)
	}
	return nil
}

// attemptIsCurrent is called only while p.mu is held.
func (p *serverProcess) attemptIsCurrent(attempt serverAttempt) bool {
	return p.status == StatusReady && !p.retiring && !p.shuttingDown &&
		p.generation == attempt.generation && p.server == attempt.server
}

// syncFile tells the language server about path's current on-disk content:
// didOpen the first time, didChange whenever the content has moved on since
// the last sync. A tool call always reads disk fresh, so a coding agent's
// unsaved edits are invisible to Waythrough by design.
func (p *serverProcess) syncFile(ctx context.Context, path string) error {
	attempt, err := p.syncAttempt(path)
	if err != nil {
		return err
	}
	return p.syncFileOnAttempt(ctx, path, attempt)
}

// syncAttempt returns the ready attempt to sync path on.
func (p *serverProcess) syncAttempt(path string) (serverAttempt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.status != StatusReady || p.retiring || p.server == nil {
		return serverAttempt{}, fmt.Errorf("language server restarted while syncing %s", path)
	}
	return serverAttempt{
		generation: p.generation, server: p.server, syncSlot: p.syncSlot,
	}, nil
}

// syncFileOnAttempt holds the attempt's sync slot from the file read through
// the open-file update. Without it, two concurrent calls could both find the
// file unopened and send didOpen twice, or send one version number with two
// different texts. The read sits inside the hold so the newest text always
// goes out last.
func (p *serverProcess) syncFileOnAttempt(
	ctx context.Context, path string, attempt serverAttempt,
) error {
	if err := acquireSyncSlot(ctx, attempt, path); err != nil {
		return err
	}
	defer func() { <-attempt.syncSlot }()
	return p.syncFileHoldingSlot(ctx, path, attempt)
}

// syncFileHoldingSlot is syncFileOnAttempt for a caller that already holds
// the attempt's sync slot.
func (p *serverProcess) syncFileHoldingSlot(
	ctx context.Context, path string, attempt serverAttempt,
) error {
	content, err := readSourceFile(ctx, path)
	if err != nil {
		return refused(fmt.Errorf("read file: %w", err))
	}
	text := string(content)

	ext := filepath.Ext(path)
	languageID, ok := p.entry.Filetypes[ext]
	if !ok {
		return refused(fmt.Errorf("no languageId configured for extension %q", ext))
	}

	p.mu.Lock()
	if !p.attemptIsCurrent(attempt) {
		p.mu.Unlock()
		return fmt.Errorf("language server restarted while syncing %s", path)
	}
	prev, wasOpen := p.openFiles[path]
	wasOpen = wasOpen && !prev.closed
	next, changed := nextOpenFile(prev, wasOpen, text)
	notesPush := changed && p.receivesPushedDiagnostics()
	var mark pushSyncMark
	if notesPush {
		mark = p.notePushSync(path, next.version)
	}
	p.mu.Unlock()

	synced, err := notifyDocument(ctx, attempt.server, path, languageID, text, prev, wasOpen)
	if err != nil {
		if notesPush {
			p.mu.Lock()
			if p.attemptIsCurrent(attempt) {
				p.revertPushSync(path, mark)
			}
			p.mu.Unlock()
		}
		return err
	}

	p.mu.Lock()
	if !p.attemptIsCurrent(attempt) {
		p.mu.Unlock()
		return fmt.Errorf("language server restarted while syncing %s", path)
	}
	if p.openFiles == nil {
		p.openFiles = make(map[string]openFile)
	}
	p.openFiles[path] = synced
	p.mu.Unlock()

	return nil
}

// notifyDocument tells server about text: didOpen when the file was not yet
// open, didChange when it was open with other text, and nothing when the
// server already holds this text. It returns what the server now holds.
//
// Each notification names itself in its error. The two share a return path
// but not a cause, so one shared wrap would label a failed didOpen as a
// didChange, and vice versa.
func notifyDocument(
	ctx context.Context,
	server protocol.Server,
	path, languageID, text string,
	prev openFile,
	wasOpen bool,
) (openFile, error) {
	docURI := uri.File(path)
	next, changed := nextOpenFile(prev, wasOpen, text)
	if !changed {
		return prev, nil
	}
	if !wasOpen {
		err := server.DidOpen(ctx, &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{
				URI:        docURI,
				LanguageID: protocol.LanguageKind(languageID),
				Version:    next.version,
				Text:       text,
			},
		})
		if err != nil {
			return openFile{}, fmt.Errorf("didOpen: %w", err)
		}
		return next, nil
	}

	err := server.DidChange(ctx, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: docURI},
			Version:                next.version,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: text},
		},
	})
	if err != nil {
		return openFile{}, fmt.Errorf("didChange: %w", err)
	}
	return next, nil
}

// nextOpenFile is what the server will hold once it is told about text, and
// whether telling it takes a notification at all. syncFileOnAttempt and
// notifyDocument both decide from it, so the version a push-mode attempt
// expects to see published is always the version the notification carries.
func nextOpenFile(prev openFile, wasOpen bool, text string) (openFile, bool) {
	if !wasOpen {
		return openFile{content: text, version: prev.version + 1}, true
	}
	if prev.content == text && !prev.resend {
		return prev, false
	}
	return openFile{content: text, version: prev.version + 1}, true
}

// acquireSyncSlot waits for the attempt's sync slot or for ctx to end. A
// notification write ignores its context, so a server that stops reading
// holds the slot until its process is stopped. Restart and shutdown never
// take the slot, which keeps them able to stop that process.
func acquireSyncSlot(ctx context.Context, attempt serverAttempt, path string) error {
	if attempt.syncSlot == nil {
		panic("lsp: file sync on an attempt with no sync slot")
	}
	select {
	case attempt.syncSlot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for file sync of %s: %w", path, ctx.Err())
	}
}

// beginSupervision reserves this server for one supervisor goroutine. It
// reports false when a supervisor already owns it, so no two goroutines can
// ever call exec.Cmd.Wait on the same process.
func (p *serverProcess) beginSupervision() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.supervised != nil || p.shuttingDown {
		return false
	}
	p.supervised = make(chan struct{})
	return true
}

// endSupervision reports that the supervisor goroutine has returned, which
// is what a shutdown waits for before it calls this server stopped.
func (p *serverProcess) endSupervision() {
	p.mu.Lock()
	supervised := p.supervised
	p.mu.Unlock()

	// runServer runs only once beginSupervision has reserved this server,
	// so the channel a shutdown may be waiting on always exists here.
	close(supervised)
}

// requestRestart asks the supervisor for a fresh attempt that does not
// spend the crash budget. The channel holds one request: a second request
// that arrives before the supervisor takes the first asks for the same
// thing, so dropping it costs nothing. The same lock hold marks the current
// attempt retiring, so no in-flight operation can accept a later response in
// the gap between queuing the restart and sending shutdown.
func (p *serverProcess) requestRestart(generation int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation {
		return
	}
	select {
	case p.restartCh <- struct{}{}:
	default:
	}
	if p.cmd != nil {
		p.retiring = true
	}
}

// takeRestartRequest reports whether a restart was asked for, and consumes
// the request when it was.
func (p *serverProcess) takeRestartRequest() bool {
	select {
	case <-p.restartCh:
		return true
	default:
		return false
	}
}

// awaitRestart parks the supervisor of a server that spent its crash
// budget. It reports true when a restart was asked for, and false when the
// server is shutting down or ctx ended, in which case the supervisor
// returns and this server is over.
func (p *serverProcess) awaitRestart(ctx context.Context) bool {
	select {
	case <-p.restartCh:
		return true
	case <-p.stoppingCh:
		return false
	case <-ctx.Done():
		return false
	}
}

// beginAttempt starts a new attempt and clears the state the previous one
// left behind, so a server that failed once can become ready again, and so
// the replacement is told about a document from scratch rather than sent a
// change on top of a version only the retired session ever held.
//
// It reports false once a shutdown has begun. That read and the decision to
// spawn share this one lock hold, and shutdown sets the flag in the same
// hold that reads the process to stop, so no attempt can slip between the
// two and leave a subprocess nobody stops.
//
// It closes the outgoing readyCh, when the attempt it belonged to never
// reached Ready or Failed, and always closes the outgoing retiredCh, so
// every waiter wakes and moves on to this attempt rather than waiting on a
// channel this server has abandoned.
//
// files is what the scan before this attempt found on disk.
func (p *serverProcess) beginAttempt(files map[string]fileStamp) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.shuttingDown {
		return 0, false
	}

	if p.status == StatusStarting {
		close(p.readyCh)
	}
	close(p.retiredCh)

	// A restart asked for since the last attempt exited is this attempt.
	// Left queued, it would make the next crash look requested.
	select {
	case <-p.restartCh:
	default:
	}

	p.generation++
	p.cmd = nil
	p.conn = nil
	p.stderrLog = nil
	p.stderrTail = &stderrTail{}
	p.messages = nil
	p.readyCh = make(chan struct{})
	p.retiredCh = make(chan struct{})
	p.exitedCh = make(chan struct{})
	p.active = nil
	p.everSawToken = false
	p.retiring = false
	p.openFiles = nil
	p.indexed = nil
	p.pushed = nil
	p.syncSlot = make(chan struct{}, 1)
	p.workspaceFiles = files
	p.capabilities = protocol.ServerCapabilities{}
	p.status = StatusStarting
	p.attemptStartedAt = time.Now()
	p.readyAt = time.Time{}

	return p.generation, true
}

// startProcess spawns this attempt's process and publishes it as the
// process this server currently owns. Until it does, p.cmd is nil, so a
// spawn that fails cannot leave a caller waiting on the exit of a process
// from an attempt that is already over.
//
// A shutdown that begins while the spawn is in flight looked for a process
// this attempt had not published yet, so this attempt ends its own child
// rather than let it outlive the manager. runServer skips proc.wait on an
// error, which leaves the Wait below as the one Wait this process gets, and
// Go allows exactly one.
func (p *serverProcess) startProcess(ctx context.Context, generation int) error {
	cmd := exec.CommandContext(ctx, p.entry.Command, p.entry.Args...)
	cmd.Env = serverEnvironment(os.Environ(), p.entry.Env)

	// A language server explains a bad start on its own stderr, and that is
	// the one account of it Waythrough can offer. Capturing it costs a
	// record per line, so only a debug logger opts in; every other run
	// keeps just the end of the stream, to explain a failure.
	var stderrLog *serverLog
	tail := &stderrTail{}
	cmd.Stderr = tail
	cmd.WaitDelay = stderrDrainMax
	if p.logger.Enabled(ctx, slog.LevelDebug) {
		stderrLog = newServerLog(p.logger, p.entry.Name)
		cmd.Stderr = io.MultiWriter(tail, stderrLog)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe for %s: %w", p.entry.Command, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe for %s: %w", p.entry.Command, err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", p.entry.Command, err)
	}

	stream := newLSPStream(pipeRWC{ReadCloser: stdout, WriteCloser: stdin})
	_, conn, server := protocol.NewClient(
		ctx, &client{proc: p, generation: generation}, stream)

	p.mu.Lock()
	stopping := p.shuttingDown
	if !stopping {
		p.cmd = cmd
		p.stderrLog = stderrLog
		p.stderrTail = tail
		p.server = server
		p.conn = conn
	}
	p.mu.Unlock()

	if !stopping {
		return nil
	}

	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	// This attempt never published its process, so wait will not run for it
	// and this is the only place its stderr can be flushed.
	if stderrLog != nil {
		stderrLog.flush()
	}
	return fmt.Errorf("start %s: %w", p.entry.Command, errShutdownBegan)
}

// serverEnvironment is the environment a language server starts with: the
// one Waythrough inherited, then each configured variable in name order. A
// configured variable wins over an inherited one of the same name, because
// os/exec keeps the last value it sees for a name.
func serverEnvironment(inherited []string, configured map[string]string) []string {
	names := make([]string, 0, len(configured))
	for name := range configured {
		names = append(names, name)
	}
	sort.Strings(names)

	environment := make([]string, 0, len(inherited)+len(names))
	environment = append(environment, inherited...)
	for _, name := range names {
		environment = append(environment, name+"="+configured[name])
	}
	return environment
}

// errShutdownBegan reports a spawn abandoned because the manager is
// stopping. It is not a fault of the language server, and no restart
// follows it: the supervisor returns instead.
var errShutdownBegan = errors.New("shutdown began before the language server could start")

func (p *serverProcess) handshake(ctx context.Context, root string) error {
	p.mu.Lock()
	server := p.server
	p.mu.Unlock()

	initializationOptions, err := p.entry.InitializationOptionsJSON()
	if err != nil {
		return err
	}
	rootURI := uri.File(root)
	workDoneProgress := true
	versionSupport := true
	hierarchicalSymbols := true
	result, err := server.Initialize(ctx, &protocol.InitializeParams{
		RootURI:               &rootURI,
		InitializationOptions: initializationOptions,
		Capabilities: protocol.ClientCapabilities{
			Window: &protocol.WindowClientCapabilities{WorkDoneProgress: &workDoneProgress},
			TextDocument: &protocol.TextDocumentClientCapabilities{
				CallHierarchy: &protocol.CallHierarchyClientCapabilities{},
				// Nested symbols carry the range of each name apart from
				// that of its body. The older form does not.
				DocumentSymbol: &protocol.DocumentSymbolClientCapabilities{
					HierarchicalDocumentSymbolSupport: &hierarchicalSymbols,
				},
				// versionSupport lets a server say which content its
				// published diagnostics describe, which is how Waythrough
				// tells them from a publication about older content.
				PublishDiagnostics: &protocol.PublishDiagnosticsClientCapabilities{
					VersionSupport: &versionSupport,
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}

	// This response is the only time the server states what it can do, so
	// keep it: a request for a feature the server never advertised has to
	// fail here rather than travel to a server that will not answer it.
	p.mu.Lock()
	p.capabilities = result.Capabilities
	p.mu.Unlock()

	if err := server.Initialized(ctx, &protocol.InitializedParams{}); err != nil {
		return fmt.Errorf("initialized: %w", err)
	}
	return nil
}

// negotiateReadiness decides, after the handshake, how this server becomes
// ready. handshake mode is ready immediately. progress mode waits for
// debounce to learn whether the server opens a WorkDoneProgress token at
// all; token open/close tracking in tokenCreated/tokenClosed handles
// marking it ready once real progress reporting is seen.
func (p *serverProcess) negotiateReadiness(
	ctx context.Context, debounce time.Duration, generation int,
) {
	if p.entry.Readiness == config.ReadinessHandshake {
		p.markReady(generation)
		return
	}

	timer := time.NewTimer(debounce)
	defer timer.Stop()

	select {
	case <-timer.C:
		p.mu.Lock()
		saw := p.everSawToken
		p.mu.Unlock()
		if !saw {
			p.markReady(generation)
		}
	case <-ctx.Done():
	}
}

func (p *serverProcess) tokenCreated(generation int, key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation {
		return
	}
	if p.active == nil {
		p.active = make(map[string]bool)
	}
	p.active[key] = true
	p.everSawToken = true
}

func (p *serverProcess) tokenClosed(generation int, key string) {
	p.mu.Lock()
	stale := generation != p.generation
	if !stale {
		delete(p.active, key)
	}
	empty := len(p.active) == 0
	p.mu.Unlock()

	if stale {
		return
	}
	if empty {
		p.markReady(generation)
	}
}

// markReady, markFailed, tokenCreated and tokenClosed each take the attempt
// that is speaking, and do nothing for an attempt this server has already
// replaced. A graceful stop leaves the retired process able to speak while
// its replacement starts, so without that check a signal from the process a
// restart just ended could report the replacement ready before the
// replacement had indexed anything.
func (p *serverProcess) markReady(generation int) {
	p.mu.Lock()
	stale := generation != p.generation || p.status != StatusStarting || isClosed(p.exitedCh)
	if !stale {
		p.status = StatusReady
		p.readyAt = time.Now()
		close(p.readyCh)
	}
	p.mu.Unlock()

	// Logging outside the lock hold keeps a debug handler's write to stderr
	// off the path every waiter and every tool call takes through p.mu.
	if stale {
		return
	}
	p.logger.Debug("language server ready",
		slog.String("server", p.entry.Name),
		slog.Int("attempt", generation))
}

func (p *serverProcess) markFailed(generation int) {
	p.mu.Lock()
	stale := generation != p.generation || p.status == StatusFailed
	if !stale {
		wasStarting := p.status == StatusStarting
		p.status = StatusFailed
		if wasStarting {
			close(p.readyCh)
		}
	}
	p.mu.Unlock()

	if stale {
		return
	}
	// A server that has spent its crash budget answers nothing until
	// something restarts it, so this is a warning rather than a trace.
	p.logger.Warn("language server gave up after repeated exits",
		slog.String("server", p.entry.Name),
		slog.Int("attempt", generation))
}

func (p *serverProcess) snapshot() attemptState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return attemptState{
		generation: p.generation,
		status:     p.status,
		readyCh:    p.readyCh,
		retiredCh:  p.retiredCh,
	}
}

// wait blocks until the current process attempt exits. Only runServer's
// loop calls this: exec.Cmd.Wait may only be called once per process.
func (p *serverProcess) wait() error {
	p.mu.Lock()
	cmd := p.cmd
	stderrLog := p.stderrLog
	exited := p.exitedCh
	p.mu.Unlock()
	if cmd == nil {
		return nil
	}
	exit := cmd.Wait()

	// Wait returns only once the goroutine copying this process's stderr
	// has finished, so this flush is the sole remaining writer and the
	// last partial line the server wrote is safe to read here.
	if stderrLog != nil {
		stderrLog.flush()
	}
	close(exited)
	if exit != nil {
		return fmt.Errorf("%w", exit)
	}
	return nil
}

func (p *serverProcess) shutdownRequested() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.shuttingDown
}

// shutdown ends this server for good: no later attempt may spawn, the
// attempt running now is stopped, and shutdown returns only once the
// supervisor goroutine has returned. That last wait is what makes the
// promise whole, since a spawn already in flight ends its own child and the
// supervisor returns after it.
func (p *serverProcess) shutdown(ctx context.Context, killGrace time.Duration) {
	p.mu.Lock()
	firstCall := !p.shuttingDown
	p.shuttingDown = true
	p.retiring = true
	generation := p.generation
	supervised := p.supervised
	if firstCall {
		close(p.stoppingCh)
	}
	p.mu.Unlock()

	p.stopAttempt(ctx, killGrace, generation)

	if supervised == nil {
		return
	}
	<-supervised
}

// stopAttempt ends the process of one attempt: `shutdown` and `exit` first,
// then a kill once killGrace has elapsed. It does nothing for an attempt
// this server has already replaced, so a restart cannot stop the very
// replacement it asked for, and nothing for an attempt that never spawned a
// process, so a failed spawn cannot leave this waiting on an exit that will
// never come.
func (p *serverProcess) stopAttempt(
	ctx context.Context, killGrace time.Duration, generation int,
) {
	p.mu.Lock()
	if generation != p.generation {
		p.mu.Unlock()
		return
	}
	cmd := p.cmd
	if cmd == nil {
		p.mu.Unlock()
		return
	}
	p.retiring = true
	server := p.server
	exited := p.exitedCh
	p.mu.Unlock()

	select {
	case <-exited:
		return
	default:
	}

	if server != nil {
		sayGoodbye(ctx, server)
	}

	select {
	case <-exited:
	case <-time.After(killGrace):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		// The kill closes the process's pipes, so whatever request the
		// supervisor still has in flight fails and it reaches proc.wait,
		// which is the one writer that closes this channel.
		<-exited
	}
}

// sayGoodbye asks server to shut down and exit, for goodbyeMax at most.
//
// The requests run on their own goroutine because writing one ignores its
// context: a server that stopped reading would hold the caller for ever,
// and the caller is the one that kills it. That kill closes the pipe, which
// is what ends a goroutine left behind here.
func sayGoodbye(ctx context.Context, server protocol.Server) {
	ctx, cancel := context.WithTimeout(ctx, goodbyeMax)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Shutdown(ctx)
		_ = server.Exit(ctx)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	cancel()
}
