package lsp

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.lsp.dev/protocol"
)

const (
	// DefaultImpactSymbols is how many affected symbols an analysis reports
	// unless told otherwise, and MaxImpactSymbols the most it accepts.
	DefaultImpactSymbols = 500
	MaxImpactSymbols     = 10_000

	// maxResolvedMentions bounds the text occurrences checked with the
	// server, which takes a request for each.
	maxResolvedMentions = 20_000
	// maxUnresolvedMentions bounds the occurrences reported for the targets
	// and for affected symbols together. An affected symbol can have a name
	// that is an ordinary word, such as run, so each gets only a few, and
	// cannot crowd out the rest.
	maxUnresolvedMentions = 1_000
	maxMentionsPerUser    = 10
	// maxPathsNamed bounds the files that one gap names.
	maxPathsNamed = 5
	// maxDispatchWords bounds the words asked about to find the method that
	// holds a use inside a type.
	maxDispatchWords = 256
)

// Impact is what a change to one symbol can reach.
type Impact struct {
	// Targets are the definitions the analysis started from.
	Targets []Symbol
	// Affected lists the code that uses a target, directly or through other
	// affected code, nearest first.
	Affected []AffectedSymbol
	// Mentions are occurrences of a target's or an affected symbol's name
	// that the server ties to no symbol: dynamic uses, configuration,
	// strings, and comments. Static analysis cannot follow them.
	Mentions []Mention
	// Gaps says what the analysis left out, and is empty when it finished.
	Gaps []string
	// Learned counts the files the server had not indexed until now.
	Learned int
}

// AffectedSymbol is one symbol a change can reach.
type AffectedSymbol struct {
	Symbol
	// Depth is 1 for a direct user of a target.
	Depth int
	// Via names the symbol through which the change arrives, and Site is
	// where this one uses it.
	Via  string
	Site Location
	// Text is the source line at Site.
	Text string
	// EntryPoint means nothing in the project uses it: here the change
	// leaves the code the server knows.
	EntryPoint bool
	// Test is judged from the path alone.
	Test bool
}

// Mention is an occurrence of Name that no symbol explains.
type Mention struct {
	Name string
	// Depth is that of the symbol with this name, and 0 for a target.
	Depth    int
	Location Location
	Text     string
}

// ImpactOptions bounds an analysis. DepthMax 0 follows users to the end.
type ImpactOptions struct {
	DepthMax   int
	SymbolsMax int
}

// codeIndex is what the analysis asks about the code. symbolIndex answers
// from a language server.
type codeIndex interface {
	definition(ctx context.Context, place Location) ([]span, error)
	implementation(ctx context.Context, place Location) ([]span, error)
	references(ctx context.Context, place Location) ([]span, error)
	fileSymbols(ctx context.Context, file string) ([]fileSymbol, error)
	line(ctx context.Context, place Location) (string, error)
	nameOf(ctx context.Context, symbol span) (string, error)
	wordsAt(ctx context.Context, place Location) ([]string, error)
	handles(file string) bool
	learn(ctx context.Context, files []string) (int, error)
	search(ctx context.Context, names []string) (mentionScan, error)
}

