package editor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// addExploreTools registers the tools that answer about a project as a
// whole, or about more than one symbol at a time.
func addExploreTools(server *mcp.Server, e *editor) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "analyze_impact",
		Description: "Find everything a change to the symbol at a file position can reach: " +
			"its users, their users, and so on to the entry points, with the tests among " +
			"them. It also lists every mention of those names in the project's text that " +
			"the language server cannot explain, such as dynamic lookups and configuration, " +
			"which need reading. Use it before changing a function others depend on.",
	}, e.analyzeImpact)
	mcp.AddTool(server, &mcp.Tool{
		Name: "find_symbol",
		Description: "Find symbols in the project by name, without knowing the file. " +
			"Give a file to search only the project and language of that file.",
	}, e.findSymbol)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_file_symbols",
		Description: "List what a file declares, with the lines each declaration spans.",
	}, e.listFileSymbols)
	mcp.AddTool(server, &mcp.Tool{
		Name: "list_implementations",
		Description: "List what implements the interface, protocol, or multimethod at a " +
			"file position.",
	}, e.listImplementations)
	mcp.AddTool(server, &mcp.Tool{
		Name: "wait_until_ready",
		Description: "Start the language servers this project needs, and wait until they " +
			"can answer. Give a file to wait only for the server of that file.",
	}, e.waitUntilReady)
	mcp.AddTool(server, &mcp.Tool{
		Name: "get_hints",
		Description: "Find new code that a language server cannot follow, such as a function " +
			"reached only by a name in a string or a configuration file, and learn what to " +
			"write instead. Without arguments it checks the lines not committed yet. Use it " +
			"after writing code, before you finish.",
	}, e.getHints)
}

type impactInput struct {
	position
	Depth      int `json:"depth,omitempty" jsonschema:"levels of users to follow; 0 follows all"`
	MaxSymbols int `json:"max_symbols,omitempty" jsonschema:"most affected symbols; 0 means 500"`
}

type outputSymbol struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
	location
}

type affectedSymbol struct {
	outputSymbol
	Depth      int      `json:"depth"`
	Via        string   `json:"via"`
	Site       location `json:"site"`
	Text       string   `json:"text,omitempty"`
	EntryPoint bool     `json:"entry_point"`
	Test       bool     `json:"test"`
}

type unresolvedMention struct {
	Name  string `json:"name"`
	Depth int    `json:"depth"`
	location
	Text string `json:"text"`
}

type impactOutput struct {
	Targets  []outputSymbol   `json:"targets"`
	Affected []affectedSymbol `json:"affected"`
	// UnresolvedMentions need reading: no symbol explains them.
	UnresolvedMentions []unresolvedMention `json:"unresolved_mentions"`
	// Gaps says what was left out. It is empty when the analysis finished.
	Gaps []string `json:"gaps"`
	// FilesIndexed counts the files the server had missed until this call.
	FilesIndexed int `json:"files_indexed"`
}

type symbolQuery struct {
	Query string `json:"query" jsonschema:"the name, or part of it"`
	File  string `json:"file,omitempty" jsonschema:"any file of the project to search"`
}

// projectRoot is a project no server was started for, to save its memory.
type projectRoot struct {
	Server string `json:"server"`
	Root   string `json:"root"`
}

type symbolsOutput struct {
	Symbols []outputSymbol `json:"symbols"`
	// NotSearched lists the projects of the workspace this answer lacks.
	NotSearched []projectRoot `json:"not_searched"`
}

type fileSymbolOutput struct {
	outputSymbol
	EndLine int `json:"end_line"`
	Depth   int `json:"depth"`
}

type fileSymbolsOutput struct {
	Symbols []fileSymbolOutput `json:"symbols"`
}

type readinessInput struct {
	File string `json:"file,omitempty" jsonschema:"a file the server must answer for"`
}

type hintsInput struct {
	Files []string `json:"files,omitempty" jsonschema:"files to check; empty means all changed"`
	Since string   `json:"since,omitempty" jsonschema:"git revision; check only later changes"`
}

type hint struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	location
	Message string `json:"message"`
	Text    string `json:"text"`
	// NamedAt is where the string or data file holds the name.
	NamedAt   *location `json:"named_at,omitempty"`
	NamedText string    `json:"named_text,omitempty"`
}

