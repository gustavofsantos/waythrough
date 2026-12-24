package lsp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const (
	// maxLearnedFiles bounds the unindexed files one request opens.
	maxLearnedFiles = 2_000
	// maxSymbolDepth bounds how deep a server may nest a file's symbols.
	maxSymbolDepth = 64
)

// span is a place with an end. Lines and columns are 1-based, and the end
// is exclusive, as in LSP.
type span struct {
	Location
	endLine   int
	endColumn int
}

func (s span) contains(place Location) bool {
	if s.File != place.File {
		return false
	}
	afterStart := place.Line > s.Line || place.Line == s.Line && place.Column >= s.Column
	beforeEnd := place.Line < s.endLine || place.Line == s.endLine && place.Column < s.endColumn
	return afterStart && beforeEnd
}

func spanFromProtocol(location protocol.Location) span {
	return span{
		Location:  locationFromProtocol(location),
		endLine:   int(location.Range.End.Line) + 1,
		endColumn: int(location.Range.End.Character) + 1,
	}
}

// fileSymbol is a symbol a file declares. body is all of it, and name just
// its name.
type fileSymbol struct {
	label  string
	detail string
	kind   protocol.SymbolKind
	body   span
	name   span
	depth  int
}

// symbolIndex asks one attempt of one language server. It never syncs the
// workspace: the request it serves did, and an analysis made of many
// questions needs them all answered from one state of the code.
type symbolIndex struct {
	proc    *serverProcess
	attempt serverAttempt
	// revision is the serverProcess.revision the answers are about.
	revision int
	// symbols caches each file's symbols for the life of the request.
	symbols map[string][]fileSymbol
	lines   map[string][]string
}

func newSymbolIndex(proc *serverProcess) (*symbolIndex, error) {
	attempt, err := proc.syncAttempt(proc.root)
	if err != nil {
		return nil, err
	}
	return indexOn(proc, attempt), nil
}

func indexOn(proc *serverProcess, attempt serverAttempt) *symbolIndex {
	proc.mu.Lock()
	revision := proc.revision
	proc.mu.Unlock()
	return &symbolIndex{
		proc: proc, attempt: attempt, revision: revision,
		symbols: make(map[string][]fileSymbol), lines: make(map[string][]string),
	}
}

// handles tells whether this server, at this root, answers for file.
func (x *symbolIndex) handles(file string) bool {
	_, handled := x.proc.entry.Filetypes[filepath.Ext(file)]
	return handled && pathWithin(file, x.proc.root)
}

func at(place Location) protocol.TextDocumentPositionParams {
	return textDocumentPosition(place.File, place.Line, place.Column)
}

func (x *symbolIndex) definition(ctx context.Context, place Location) ([]span, error) {
	result, err := x.attempt.server.Definition(ctx,
		&protocol.DefinitionParams{TextDocumentPositionParams: at(place)})
	if err != nil {
		return nil, fmt.Errorf("definition: %w", err)
	}
	return spansFromResult(result)
}

func (x *symbolIndex) implementation(ctx context.Context, place Location) ([]span, error) {
	if !x.proc.implements() {
		return nil, refused(fmt.Errorf(
			"language server %q does not support finding implementations", x.proc.entry.Name))
	}
	result, err := x.attempt.server.Implementation(ctx,
		&protocol.ImplementationParams{TextDocumentPositionParams: at(place)})
	if err != nil {
		return nil, fmt.Errorf("implementation: %w", err)
	}
	return spansFromResult(result)
}

func (x *symbolIndex) references(ctx context.Context, place Location) ([]span, error) {
	locations, err := x.attempt.server.References(ctx, &protocol.ReferenceParams{
		TextDocumentPositionParams: at(place),
		Context:                    protocol.ReferenceContext{IncludeDeclaration: false},
	})
	if err != nil {
		return nil, fmt.Errorf("references: %w", err)
	}
	spans := make([]span, len(locations))
	for index, location := range locations {
		spans[index] = spanFromProtocol(location)
	}
	return spans, nil
}

func spansFromResult(result protocol.DefinitionResult) ([]span, error) {
	// An empty array has no element to tell its type by, and decodes as
	// links. It means that nothing was found.
	if links, isLinks := result.(protocol.DefinitionLinkSlice); isLinks && len(links) == 0 {
		return nil, nil
	}
	switch value := result.(type) {
	case nil:
		return nil, nil
	case *protocol.Location:
		if value == nil {
			return nil, nil
		}
		return []span{spanFromProtocol(*value)}, nil
	case protocol.LocationSlice:
		spans := make([]span, len(value))
		for index, location := range value {
			spans[index] = spanFromProtocol(location)
		}
		return spans, nil
	default:
		return nil, fmt.Errorf(
			"unsupported result shape %T (linkSupport was not advertised)", result)
	}
}