// Impact finds what a change to the symbol at a position can reach.
//
// It follows every use rather than only calls, since a function passed as a
// value or kept in a table is used all the same.
func (m *Manager) Impact(
	ctx context.Context, name, file string, line, column int, options ImpactOptions,
) (_ Impact, err error) {
	if options.DepthMax < 0 {
		return Impact{}, fmt.Errorf("depth must be at least 0, got %d", options.DepthMax)
	}
	if options.SymbolsMax < 1 || options.SymbolsMax > MaxImpactSymbols {
		return Impact{}, fmt.Errorf("max symbols must be between 1 and %d, got %d",
			MaxImpactSymbols, options.SymbolsMax)
	}
	started := time.Now()
	proc, path, err := m.prepare(ctx, name, file)
	defer func() {
		proc.endUse(path)
		proc.recordRequest(started, err)
	}()
	if err != nil {
		return Impact{}, err
	}
	if !proc.listsFileSymbols() {
		return Impact{}, refused(fmt.Errorf("language server %q does not list the symbols of "+
			"a file, which the analysis needs", name))
	}
	index, err := newSymbolIndex(proc)
	if err != nil {
		return Impact{}, err
	}
	place := Location{File: path, Line: line, Column: column}
	learned, err := index.learnMentions(ctx, place)
	if err != nil {
		return Impact{}, err
	}
	// The whole checkout is searched, not just the server's root, because a
	// name in a deployment file or another project uses the code too.
	directory := proc.root
	if proc.checkout != "" {
		directory = proc.checkout
	}
	files, err := projectTextFiles(ctx, directory)
	if err != nil {
		return Impact{}, err
	}
	impact, err := analyzeImpact(ctx, searchedIndex{index, directory, files}, place, options)
	if err != nil {
		return Impact{}, err
	}
	impact.Learned += learned
	for index := range impact.Affected {
		affected := &impact.Affected[index]
		// Relative, so that a checkout below a directory named test does not
		// make all of its code a test.
		if relative, err := filepath.Rel(directory, affected.Location.File); err == nil {
			affected.Test = isTestPath(relative)
		}
	}
	changed, err := index.changedSince(ctx)
	if err != nil {
		return Impact{}, err
	}
	if changed {
		impact.Gaps = append(impact.Gaps, "files changed while the analysis ran, so any part "+
			"of it can be wrong; run it again")
	}
	return impact, nil
}

// searchedIndex adds a text search over a fixed list of files.
type searchedIndex struct {
	*symbolIndex
	directory string
	files     []string
}

func (x searchedIndex) search(ctx context.Context, names []string) (mentionScan, error) {
	return findMentions(ctx, x.directory, x.files, names)
}

// impactNode is a symbol whose users are looked for. Its name is what a
// text search looks for, and place where the server is asked.
type impactNode struct {
	symbol Symbol
	name   string
	place  Location
	body   span
	// expands is false for code that nothing can use, such as a statement
	// at the top level of a file.
	expands bool
	// isDeclaration is set for a type and for a method of an interface. They
	// have no code that a call to something else could run.
	isDeclaration bool
	// isUnknown means the server failed to say what code this is, so that it
	// cannot be called an entry point.
	isUnknown bool
}

// mentionKey identifies a mention that no symbol explains. The name is part
// of it, because the start of a longer name can be a shorter one: round, and
// round-invoice.
type mentionKey struct {
	name  string
	place Location
}

type impactAnalysis struct {
	index    codeIndex
	options  ImpactOptions
	impact   Impact
	visited  map[Location]bool
	mentions map[mentionKey]bool
	// implementations caches what implements each declaration asked about.
	implementations map[Location][]span
	crowded         []string
	resolved        int
	stopped         bool
}

func analyzeImpact(
	ctx context.Context, index codeIndex, place Location, options ImpactOptions,
) (Impact, error) {
	analysis := &impactAnalysis{
		index: index, options: options,
		visited: make(map[Location]bool), mentions: make(map[mentionKey]bool),
		implementations: make(map[Location][]span),
	}
	level, err := analysis.targets(ctx, place)
	if err != nil {
		return Impact{}, err
	}
	// Bounded: every level holds symbols not seen before, and stopped is
	// set once SymbolsMax of them were.
	for depth := 1; len(level) > 0 && !analysis.stopped; depth++ {
		if options.DepthMax > 0 && depth > options.DepthMax {
			analysis.gap("stopped at depth %d, with %d symbols whose users were not "+
				"looked for; raise the depth to follow them", options.DepthMax, len(level))
			break
		}
		level, err = analysis.expand(ctx, level, depth)
		if err != nil {
			return Impact{}, err
		}
	}
	analysis.sortMentions()
	if len(analysis.crowded) > 0 {
		analysis.gap("only the first %d unresolved mentions are listed for each of these "+
			"names, which occur often: %s", maxMentionsPerUser,
			strings.Join(analysis.crowded, ", "))
	}
	return analysis.impact, nil
}

func (a *impactAnalysis) gap(format string, arguments ...any) {
	text := fmt.Sprintf(format, arguments...)
	if !slices.Contains(a.impact.Gaps, text) {
		a.impact.Gaps = append(a.impact.Gaps, text)
	}
}