type hintsOutput struct {
	Hints []hint `json:"hints"`
	// Gaps says what was not checked. It is empty when everything was.
	Gaps         []string `json:"gaps"`
	FilesChecked int      `json:"files_checked"`
}

type readyServer struct {
	Server              string `json:"server"`
	Root                string `json:"root"`
	Status              string `json:"status"`
	StartupMilliseconds int64  `json:"startup_ms"`
}

type readinessOutput struct {
	Servers []readyServer `json:"servers"`
	// NotStarted lists the projects of the workspace that have no server yet.
	// A request for one of their files starts it.
	NotStarted []projectRoot `json:"not_started"`
}

func (e *editor) analyzeImpact(
	ctx context.Context, _ *mcp.CallToolRequest, in impactInput,
) (*mcp.CallToolResult, impactOutput, error) {
	name, err := e.resolveTarget(in.position)
	if err != nil {
		return nil, impactOutput{}, err
	}
	options := lsp.ImpactOptions{DepthMax: in.Depth, SymbolsMax: in.MaxSymbols}
	if options.SymbolsMax == 0 {
		options.SymbolsMax = lsp.DefaultImpactSymbols
	}
	impact, err := e.manager.Impact(ctx, name, in.File, in.Line, in.Column, options)
	if err != nil {
		return nil, impactOutput{}, err
	}

	out := impactOutput{
		Targets:            make([]outputSymbol, len(impact.Targets)),
		Affected:           make([]affectedSymbol, len(impact.Affected)),
		UnresolvedMentions: make([]unresolvedMention, len(impact.Mentions)),
		Gaps:               append([]string{}, impact.Gaps...),
		FilesIndexed:       impact.Learned,
	}
	for index, target := range impact.Targets {
		out.Targets[index] = toOutputSymbol(target)
	}
	for index, affected := range impact.Affected {
		out.Affected[index] = affectedSymbol{
			outputSymbol: toOutputSymbol(affected.Symbol),
			Depth:        affected.Depth, Via: affected.Via,
			Site: toLocation(affected.Site), Text: affected.Text,
			EntryPoint: affected.EntryPoint, Test: affected.Test,
		}
	}
	for index, mention := range impact.Mentions {
		out.UnresolvedMentions[index] = unresolvedMention{
			Name: mention.Name, Depth: mention.Depth, Text: mention.Text,
			location: toLocation(mention.Location),
		}
	}
	return nil, out, nil
}

func (e *editor) findSymbol(
	ctx context.Context, _ *mcp.CallToolRequest, in symbolQuery,
) (*mcp.CallToolResult, symbolsOutput, error) {
	if in.Query == "" {
		return nil, symbolsOutput{}, fmt.Errorf("query must not be empty")
	}
	name, err := e.serverForOptionalFile(in.File)
	if err != nil {
		return nil, symbolsOutput{}, err
	}
	symbols, skipped, err := e.manager.FindSymbols(ctx, name, in.File, in.Query)
	if err != nil {
		return nil, symbolsOutput{}, err
	}
	out := symbolsOutput{
		Symbols: make([]outputSymbol, len(symbols)), NotSearched: toProjectRoots(skipped),
	}
	for index, symbol := range symbols {
		out.Symbols[index] = toOutputSymbol(symbol)
	}
	return nil, out, nil
}

func (e *editor) listFileSymbols(
	ctx context.Context, _ *mcp.CallToolRequest, in document,
) (*mcp.CallToolResult, fileSymbolsOutput, error) {
	name, err := e.serverForFile(in.File)
	if err != nil {
		return nil, fileSymbolsOutput{}, err
	}
	symbols, err := e.manager.Outline(ctx, name, in.File)
	if err != nil {
		return nil, fileSymbolsOutput{}, err
	}
	out := fileSymbolsOutput{Symbols: make([]fileSymbolOutput, len(symbols))}
	for index, symbol := range symbols {
		out.Symbols[index] = fileSymbolOutput{
			outputSymbol: toOutputSymbol(symbol.Symbol),
			EndLine:      symbol.EndLine, Depth: symbol.Depth,
		}
	}
	return nil, out, nil
}