// fileSymbols lists what file declares, in the order of the text.
func (x *symbolIndex) fileSymbols(ctx context.Context, file string) ([]fileSymbol, error) {
	if symbols, cached := x.symbols[file]; cached {
		return symbols, nil
	}
	if !x.proc.listsFileSymbols() {
		return nil, refused(fmt.Errorf(
			"language server %q does not list the symbols of a file", x.proc.entry.Name))
	}
	result, err := x.attempt.server.DocumentSymbol(ctx, &protocol.DocumentSymbolParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
	})
	if err != nil {
		return nil, fmt.Errorf("symbols of %s: %w", file, err)
	}
	var symbols []fileSymbol
	switch value := result.(type) {
	case nil:
	case protocol.DocumentSymbolSlice:
		symbols = appendDocumentSymbols(nil, file, value, 0)
	case protocol.SymbolInformationSlice:
		for _, information := range value {
			symbols = append(symbols, x.flatSymbol(ctx, file, information))
		}
	default:
		return nil, fmt.Errorf("symbols of %s: unsupported result shape %T", file, result)
	}
	slices.SortStableFunc(symbols, func(left, right fileSymbol) int {
		return compareLocations(left.body.Location, right.body.Location)
	})
	x.symbols[file] = symbols
	return symbols, nil
}

// appendDocumentSymbols flattens symbols. The depth limit bounds the
// recursion, since a server decides how deep it nests them.
func appendDocumentSymbols(
	flat []fileSymbol, file string, symbols []protocol.DocumentSymbol, depth int,
) []fileSymbol {
	if depth >= maxSymbolDepth {
		return flat
	}
	document := uri.File(file)
	for _, symbol := range symbols {
		detail := ""
		if symbol.Detail != nil {
			detail = *symbol.Detail
		}
		flat = append(flat, fileSymbol{
			label: symbol.Name, detail: detail, kind: symbol.Kind, depth: depth,
			body: spanFromProtocol(protocol.Location{URI: document, Range: symbol.Range}),
			name: spanFromProtocol(protocol.Location{URI: document, Range: symbol.SelectionRange}),
		})
		flat = appendDocumentSymbols(flat, file, symbol.Children, depth+1)
	}
	return flat
}

// flatSymbol reads the older answer, which gives the whole symbol's range
// and leaves its name to be found in the text.
func (x *symbolIndex) flatSymbol(
	ctx context.Context, file string, information protocol.SymbolInformation,
) fileSymbol {
	body := spanFromProtocol(protocol.Location{
		URI: uri.File(file), Range: information.Location.Range,
	})
	name := body
	if line, err := x.line(ctx, body.Location); err == nil {
		from := byteOffset(line, body.Column)
		if offsets := wholeWords(line[from:], information.Name); len(offsets) > 0 {
			name.Column = utf16Column(line, from+offsets[0])
			name.endLine = name.Line
			name.endColumn = utf16Column(line, from+offsets[0]+len(information.Name))
		}
	}
	return fileSymbol{label: information.Name, kind: information.Kind, body: body, name: name}
}

func (x *symbolIndex) line(ctx context.Context, place Location) (string, error) {
	lines, cached := x.lines[place.File]
	if !cached {
		content, err := readSourceFile(ctx, place.File)
		if err != nil {
			return "", err
		}
		lines = strings.Split(string(content), "\n")
		x.lines[place.File] = lines
	}
	if place.Line < 1 || place.Line > len(lines) {
		return "", fmt.Errorf("%s:%d: %w", place.File, place.Line, errNoSourceLine)
	}
	return strings.TrimSuffix(lines[place.Line-1], "\r"), nil
}