// targets finds the definitions of the symbol at place. A symbol the server
// cannot define may itself be the definition.
func (a *impactAnalysis) targets(ctx context.Context, place Location) ([]impactNode, error) {
	definitions, err := a.index.definition(ctx, place)
	if err != nil {
		return nil, err
	}
	if len(definitions) == 0 {
		words, err := a.index.wordsAt(ctx, place)
		if err != nil {
			return nil, err
		}
		if len(words) == 0 {
			return nil, refused(fmt.Errorf(
				"no symbol at %s:%d:%d", place.File, place.Line, place.Column))
		}
		definitions = []span{{
			Location: place, endLine: place.Line, endColumn: place.Column + 1,
		}}
	}
	var nodes []impactNode
	for _, definition := range definitions {
		node, err := a.definedAt(ctx, definition)
		if err != nil {
			return nil, err
		}
		if a.visited[node.place] {
			continue
		}
		a.visited[node.place] = true
		a.impact.Targets = append(a.impact.Targets, node.symbol)
		nodes = append(nodes, node)
	}
	return nodes, nil
}

// definedAt describes the symbol whose definition the server gave. A file
// outside the project may have no symbols to describe it by.
func (a *impactAnalysis) definedAt(ctx context.Context, definition span) (impactNode, error) {
	symbols, err := a.index.fileSymbols(ctx, definition.File)
	if err != nil && ctx.Err() != nil {
		return impactNode{}, err
	}
	for _, symbol := range symbols {
		if symbol.name.contains(definition.Location) || definition.contains(symbol.name.Location) {
			return a.nodeFor(ctx, symbols, symbol)
		}
	}
	name, err := a.index.nameOf(ctx, definition)
	if err != nil {
		return impactNode{}, err
	}
	if name == "" {
		words, err := a.index.wordsAt(ctx, definition.Location)
		if err != nil {
			return impactNode{}, err
		}
		if len(words) > 0 {
			name = words[len(words)-1]
		}
	}
	return impactNode{
		symbol: Symbol{Name: name, Kind: symbolKindName(0), Location: definition.Location},
		name:   name, place: definition.Location, body: definition, expands: true,
	}, nil
}

// nodeFor describes symbol, one of the symbols of a file.
func (a *impactAnalysis) nodeFor(
	ctx context.Context, symbols []fileSymbol, symbol fileSymbol,
) (impactNode, error) {
	name, err := a.index.nameOf(ctx, symbol.name)
	if err != nil {
		return impactNode{}, err
	}
	return impactNode{
		symbol: Symbol{
			Name: symbol.label, Kind: symbolKindName(symbol.kind), Detail: symbol.detail,
			Location: symbol.name.Location,
		},
		name: name, place: symbol.name.Location, body: symbol.body, expands: true,
		isDeclaration: isType(symbol.kind) ||
			slices.ContainsFunc(symbols, func(outer fileSymbol) bool {
				return outer.kind == protocol.SymbolKindInterface &&
					outer.body.contains(symbol.name.Location)
			}),
	}, nil
}

// expand finds the users of one level's symbols, and returns those not seen
// before.
func (a *impactAnalysis) expand(
	ctx context.Context, level []impactNode, depth int,
) ([]impactNode, error) {
	scan, err := a.searchLevel(ctx, level)
	if err != nil {
		return nil, err
	}
	var next []impactNode
	for _, node := range level {
		if !node.expands {
			continue
		}
		uses, known, err := a.uses(ctx, node, scan, depth-1)
		if err != nil {
			return nil, err
		}
		users, used, err := a.users(ctx, node, uses, depth)
		if err != nil {
			return nil, err
		}
		if !used && known && depth > 1 {
			a.markEntryPoint(node.place)
		}
		next = append(next, users...)
		if a.stopped {
			break
		}
	}
	return next, nil
}

// searchLevel searches the text for the names of one level in one pass, and
// makes the server index the files that hold them.
func (a *impactAnalysis) searchLevel(
	ctx context.Context, level []impactNode,
) (mentionScan, error) {
	var names []string
	for _, node := range level {
		if node.expands && node.name != "" {
			names = append(names, node.name)
		} else if node.expands {
			a.gap("the text was not searched for %s, which has no searchable name",
				node.symbol.Name)
		}
	}
	slices.Sort(names)
	scan, err := a.index.search(ctx, slices.Compact(names))
	if err != nil {
		return mentionScan{}, err
	}
	for _, name := range scan.truncated {
		a.gap("%q occurs more than %d times in the text; the rest were not checked",
			name, maxMentionsPerName)
	}
	if len(scan.unread) > 0 {
		a.gap("%d files could not be searched: %s", len(scan.unread),
			strings.Join(scan.unread[:min(len(scan.unread), maxPathsNamed)], ", "))
	}
	learned, err := a.index.learn(ctx, scan.files)
	if err != nil {
		return mentionScan{}, err
	}
	a.impact.Learned += learned
	return scan, nil
}