func (e *editor) listImplementations(
	ctx context.Context, _ *mcp.CallToolRequest, in position,
) (*mcp.CallToolResult, locationsOutput, error) {
	name, err := e.resolveTarget(in)
	if err != nil {
		return nil, locationsOutput{}, err
	}
	locations, err := e.manager.Implementations(ctx, name, in.File, in.Line, in.Column)
	if err != nil {
		return nil, locationsOutput{}, err
	}
	return nil, toLocationsOutput(locations), nil
}

func (e *editor) waitUntilReady(
	ctx context.Context, request *mcp.CallToolRequest, in readinessInput,
) (*mcp.CallToolResult, readinessOutput, error) {
	name, err := e.serverForOptionalFile(in.File)
	if err != nil {
		return nil, readinessOutput{}, err
	}
	servers, skipped, err := e.manager.WaitUntilReady(ctx, name, in.File)
	// Bounded by ctx, which ends with the call or its session, and by the
	// server, whose start either completes or fails for good. The manager
	// blocks for its own readiness timeout on each pass; the pause covers a
	// server that crashed as it became ready.
	for err != nil && strings.Contains(err.Error(), lsp.StillStarting) &&
		!reportsWaiting(request) {
		select {
		case <-ctx.Done():
			return nil, readinessOutput{}, err
		case <-time.After(readinessRetryPause):
		}
		servers, skipped, err = e.manager.WaitUntilReady(ctx, name, in.File)
	}
	if err != nil {
		return nil, readinessOutput{}, err
	}
	out := readinessOutput{
		Servers: make([]readyServer, len(servers)), NotStarted: toProjectRoots(skipped),
	}
	for index, server := range servers {
		out.Servers[index] = readyServer{
			Server: server.Name, Root: server.Root, Status: "ready",
			StartupMilliseconds: server.Startup.Milliseconds(),
		}
	}
	return nil, out, nil
}

// ReportWaitingMeta is the request metadata with which waythrough's own
// command asks wait_until_ready to return while a server is still starting,
// so that it can tell its user, and call again.
const ReportWaitingMeta = "waythrough/report_waiting"

const readinessRetryPause = 200 * time.Millisecond

func reportsWaiting(request *mcp.CallToolRequest) bool {
	return request.Params.Meta[ReportWaitingMeta] == true
}

func (e *editor) getHints(
	ctx context.Context, _ *mcp.CallToolRequest, in hintsInput,
) (*mcp.CallToolResult, hintsOutput, error) {
	options := lsp.HintOptions{Files: in.Files, Since: in.Since}
	if len(options.Files) == 0 && options.Since == "" {
		options.Since = "HEAD"
	}
	found, err := e.manager.Hints(ctx, options)
	if err != nil {
		return nil, hintsOutput{}, err
	}
	out := hintsOutput{
		Hints: make([]hint, len(found.Hints)), Gaps: append([]string{}, found.Gaps...),
		FilesChecked: found.Files,
	}
	for index, one := range found.Hints {
		out.Hints[index] = hint{
			Kind: one.Kind, Name: one.Name, Message: one.Message, Text: one.Text,
			location: toLocation(one.Location), NamedText: one.NamedText,
		}
		if one.NamedAt.File != "" {
			namedAt := toLocation(one.NamedAt)
			out.Hints[index].NamedAt = &namedAt
		}
	}
	return nil, out, nil
}

// serverForOptionalFile is serverForFile for a tool whose question is about
// the whole project unless a file narrows it.
func (e *editor) serverForOptionalFile(file string) (string, error) {
	if file == "" {
		return "", nil
	}
	return e.serverForFile(file)
}

func toProjectRoots(roots []lsp.ProjectRoot) []projectRoot {
	converted := make([]projectRoot, len(roots))
	for index, one := range roots {
		converted[index] = projectRoot{Server: one.Server, Root: one.Root}
	}
	return converted
}

func toLocation(place lsp.Location) location {
	return location{File: place.File, Line: place.Line, Column: place.Column}
}

func toOutputSymbol(symbol lsp.Symbol) outputSymbol {
	return outputSymbol{
		Name: symbol.Name, Kind: symbol.Kind, Detail: symbol.Detail,
		location: toLocation(symbol.Location),
	}
}