// learn makes the server index those of files it has not, and returns how
// many there were.
//
// A server can leave files out of its index with no error: clojure-lsp
// indexes nothing when it cannot run the project's build tool, and then its
// references cover only the files that were opened. A file the server finds
// no symbols in is either empty of them or not indexed, so it is opened,
// which makes a server read it. A file is checked once per attempt.
//
// Without a list of a file's symbols there is no telling which files the
// server has read, and it is left to its own index.
func (x *symbolIndex) learn(ctx context.Context, files []string) (int, error) {
	if !x.proc.listsFileSymbols() {
		return 0, nil
	}
	unknown, err := x.unindexed(ctx, files)
	if err != nil {
		return 0, err
	}
	if len(unknown) > maxLearnedFiles {
		return 0, fmt.Errorf("the language server has not indexed %d files that mention "+
			"this name, more than the %d that can be opened; run waythrough doctor FILE "+
			"to see why it does not index the project", len(unknown), maxLearnedFiles)
	}

	learned := 0
	for _, file := range unknown {
		if err := x.open(ctx, file); err != nil {
			return 0, err
		}
		delete(x.symbols, file)
		// Asking about the file makes the server finish reading it.
		symbols, err := x.fileSymbols(ctx, file)
		if err != nil {
			if ctx.Err() != nil {
				return 0, err
			}
			// Not marked, so that whoever needs these symbols meets the
			// error, and the next request tries again.
			continue
		}
		if len(symbols) > 0 {
			learned++
		}
		// The holder of a use is looked for by range, and these have none.
		if !describesText(symbols) {
			x.symbols[file] = nil
		}
		x.proc.markIndexed(file, x.attempt)
	}
	return learned, nil
}

// unindexed lists those of files the server has not shown it has read.
func (x *symbolIndex) unindexed(ctx context.Context, files []string) ([]string, error) {
	var unknown []string
	for _, file := range files {
		if !x.handles(file) || x.proc.isIndexed(file, x.attempt) {
			continue
		}
		symbols, err := x.fileSymbols(ctx, file)
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		if err == nil && describesText(symbols) {
			x.proc.markIndexed(file, x.attempt)
			continue
		}
		unknown = append(unknown, file)
	}
	return unknown, nil
}

// describesText tells whether symbols came from an analysis of the file.
// For a file it has not analyzed, clojure-lsp can still list the keys of a
// data file, all of them empty and at its start.
func describesText(symbols []fileSymbol) bool {
	return slices.ContainsFunc(symbols, func(symbol fileSymbol) bool {
		return symbol.body.endLine > symbol.body.Line || symbol.body.endColumn > symbol.body.Column
	})
}

func (x *symbolIndex) open(ctx context.Context, file string) error {
	err := x.proc.syncFileOnAttempt(ctx, file, x.attempt)
	var unreadable refusedError
	if errors.As(err, &unreadable) && ctx.Err() == nil {
		return nil
	}
	return err
}

// resend sends file to the server again, last, so that a server which
// answers for a file once it has read that file has read the rest too.
func (x *symbolIndex) resend(ctx context.Context, file string) error {
	if err := acquireSyncSlot(ctx, x.attempt, file); err != nil {
		return err
	}
	defer func() { <-x.attempt.syncSlot }()
	return x.proc.resendFile(ctx, file, x.attempt)
}

// changedSince tells whether the code changed since the index was made. The
// server is told of a change whenever any session asks it something, so the
// answers of one analysis can then be about different states of the code. It
// fails when the server restarted, because then they came from two processes.
func (x *symbolIndex) changedSince(ctx context.Context, text checkoutText) (bool, error) {
	textChanged, err := text.changed(ctx)
	if err != nil {
		return false, err
	}
	current, err := x.proc.scanWorkspace(ctx, maxWorkspaceEntries)
	if err != nil {
		return false, err
	}
	x.proc.mu.Lock()
	defer x.proc.mu.Unlock()
	if !x.proc.attemptIsCurrent(x.attempt) {
		return false, fmt.Errorf(
			"language server %q restarted during the analysis", x.proc.entry.Name)
	}
	return textChanged || x.proc.revision != x.revision ||
		len(workspaceEvents(x.proc.workspaceFiles, current)) > 0, nil
}