// uses lists where node is used: the server's references, and any mention
// in the text that the server, asked about it alone, ties to node. known is
// false when the server failed to list the references, so that finding no use
// does not mean there is none.
func (a *impactAnalysis) uses(
	ctx context.Context, node impactNode, scan mentionScan, depth int,
) (uses []span, known bool, err error) {
	known = true
	uses, err = a.index.references(ctx, node.place)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, err
		}
		known = false
		a.gap("the server failed to list the uses of %s: %s", node.symbol.Name, err)
	}
	if depth == 0 {
		// What implements a target has to change with it.
		uses = append(uses, a.implementers(ctx, node.place, node.symbol.Name, false)...)
	}
	mentioned, err := a.mentionedUses(ctx, node, scan, uses, depth)
	if err != nil {
		return nil, false, err
	}
	uses = append(uses, mentioned...)
	slices.SortFunc(uses, func(left, right span) int {
		return compareLocations(left.Location, right.Location)
	})
	return uses, known, nil
}

// mentionedUses lists the mentions of node that found lacks. What the server
// ties to nothing is recorded as a mention.
func (a *impactAnalysis) mentionedUses(
	ctx context.Context, node impactNode, scan mentionScan, found []span, depth int,
) ([]span, error) {
	var uses []span
	unresolved := 0
	for _, one := range scan.byName[node.name] {
		key := mentionKey{name: one.name, place: one.place}
		if a.mentions[key] || node.nameContains(one.place) ||
			slices.ContainsFunc(found, func(use span) bool { return use.contains(one.place) }) {
			continue
		}
		definitions, answered, err := a.resolve(ctx, one)
		if err != nil {
			return nil, err
		}
		if len(definitions) > 0 {
			if a.reaches(ctx, one.place, definitions, node) {
				uses = append(uses, span{
					Location: one.place, endLine: one.place.Line, endColumn: one.place.Column + 1,
				})
			}
			continue
		}
		a.mentions[key] = true
		// Joined by a hyphen and unknown to the server, it is part of a
		// longer name rather than a use of this one.
		if one.hyphenated && answered {
			continue
		}
		unresolved++
		if depth == 0 || unresolved <= maxMentionsPerUser {
			a.recordMention(one, depth)
		}
	}
	if depth > 0 && unresolved > maxMentionsPerUser && !slices.Contains(a.crowded, node.name) {
		a.crowded = append(a.crowded, node.name)
	}
	return uses, nil
}

// reaches tells whether place, which refers to definitions, can run node:
// because it is node, or because it is a method of an interface that node
// implements. A server lists the callers of such an interface only under the
// interface, so they would be lost when asking about node alone.
func (a *impactAnalysis) reaches(
	ctx context.Context, place Location, definitions []span, node impactNode,
) bool {
	isNode := func(one span) bool {
		return one.contains(node.place) || one.Location == node.place
	}
	if slices.ContainsFunc(definitions, isNode) {
		return true
	}
	// A declaration of the same name elsewhere is not a use.
	if node.isDeclaration || slices.ContainsFunc(definitions, func(definition span) bool {
		return definition.contains(place)
	}) {
		return false
	}
	for _, definition := range definitions {
		if a.isMethod(ctx, definition) && slices.ContainsFunc(
			a.implementers(ctx, definition.Location, node.symbol.Name, true), isNode) {
			return true
		}
	}
	return false
}

// isMethod tells whether definition may be a method. A server can fail when
// asked what implements anything else.
func (a *impactAnalysis) isMethod(ctx context.Context, definition span) bool {
	symbols, err := a.index.fileSymbols(ctx, definition.File)
	if err != nil {
		return true
	}
	for _, symbol := range symbols {
		if symbol.name.contains(definition.Location) {
			return symbol.kind == protocol.SymbolKindMethod
		}
	}
	return false
}

