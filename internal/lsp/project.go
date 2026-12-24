package lsp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// OutlineSymbol is one symbol a file declares. Depth is 0 at the top level,
// and EndLine is the last line of its body.
type OutlineSymbol struct {
	Symbol
	Depth   int
	EndLine int
}

// Outline lists what a file declares, in the order of the text.
func (m *Manager) Outline(
	ctx context.Context, name, file string,
) (_ []OutlineSymbol, err error) {
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return nil, err
	}
	index, err := newSymbolIndex(proc)
	if err != nil {
		return nil, err
	}
	symbols, err := index.fileSymbols(ctx, path)
	if err != nil {
		return nil, err
	}
	outline := make([]OutlineSymbol, len(symbols))
	for position, symbol := range symbols {
		outline[position] = OutlineSymbol{
			Symbol: Symbol{
				Name: symbol.label, Kind: symbolKindName(symbol.kind),
				Detail: symbol.detail, Location: symbol.name.Location,
			},
			Depth: symbol.depth, EndLine: symbol.body.endLine,
		}
	}
	return outline, nil
}

// Implementations lists what implements the interface, protocol, or
// multimethod at a position.
func (m *Manager) Implementations(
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
	if !proc.implements() {
		return nil, refused(fmt.Errorf(
			"language server %q does not support finding implementations", name))
	}
	index, err := newSymbolIndex(proc)
	if err != nil {
		return nil, err
	}
	place := Location{File: path, Line: line, Column: column}
	if _, err := index.learnMentions(ctx, place); err != nil {
		return nil, err
	}
	spans, err := index.implementation(ctx, place)
	if err != nil {
		return nil, err
	}
	locations := make([]Location, len(spans))
	for position, implementation := range spans {
		locations[position] = implementation.Location
	}
	return locations, nil
}

// ProjectRoot is a project that a server was not started for.
type ProjectRoot struct {
	Server string
	Root   string
}

// FindSymbols asks the project's servers for the symbols whose name matches
// query, by each server's own idea of a match. With a file, only the server
// that name names is asked, at the root it serves file from. It also returns
// the projects that were not asked. See projectServers.
func (m *Manager) FindSymbols(
	ctx context.Context, name, file, query string,
) ([]Symbol, []ProjectRoot, error) {
	servers, skipped, err := m.projectServers(ctx, name, file)
	if err != nil {
		return nil, nil, err
	}
	var symbols []Symbol
	for _, proc := range servers {
		found, err := m.findSymbolsOn(ctx, proc, query)
		if err != nil {
			return nil, nil, err
		}
		symbols = append(symbols, found...)
	}
	return symbols, skipped, nil
}