// wordsAt returns the word at place, and the longer one that some languages
// would read there, where a name can hold characters such as a hyphen. They
// serve where no server has said how long the name is.
func (x *symbolIndex) wordsAt(ctx context.Context, place Location) ([]string, error) {
	line, err := x.line(ctx, place)
	if err != nil {
		return nil, err
	}
	offset := byteOffset(line, place.Column)
	wordWhere := func(isPart func(rune) bool) string {
		tail := strings.TrimLeftFunc(line[offset:], isPart)
		begin := len(strings.TrimRightFunc(line[:offset], isPart))
		return line[begin : len(line)-len(tail)]
	}
	var words []string
	for _, word := range []string{
		wordWhere(isNameRune),
		wordWhere(func(character rune) bool {
			return isNameRune(character) || strings.ContainsRune("-?!*+<>='", character)
		}),
	} {
		if strings.ContainsFunc(word, isNameRune) && !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return words, nil
}

// nameOf is the unqualified name that symbol covers, or "" when it covers
// none. A server can include the qualifier, as in m/total.
func (x *symbolIndex) nameOf(ctx context.Context, symbol span) (string, error) {
	line, err := x.line(ctx, symbol.Location)
	if err != nil {
		return "", err
	}
	if symbol.endLine != symbol.Line || symbol.endColumn <= symbol.Column {
		return "", nil
	}
	text := line[byteOffset(line, symbol.Column):byteOffset(line, symbol.endColumn)]
	if strings.ContainsFunc(text, unicode.IsSpace) {
		return "", nil
	}
	name := text[strings.LastIndexAny(text, "/.#:")+1:]
	if !strings.ContainsFunc(name, isNameRune) {
		return "", nil
	}
	return name, nil
}

// namesAt returns what a text search should look for to find the symbol at
// place: its name where the server knows it, and else every likely reading.
func (x *symbolIndex) namesAt(ctx context.Context, place Location) ([]string, error) {
	definitions, err := x.definition(ctx, place)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, definition := range definitions {
		name, err := x.nameOf(ctx, definition)
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		if err == nil && name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		return names, nil
	}
	return x.wordsAt(ctx, place)
}

// learnMentions makes the server index every project file that mentions
// the symbol at place, so that its answer about that symbol can cover them.
func (x *symbolIndex) learnMentions(ctx context.Context, place Location) (int, error) {
	if !x.proc.listsFileSymbols() {
		return 0, nil
	}
	names, err := x.namesAt(ctx, place)
	if err != nil || len(names) == 0 {
		return 0, err
	}
	_, learned, err := x.learnNames(ctx, names)
	if err != nil || learned == 0 {
		return learned, err
	}
	return learned, x.resend(ctx, place.File)
}

// learnNames makes the server index every project file that mentions one of
// names. It returns those files, and how many the server had not indexed.
func (x *symbolIndex) learnNames(
	ctx context.Context, names []string,
) (files []string, learned int, err error) {
	if !x.proc.listsFileSymbols() {
		return nil, 0, nil
	}
	files, err = projectTextFiles(ctx, x.proc.root)
	if err != nil {
		return nil, 0, err
	}
	files = slices.DeleteFunc(files, func(file string) bool { return !x.handles(file) })
	scan, err := findMentions(ctx, x.proc.root, files, names)
	if err != nil {
		return nil, 0, err
	}
	learned, err = x.learn(ctx, scan.files)
	return scan.files, learned, err
}

// learnMentions is symbolIndex.learnMentions for a request that asks one
// question.
func (p *serverProcess) learnMentions(ctx context.Context, place Location) (int, error) {
	index, err := newSymbolIndex(p)
	if err != nil {
		return 0, err
	}
	return index.learnMentions(ctx, place)
}

// markIndexed and isIndexed remember, for one attempt, the files its server
// is known to have read.
func (p *serverProcess) markIndexed(file string, attempt serverAttempt) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.attemptIsCurrent(attempt) {
		return
	}
	if p.indexed == nil {
		p.indexed = make(map[string]bool)
	}
	p.indexed[file] = true
}

func (p *serverProcess) isIndexed(file string, attempt serverAttempt) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attemptIsCurrent(attempt) && p.indexed[file]
}

// The next three say whether the server offers a feature. A request for one
// it does not offer might never be answered.

func (p *serverProcess) implements() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	enabled, isSwitch := p.capabilities.ImplementationProvider.(protocol.Boolean)
	return p.capabilities.ImplementationProvider != nil && (!isSwitch || bool(enabled))
}

func (p *serverProcess) listsFileSymbols() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	enabled, isSwitch := p.capabilities.DocumentSymbolProvider.(protocol.Boolean)
	return p.capabilities.DocumentSymbolProvider != nil && (!isSwitch || bool(enabled))
}

func (p *serverProcess) findsSymbols() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	enabled, isSwitch := p.capabilities.WorkspaceSymbolProvider.(protocol.Boolean)
	return p.capabilities.WorkspaceSymbolProvider != nil && (!isSwitch || bool(enabled))
}

func compareLocations(left, right Location) int {
	return cmp.Or(
		strings.Compare(left.File, right.File),
		cmp.Compare(left.Line, right.Line),
		cmp.Compare(left.Column, right.Column),
	)
}