func (a *impactAnalysis) isTypeAt(ctx context.Context, definition span) bool {
	symbols, err := a.index.fileSymbols(ctx, definition.File)
	return err == nil && slices.ContainsFunc(symbols, func(symbol fileSymbol) bool {
		return isType(symbol.kind) && symbol.name.contains(definition.Location)
	})
}

// implementers lists what implements the declaration at place. needed says
// that without an answer uses of name could be missing.
func (a *impactAnalysis) implementers(
	ctx context.Context, place Location, name string, needed bool,
) []span {
	if known, cached := a.implementations[place]; cached {
		return known
	}
	implementations, err := a.index.implementation(ctx, place)
	if err != nil && needed {
		a.gap("the server failed to say what implements %s, so uses through an interface "+
			"may be missing: %s", name, err)
	}
	a.implementations[place] = implementations
	return implementations
}

// nameContains tells whether place is the node's own name.
func (n impactNode) nameContains(place Location) bool {
	return place.File == n.place.File && place.Line == n.place.Line &&
		place.Column >= n.place.Column && place.Column <= n.place.Column+len(n.name)
}

// resolve asks what a mention refers to. answered is false when the server
// failed or was not asked, so that no definition does not mean there is none.
// A file no server reads has no definitions, and that is an answer.
func (a *impactAnalysis) resolve(
	ctx context.Context, one mention,
) (definitions []span, answered bool, err error) {
	if !a.index.handles(one.place.File) {
		return nil, true, nil
	}
	if a.resolved >= maxResolvedMentions {
		a.gap("stopped checking occurrences in the text after %d; the rest are "+
			"listed as mentions", maxResolvedMentions)
		return nil, false, nil
	}
	a.resolved++
	definitions, err = a.index.definition(ctx, one.place)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, err
		}
		a.gap("the server failed to say what some occurrences of %s mean; they are "+
			"listed as mentions: %s", one.name, err)
		return nil, false, nil
	}
	return definitions, true, nil
}

func (a *impactAnalysis) recordMention(one mention, depth int) {
	if len(a.impact.Mentions) >= maxUnresolvedMentions {
		a.gap("more than %d mentions in the text; the rest are not listed",
			maxUnresolvedMentions)
		return
	}
	a.impact.Mentions = append(a.impact.Mentions,
		Mention{Name: one.name, Depth: depth, Location: one.place, Text: one.text})
}

// users finds the symbol that holds each use of node, and records those not
// seen before. used says whether anything but node itself uses it.
func (a *impactAnalysis) users(
	ctx context.Context, node impactNode, uses []span, depth int,
) (users []impactNode, used bool, err error) {
	for _, use := range uses {
		user, found, err := a.holder(ctx, use)
		if err != nil {
			return nil, false, err
		}
		if !found || user.place == node.place {
			continue
		}
		used = true
		if a.visited[user.place] {
			continue
		}
		if len(a.impact.Affected) >= a.options.SymbolsMax {
			a.stopped = true
			a.gap("stopped at %d affected symbols; there are more", a.options.SymbolsMax)
			return users, true, nil
		}
		a.visited[user.place] = true
		text, err := a.index.line(ctx, use.Location)
		if err != nil && ctx.Err() != nil {
			return nil, false, err
		}
		a.impact.Affected = append(a.impact.Affected, AffectedSymbol{
			Symbol: user.symbol, Depth: depth, Via: node.symbol.Name, Site: use.Location,
			Text: mentionText(text, 0), EntryPoint: !user.expands && !user.isUnknown,
		})
		users = append(users, user)
	}
	return users, used, nil
}

func (a *impactAnalysis) markEntryPoint(place Location) {
	for index := range a.impact.Affected {
		if a.impact.Affected[index].Location == place {
			a.impact.Affected[index].EntryPoint = true
			return
		}
	}
}