func (m *Manager) findSymbolsOn(
	ctx context.Context, proc *serverProcess, query string,
) (_ []Symbol, err error) {
	started := time.Now()
	defer func() { proc.recordRequest(started, err) }()
	if err := m.waitReady(ctx, proc, m.readinessTimeout, 0); err != nil {
		return nil, err
	}
	if !proc.findsSymbols() {
		return nil, refused(fmt.Errorf(
			"language server %q does not find symbols by name", proc.entry.Name))
	}
	if err := proc.syncWorkspace(ctx, ""); err != nil {
		return nil, err
	}
	index, err := newSymbolIndex(proc)
	if err != nil {
		return nil, err
	}
	files, _, err := index.learnNames(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	// A server caps its list of approximate matches, and then can leave out
	// the very symbol with this name. So that one is looked up apart.
	symbols, err := index.symbolsNamed(ctx, files, query)
	if err != nil {
		return nil, err
	}
	result, err := index.attempt.server.Symbols(ctx, &protocol.WorkspaceSymbolParams{Query: query})
	if err != nil {
		return nil, fmt.Errorf("symbols matching %q: %w", query, err)
	}
	matches, err := symbolsFromResult(result)
	if err != nil {
		return nil, fmt.Errorf("symbols matching %q: %w", query, err)
	}
	return withoutRepeats(append(symbols, matches...)), nil
}

// symbolsNamed lists the symbols of files whose name is exactly name.
func (x *symbolIndex) symbolsNamed(
	ctx context.Context, files []string, name string,
) ([]Symbol, error) {
	var named []Symbol
	for _, file := range files {
		symbols, err := x.fileSymbols(ctx, file)
		if err != nil {
			return nil, err
		}
		for _, symbol := range symbols {
			if symbol.label == name {
				named = append(named, Symbol{
					Name: symbol.label, Kind: symbolKindName(symbol.kind),
					Location: symbol.name.Location,
				})
			}
		}
	}
	return named, nil
}

// withoutRepeats drops a symbol listed twice, as clojure-lsp lists each one
// of a file that is both Clojure and ClojureScript. A server can place a
// symbol at its body rather than its name, so the line and name identify it.
func withoutRepeats(symbols []Symbol) []Symbol {
	type identity struct {
		name, file string
		line       int
	}
	seen := make(map[identity]bool, len(symbols))
	return slices.DeleteFunc(symbols, func(symbol Symbol) bool {
		key := identity{symbol.Name, symbol.Location.File, symbol.Location.Line}
		repeated := seen[key]
		seen[key] = true
		return repeated
	})
}

func symbolsFromResult(result protocol.WorkspaceSymbolResult) ([]Symbol, error) {
	switch value := result.(type) {
	case nil:
		return nil, nil
	case protocol.SymbolInformationSlice:
		symbols := make([]Symbol, len(value))
		for index, information := range value {
			symbols[index] = Symbol{
				Name: information.Name, Kind: symbolKindName(information.Kind),
				Location: locationFromProtocol(information.Location),
			}
			if information.ContainerName != nil {
				symbols[index].Detail = *information.ContainerName
			}
		}
		return symbols, nil
	case protocol.WorkspaceSymbolSlice:
		symbols := make([]Symbol, len(value))
		for index, symbol := range value {
			symbols[index] = Symbol{
				Name: symbol.Name, Kind: symbolKindName(symbol.Kind),
				Location: workspaceSymbolLocation(symbol.Location),
			}
			if symbol.ContainerName != nil {
				symbols[index].Detail = *symbol.ContainerName
			}
		}
		return symbols, nil
	default:
		return nil, fmt.Errorf("unsupported result shape %T", result)
	}
}

// workspaceSymbolLocation reads a location that may lack a range, which
// stands for the start of the file.
func workspaceSymbolLocation(location protocol.WorkspaceSymbolLocation) Location {
	switch value := location.(type) {
	case *protocol.Location:
		return locationFromProtocol(*value)
	case *protocol.LocationUriOnly:
		return Location{File: filePathFromURI(uri.URI(value.URI)), Line: 1, Column: 1}
	default:
		return Location{}
	}
}

// ReadyServer is one server that can answer.
type ReadyServer struct {
	Name    string
	Root    string
	Startup time.Duration
}

// WaitUntilReady starts the project's servers together and returns once
// every one can answer. With a file it waits only for the server name names,
// at the root it serves file from. It also returns the projects whose server
// was not started. See projectServers.
func (m *Manager) WaitUntilReady(
	ctx context.Context, name, file string,
) ([]ReadyServer, []ProjectRoot, error) {
	servers, skipped, err := m.projectServers(ctx, name, file)
	if err != nil {
		return nil, nil, err
	}
	// The servers run already, so the waits overlap. Their number is bounded
	// by the configured servers and maxWorkspaceRootsPerServer.
	errs := make([]error, len(servers))
	var waits sync.WaitGroup
	for index, proc := range servers {
		waits.Add(1)
		go func() {
			defer waits.Done()
			errs[index] = m.waitReady(ctx, proc, m.readinessTimeout, 0)
		}()
	}
	waits.Wait()
	// A server that failed for good is worth more to the caller than one
	// that is still starting, so it is not hidden behind it.
	for _, err := range errs {
		if err != nil && !strings.Contains(err.Error(), StillStarting) {
			return nil, nil, err
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}

	ready := make([]ReadyServer, len(servers))
	for index, proc := range servers {
		stats := m.instanceStats(proc, time.Now())
		// One can crash while the others are still being waited for.
		if !proc.isReady() {
			return nil, nil, fmt.Errorf("language server %q (%s) %s again",
				proc.entry.Name, proc.root, StillStarting)
		}
		ready[index] = ReadyServer{
			Name: proc.entry.Name, Root: proc.root,
			Startup: time.Duration(stats.StartupMilliseconds) * time.Millisecond,
		}
	}
	return ready, skipped, nil
}

// projectServers starts and returns the servers a question about the whole
// workspace goes to. With a file it is the one server name names. Without,
// it is every configured server that handles a file of the workspace:
// starting one for a language that is not used would only cost memory.
//
// A workspace can hold several projects side by side, each with a server
// process of its own, and one process can take gigabytes. So only the
// outermost project of each server is started here, next to those that run
// already, and the rest are returned for the caller to be told about.
func (m *Manager) projectServers(
	ctx context.Context, name, file string,
) ([]*serverProcess, []ProjectRoot, error) {
	if file != "" {
		path, err := m.resolvePath(ctx, file)
		if err != nil {
			return nil, nil, err
		}
		proc, err := m.ensureSupervisor(ctx, name, filepath.Dir(path))
		if err != nil {
			return nil, nil, err
		}
		return []*serverProcess{proc}, nil, nil
	}

	roots, err := m.findProjectRoots(ctx)
	if err != nil {
		return nil, nil, err
	}
	var servers []*serverProcess
	var skipped []ProjectRoot
	for _, server := range slices.Sorted(maps.Keys(roots)) {
		started := m.runningIn(server)
		if len(started) == 0 {
			proc, err := m.ensureSupervisor(ctx, server, roots[server][0])
			if err != nil {
				return nil, nil, err
			}
			started = append(started, proc)
		}
		servers = append(servers, started...)
		for _, root := range roots[server] {
			// A project inside another shares its process.
			if !slices.ContainsFunc(started, func(proc *serverProcess) bool {
				return pathWithin(root, proc.root)
			}) {
				skipped = append(skipped, ProjectRoot{Server: server, Root: root})
			}
		}
	}
	if len(servers) == 0 {
		return nil, nil, refused(fmt.Errorf(
			"no file in %s has an extension that a configured language server handles", m.root))
	}
	return servers, skipped, nil
}

// runningIn lists the instances of server for projects of the workspace, in
// the order of their roots. A failed one counts, so that a question meets
// its error.
func (m *Manager) runningIn(server string) []*serverProcess {
	m.mu.Lock()
	defer m.mu.Unlock()
	var running []*serverProcess
	for _, root := range slices.Sorted(maps.Keys(m.servers[server].instances)) {
		if pathWithin(root, m.root) || pathWithin(m.root, root) {
			running = append(running, m.servers[server].instances[root])
		}
	}
	return running
}

// findProjectRoots lists, for each server that handles a file of the
// workspace, the roots of the projects that hold such files, outermost
// first.
func (m *Manager) findProjectRoots(ctx context.Context) (map[string][]string, error) {
	type serverDirectory struct{ server, directory string }
	seen := make(map[serverDirectory]bool)
	entries := 0
	err := filepath.WalkDir(m.root+string(filepath.Separator),
		func(path string, entry fs.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("stopped: %w", err)
			}
			entries++
			if entries > maxWorkspaceEntries {
				return fmt.Errorf("more than %d files and directories", maxWorkspaceEntries)
			}
			if walkErr != nil {
				return nil //nolint:nilerr // What cannot be listed cannot be read.
			}
			if entry.IsDir() {
				if entries > 1 && isSkippedDirectory(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			for _, server := range m.servers {
				if _, handled := server.entry.Filetypes[filepath.Ext(path)]; handled {
					directory := filepath.Dir(filepath.Clean(path))
					seen[serverDirectory{server.entry.Name, directory}] = true
				}
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("look for source files in %s: %w", m.root, err)
	}

	roots := make(map[string][]string)
	for key := range seen {
		root, found, err := rootFromMarkers(ctx, key.directory,
			m.servers[key.server].entry.RootMarkers)
		if err != nil {
			return nil, err
		}
		if !found {
			root = m.root
		}
		if !slices.Contains(roots[key.server], root) {
			roots[key.server] = append(roots[key.server], root)
		}
	}
	for _, found := range roots {
		slices.SortFunc(found, func(left, right string) int {
			return cmp.Or(cmp.Compare(strings.Count(left, "/"), strings.Count(right, "/")),
				strings.Compare(left, right))
		})
	}
	return roots, nil
}

func (p *serverProcess) isReady() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status == StatusReady
}
