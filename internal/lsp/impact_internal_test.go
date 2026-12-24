package lsp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// scriptedIndex answers from tables, for shapes of code that only some
// servers report. Every place is in one file.
type scriptedIndex struct {
	*symbolIndex
	definitions     map[Location]span
	implementations map[Location][]span
	uses            map[Location][]span
	symbols         []fileSymbol
	mentions        map[string][]mention
	failsUses       map[Location]bool
	failsSymbols    bool
}

func (x scriptedIndex) isDeclared(place Location) (span, bool) {
	for _, symbol := range x.symbols {
		if symbol.name.Location == place {
			return symbol.name, true
		}
	}
	return span{}, false
}

func (x scriptedIndex) definition(_ context.Context, place Location) ([]span, error) {
	if definition, found := x.definitions[place]; found {
		return []span{definition}, nil
	}
	if declared, found := x.isDeclared(place); found {
		return []span{declared}, nil
	}
	return nil, nil
}

func (x scriptedIndex) implementation(_ context.Context, place Location) ([]span, error) {
	return x.implementations[place], nil
}

func (x scriptedIndex) references(_ context.Context, place Location) ([]span, error) {
	if x.failsUses[place] {
		return nil, errors.New("no references today")
	}
	return x.uses[place], nil
}

func (x scriptedIndex) fileSymbols(context.Context, string) ([]fileSymbol, error) {
	if x.failsSymbols {
		return nil, errors.New("no symbols today")
	}
	return x.symbols, nil
}

func (x scriptedIndex) handles(string) bool                          { return true }
func (x scriptedIndex) learn(context.Context, []string) (int, error) { return 0, nil }
func (x scriptedIndex) search(context.Context, []string) (mentionScan, error) {
	return mentionScan{byName: x.mentions}, nil
}

func wordSpan(line, column, length int) span {
	return span{
		Location: Location{File: "a.clj", Line: line, Column: column},
		endLine:  line, endColumn: column + length,
	}
}

// scripted builds an index over lines, in which each symbol is a line that
// holds its name.
func scripted(lines []string, symbols ...fileSymbol) scriptedIndex {
	return scriptedIndex{
		symbolIndex: &symbolIndex{lines: map[string][]string{"a.clj": lines}},
		symbols:     symbols, definitions: map[Location]span{},
		implementations: map[Location][]span{}, uses: map[Location][]span{},
		mentions: map[string][]mention{}, failsUses: map[Location]bool{},
	}
}

func lineSymbol(lines []string, line int, name string, kind protocol.SymbolKind) fileSymbol {
	return fileSymbol{
		label: name, kind: kind, body: wordSpan(line, 1, len(lines[line-1])),
		name: wordSpan(line, strings.Index(lines[line-1], name)+1, len(name)),
	}
}

func affectedNames(t *testing.T, index codeIndex, target Location) (Impact, []string) {
	t.Helper()
	impact, err := analyzeImpact(context.Background(), index, target,
		ImpactOptions{SymbolsMax: 100})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, one := range impact.Affected {
		name := one.Name
		if one.EntryPoint {
			name += " entry"
		}
		names = append(names, name)
	}
	return impact, names
}

// A configuration that names an affected function must be listed even when
// that name starts with the target's.
func TestImpactKeepsMentionOfLongerName(t *testing.T) {
	lines := []string{"(defn round [x])", "(defn round-invoice [i] (round i))"}
	target := lineSymbol(lines, 1, "round", protocol.SymbolKindFunction)
	user := lineSymbol(lines, 2, "round-invoice", protocol.SymbolKindFunction)
	index := scripted(lines, target, user)
	index.uses[target.name.Location] = []span{wordSpan(2, 26, 5)}
	job := Location{File: "jobs.yaml", Line: 1, Column: 6}
	index.mentions["round"] = []mention{{name: "round", place: job, hyphenated: true}}
	index.mentions["round-invoice"] = []mention{{name: "round-invoice", place: job}}

	impact, _ := affectedNames(t, index, target.name.Location)
	if len(impact.Mentions) != 1 || impact.Mentions[0].Name != "round-invoice" {
		t.Fatalf("mentions = %+v, want the one of round-invoice", impact.Mentions)
	}
}