// holder finds the symbol whose code holds use. found is false for a use
// that only names the symbol for later ones, such as an import inside a
// namespace form.
func (a *impactAnalysis) holder(
	ctx context.Context, use span,
) (_ impactNode, found bool, err error) {
	symbols, err := a.index.fileSymbols(ctx, use.File)
	if err != nil {
		if ctx.Err() != nil {
			return impactNode{}, false, err
		}
		a.gap("the server failed to list the symbols of %s: %s", use.File, err)
	}
	isUnknown := err != nil
	holder := holdingSymbol(symbols, use.Location)
	if holder == nil {
		holder, err = a.namedAbove(ctx, symbols, use.Location)
		if err != nil {
			return impactNode{}, false, err
		}
	}
	if holder != nil && isContainer(holder.kind) {
		if !holdsSymbols(symbols, holder) {
			return impactNode{}, false, nil
		}
		holder = nil
	}
	if holder == nil {
		// Code at the top level runs when its file loads. Each use stands
		// for itself.
		return impactNode{
			symbol: Symbol{Name: "(top level)", Kind: "file", Location: use.Location},
			place:  use.Location, body: use, isUnknown: isUnknown,
		}, true, nil
	}
	if isType(holder.kind) {
		method, found, err := a.dispatchedMethod(ctx, *holder, use)
		if err != nil {
			return impactNode{}, false, err
		}
		if found {
			return method, true, nil
		}
	}
	node, err := a.nodeFor(ctx, symbols, *holder)
	return node, true, err
}

// holdsSymbols tells a namespace that is a block of code from one that is
// only a declaration, such as Clojure's ns form, where a use is an import.
func holdsSymbols(symbols []fileSymbol, container *fileSymbol) bool {
	return slices.ContainsFunc(symbols, func(symbol fileSymbol) bool {
		return !isContainer(symbol.kind) && container.body.contains(symbol.body.Location)
	})
}

// holdingSymbol picks the outermost function around place, since a change
// inside a nested function changes the outer one, and else the innermost
// symbol of any kind.
func holdingSymbol(symbols []fileSymbol, place Location) *fileSymbol {
	var innermost *fileSymbol
	for index := range symbols {
		symbol := &symbols[index]
		if !symbol.body.contains(place) {
			continue
		}
		switch symbol.kind {
		case protocol.SymbolKindFunction, protocol.SymbolKindMethod,
			protocol.SymbolKindConstructor:
			return symbol
		}
		innermost = symbol
	}
	return innermost
}

// namedAbove finds the symbol above place when the server gave only the
// name of it, not its body, as clojure-lsp does for a defmethod. A form that
// opens at the first column in between belongs to something else. Other text
// there, such as a comment or a line of a long string, does not end the body.
func (a *impactAnalysis) namedAbove(
	ctx context.Context, symbols []fileSymbol, place Location,
) (*fileSymbol, error) {
	var above *fileSymbol
	for index := range symbols {
		if compareLocations(symbols[index].body.Location, place) < 0 {
			above = &symbols[index]
		}
	}
	if above == nil || above.body != above.name {
		return nil, nil //nolint:nilnil // Nothing above is an answer.
	}
	for number := above.name.Line + 1; number <= place.Line; number++ {
		line, err := a.index.line(ctx, Location{File: place.File, Line: number})
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(line, "(") || strings.HasPrefix(line, "#") {
			return nil, nil //nolint:nilnil // Nothing above is an answer.
		}
	}
	return above, nil
}

func isContainer(kind protocol.SymbolKind) bool {
	switch kind {
	case protocol.SymbolKindFile, protocol.SymbolKindModule,
		protocol.SymbolKindNamespace, protocol.SymbolKindPackage:
		return true
	default:
		return false
	}
}

func isType(kind protocol.SymbolKind) bool {
	switch kind {
	case protocol.SymbolKindClass, protocol.SymbolKindStruct,
		protocol.SymbolKindInterface, protocol.SymbolKindObject:
		return true
	default:
		return false
	}
}