// A record that wraps another calls the method it implements, so the nearest
// use of that name is the call and not the method.
func TestImpactFindsMethodThatDelegatesToItself(t *testing.T) {
	lines := []string{
		"(defn total [e])", "(defprotocol Ledger (post [l e]))",
		"(defrecord Audited [inner] Ledger (post [_ e] (post inner e) (total e)))",
		"(defn close [l] (post l 1))",
	}
	target := lineSymbol(lines, 1, "total", protocol.SymbolKindFunction)
	index := scripted(lines, target, lineSymbol(lines, 3, "Audited", protocol.SymbolKindClass),
		lineSymbol(lines, 4, "close", protocol.SymbolKindFunction))
	declared, method, call := wordSpan(2, 22, 4), wordSpan(3, 36, 4), wordSpan(3, 48, 4)
	index.definitions[method.Location], index.definitions[call.Location] = declared, declared
	index.implementations[declared.Location] = []span{method}
	index.uses[target.name.Location] = []span{wordSpan(3, 63, 5)}
	index.uses[method.Location] = []span{wordSpan(4, 18, 4)}

	_, names := affectedNames(t, index, target.name.Location)
	if want := []string{"post", "close entry"}; !slices.Equal(names, want) {
		t.Fatalf("affected %q, want %q", names, want)
	}
}

// gopls lists a call through an interface only under the interface. The call
// is found in the text, and belongs to what implements the interface.
func TestImpactFollowsCallsThroughAnInterface(t *testing.T) {
	lines := []string{
		"func (d DB) Post(e Entry)", "	Post(e Entry)", "func Close(l Ledger) { l.Post(e) }",
		"func (o Other) Post(e Entry)", "func Elsewhere(o Other) { o.Post(e) }",
	}
	method := protocol.SymbolKindMethod
	target, declared := lineSymbol(lines, 1, "Post", method), lineSymbol(lines, 2, "Post", method)
	other := lineSymbol(lines, 4, "Post", method)
	index := scripted(lines, target, declared, other,
		lineSymbol(lines, 3, "Close", protocol.SymbolKindFunction),
		lineSymbol(lines, 5, "Elsewhere", protocol.SymbolKindFunction))
	through, direct := wordSpan(3, 26, 4), wordSpan(5, 29, 4)
	index.definitions[through.Location] = declared.name
	index.definitions[direct.Location] = other.name
	index.implementations[declared.name.Location] = []span{target.name, other.name}
	index.mentions["Post"] = []mention{
		{name: "Post", place: through.Location}, {name: "Post", place: direct.Location},
		{name: "Post", place: declared.name.Location}, {name: "Post", place: other.name.Location},
	}

	_, names := affectedNames(t, index, target.name.Location)
	if want := []string{"Close entry"}; !slices.Equal(names, want) {
		t.Fatalf("affected %q, want %q", names, want)
	}
}

// Without the server's answer nothing may be called an entry point, and the
// gap has to say so.
func TestImpactReportsServerFailures(t *testing.T) {
	lines := []string{"(defn total [e])", "(defn pay [o] (total o))"}
	target := lineSymbol(lines, 1, "total", protocol.SymbolKindFunction)
	user := lineSymbol(lines, 2, "pay", protocol.SymbolKindFunction)
	index := scripted(lines, target, user)
	index.uses[target.name.Location] = []span{wordSpan(2, 16, 5)}

	index.failsUses[user.name.Location] = true
	impact, names := affectedNames(t, index, target.name.Location)
	if !slices.Equal(names, []string{"pay"}) || len(impact.Gaps) != 1 {
		t.Fatalf("affected %q, gaps %q", names, impact.Gaps)
	}

	index.failsSymbols = true
	impact, names = affectedNames(t, index, target.name.Location)
	if !slices.Equal(names, []string{"(top level)"}) || len(impact.Gaps) == 0 {
		t.Fatalf("affected %q, gaps %q", names, impact.Gaps)
	}
}