// dispatchedMethod finds the method that holds place inside a type whose
// methods the server does not list, as with a Clojure record. Callers reach
// such a method through the interface it implements, so stopping at the
// type would lose them.
//
// Each word before place that is defined outside the type may be a method
// the type implements. The method that holds place is the last of those
// implementations that starts before it.
func (a *impactAnalysis) dispatchedMethod(
	ctx context.Context, holder fileSymbol, use span,
) (_ impactNode, found bool, err error) {
	place := use.Location
	// The use can be the method's own name, so its word counts too.
	end := place
	if use.endLine == use.Line {
		end.Column = use.endColumn
	}
	words, err := a.wordsBefore(ctx, holder.body.Location, end)
	if err != nil {
		return impactNode{}, false, err
	}
	var method span
	asked := 0
	seen := make(map[string]bool)
	for _, word := range words {
		// The words go backwards, so no later one can name a nearer method.
		if found && compareLocations(word.Location, method.Location) <= 0 {
			break
		}
		if seen[word.text] {
			continue
		}
		if asked >= maxDispatchWords {
			a.gap("could not tell which method of %s holds %s:%d, so its callers may be "+
				"missing", holder.label, place.File, place.Line)
			break
		}
		asked++
		methods, isLocal, err := a.methodsNamed(ctx, holder, word)
		if err != nil {
			return impactNode{}, false, err
		}
		// A local name says nothing about the same word elsewhere, where it
		// can be the method.
		seen[word.text] = !isLocal
		for _, one := range methods {
			if compareLocations(one.Location, place) <= 0 &&
				(!found || compareLocations(one.Location, method.Location) > 0) {
				method, found = one, true
			}
		}
	}
	if !found {
		return impactNode{}, false, nil
	}
	name, err := a.index.nameOf(ctx, method)
	if err != nil {
		return impactNode{}, false, err
	}
	return impactNode{
		symbol: Symbol{
			Name: name, Kind: symbolKindName(protocol.SymbolKindMethod),
			Detail: holder.label, Location: method.Location,
		},
		name: name, place: method.Location, body: method, expands: true,
	}, true, nil
}

// methodsNamed lists the methods inside holder that implement what word
// refers to. isLocal means that word is defined inside holder itself.
func (a *impactAnalysis) methodsNamed(
	ctx context.Context, holder fileSymbol, word placedWord,
) (methods []span, isLocal bool, err error) {
	declarations, err := a.index.definition(ctx, word.Location)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, err
		}
		a.gap("the server failed to define %s in %s, whose callers may be missing: %s",
			word.text, holder.label, err)
		return nil, false, nil
	}
	if len(declarations) == 0 {
		return nil, false, nil
	}
	if holder.body.contains(declarations[0].Location) {
		return nil, true, nil
	}
	// The name of the interface itself, in the list of those implemented.
	if a.isTypeAt(ctx, declarations[0]) {
		return nil, false, nil
	}
	for _, one := range a.implementers(ctx, declarations[0].Location, word.text, false) {
		if holder.body.contains(one.Location) {
			methods = append(methods, one)
		}
	}
	return methods, false, nil
}

// placedWord is a word of the source and where it starts.
type placedWord struct {
	Location
	text string
}

// wordsBefore lists the words between start and end, last first.
func (a *impactAnalysis) wordsBefore(
	ctx context.Context, start, end Location,
) ([]placedWord, error) {
	separates := func(character rune) bool {
		return !isNameRune(character) && !strings.ContainsRune("-?!*+<>='", character)
	}
	joins := func(character rune) bool { return !separates(character) }
	var words []placedWord
	for number := end.Line; number >= start.Line; number-- {
		line, err := a.index.line(ctx, Location{File: end.File, Line: number})
		if err != nil {
			return nil, err
		}
		if number == end.Line {
			line = line[:byteOffset(line, end.Column)]
		}
		// Bounded: every pass shortens the line.
		for line = strings.TrimRightFunc(line, separates); line != ""; {
			head := strings.TrimRightFunc(line, joins)
			words = append(words, placedWord{
				Location: Location{
					File: end.File, Line: number, Column: utf16Column(line, len(head)),
				},
				text: line[len(head):],
			})
			line = strings.TrimRightFunc(head, separates)
		}
	}
	return words, nil
}

// sortMentions puts the names closest to the change first.
func (a *impactAnalysis) sortMentions() {
	slices.SortStableFunc(a.impact.Mentions, func(left, right Mention) int {
		return cmp.Or(cmp.Compare(left.Depth, right.Depth),
			compareLocations(left.Location, right.Location))
	})
}

// isTestPath goes by the conventions most languages share, because no
// server says which code is a test.
func isTestPath(file string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(file)), "/") {
		switch strings.ToLower(part) {
		case "test", "tests", "__tests__", "spec", "specs":
			return true
		}
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)))
	for _, suffix := range []string{"_test", ".test", "-test", "_spec", ".spec"} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return strings.HasPrefix(base, "test_")
}