func TestTruncatedNameStillFindsItsFiles(t *testing.T) {
	scan := mentionScan{byName: map[string][]mention{}}
	content := []byte(strings.Repeat("round\n", maxMentionsPerName+10))
	scan.add("a", fileMentions{mentions: mentionsInFile("a", content, []string{"round"}, nil)})
	scan.add("b", fileMentions{
		mentions: mentionsInFile("b", content, []string{"round"}, scan.truncated),
	})
	if len(scan.byName["round"]) != maxMentionsPerName ||
		!slices.Equal(scan.truncated, []string{"round"}) ||
		!slices.Equal(scan.files, []string{"a", "b"}) {
		t.Fatalf("kept %d, truncated %q, files %q",
			len(scan.byName["round"]), scan.truncated, scan.files)
	}
}

// clojure-lsp gives a record without its methods, and a defmethod without
// its body. Stopping at either would lose every caller behind it.
func TestImpactFollowsDispatch(t *testing.T) {
	lines := []string{
		"(defn total [xs])",
		"(defprotocol Ledger (post [this e]))",
		"(defrecord Db [] Ledger (post [_ e] (total e)))",
		"(defn close [l] (post l 1))",
		"(defmulti settle :kind)",
		"(defmethod settle :card [x]",
		"  (total x))",
		"(defn pay [o] (settle o))",
		"(total 1)",
	}
	symbol := func(name string, kind protocol.SymbolKind, line int, onlyName bool) fileSymbol {
		at := wordSpan(line, strings.Index(lines[line-1], name)+1, len(name))
		body := wordSpan(line, 1, len(lines[line-1]))
		if onlyName {
			body = at
		}
		return fileSymbol{label: name, kind: kind, name: at, body: body}
	}
	function := protocol.SymbolKindFunction
	total, post := symbol("total", function, 1, false), wordSpan(2, 22, 4)
	implementation, method := wordSpan(3, 26, 4), wordSpan(6, 12, 6)
	index := scriptedIndex{
		symbolIndex: &symbolIndex{lines: map[string][]string{"a.clj": lines}},
		definitions: map[Location]span{
			total.name.Location: total.name, implementation.Location: post,
		},
		implementations: map[Location][]span{post.Location: {implementation}},
		uses: map[Location][]span{
			total.name.Location:     {wordSpan(3, 38, 5), wordSpan(7, 4, 5), wordSpan(9, 2, 5)},
			implementation.Location: {wordSpan(4, 18, 4)},
			method.Location:         {wordSpan(8, 16, 6)},
		},
		symbols: []fileSymbol{
			total, symbol("Db", protocol.SymbolKindClass, 3, false),
			symbol("close", function, 4, false), symbol("settle", function, 5, false),
			symbol("settle", function, 6, true), symbol("pay", function, 8, false),
		},
	}

	impact, err := analyzeImpact(context.Background(), index, total.name.Location,
		ImpactOptions{SymbolsMax: 100})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, one := range impact.Affected {
		names = append(names, one.Name)
	}
	// The use on line 9 starts a line, so it is not part of the defmethod.
	want := []string{"post", "settle", "(top level)", "close", "pay"}
	if !slices.Equal(names, want) {
		t.Fatalf("affected %q, want %q", names, want)
	}
}

func TestWholeWordsAndColumns(t *testing.T) {
	content := []byte("é round rounded round-trip\nround")
	mentions := mentionsInFile("a", content, []string{"round"}, nil)
	var columns []int
	for _, one := range mentions {
		columns = append(columns, one.place.Column)
	}
	if !slices.Equal(columns, []int{3, 17, 1}) ||
		mentions[0].hyphenated || !mentions[1].hyphenated {
		t.Fatalf("mentions = %+v", mentions)
	}
	if got := byteOffset("é round", 3); got != 3 {
		t.Fatalf("byteOffset = %d, want 3", got)
	}
}

func TestIncomingCallReadsMisplacedRanges(t *testing.T) {
	at := func(line uint32) protocol.Range {
		return protocol.Range{
			Start: protocol.Position{Line: line}, End: protocol.Position{Line: line, Character: 4},
		}
	}
	call := incomingCall(protocol.CallHierarchyIncomingCall{From: protocol.CallHierarchyItem{
		URI: "file:///a.clj", Range: at(3), SelectionRange: at(7),
	}})
	if call.Symbol.Location.Line != 4 || len(call.CallSites) != 1 || call.CallSites[0].Line != 8 {
		t.Fatalf("call = %+v, want the caller on line 4 and the call on line 8", call)
	}
}
