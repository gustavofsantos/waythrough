package lsp

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.lsp.dev/protocol"

	"github.com/gustavofsantos/waythrough/internal/config"
)

const (
	// maxHintFunctions bounds the functions without a visible use that one
	// request checks, each of which takes several questions to the server.
	maxHintFunctions = 500
	// maxHints bounds the hints one request returns.
	maxHints = 500
	// hintAllowMark on a line says that the author means what a hint would
	// report there.
	hintAllowMark = "waythrough:allow"
)

// The kinds of Hint.
const (
	HintHiddenUse = "hidden_use"
	HintPattern   = "pattern"
)

// Hint points at code that a language server cannot follow, and that a
// reader of the code, person or model, cannot find by asking one.
type Hint struct {
	Kind     string
	Location Location
	// Name is the function that a hidden use reaches.
	Name    string
	Message string
	// Text is the source line at Location.
	Text string
	// NamedAt is where a hidden use holds the name, and NamedText its line.
	NamedAt   Location
	NamedText string
}

// Hints is an answer about some files. Gaps says what was not checked.
type Hints struct {
	Hints []Hint
	Gaps  []string
	// Files counts the files that were checked.
	Files int
}

// HintOptions chooses the code to check. With Since, only lines changed
// since that git revision count; Files then narrows them. Without it, Files
// are checked whole.
type HintOptions struct {
	Files []string
	Since string
}

// Hints looks for links between parts of the code that exist only when it
// runs. There are two signs of one. A function that nothing uses, while a
// string or a data file holds its name, is reached by that name. And a line
// can match a pattern that the configuration gives for its language.
func (m *Manager) Hints(ctx context.Context, options HintOptions) (Hints, error) {
	lines, err := m.linesToCheck(ctx, options)
	if err != nil {
		return Hints{}, err
	}
	byServer := make(map[*serverProcess][]string)
	var order []*serverProcess
	for _, file := range slices.Sorted(maps.Keys(lines)) {
		name, handled := m.serverHandling(file)
		if !handled {
			continue
		}
		proc, err := m.ensureSupervisor(ctx, name, filepath.Dir(file))
		if err != nil {
			return Hints{}, err
		}
		if _, known := byServer[proc]; !known {
			order = append(order, proc)
		}
		byServer[proc] = append(byServer[proc], file)
	}

	var found Hints
	for _, proc := range order {
		if err := m.hintsFrom(ctx, proc, byServer[proc], lines, &found); err != nil {
			return Hints{}, err
		}
	}
	slices.SortStableFunc(found.Hints, func(left, right Hint) int {
		return compareLocations(left.Location, right.Location)
	})
	if len(found.Hints) > maxHints {
		found.Gaps = append(found.Gaps, fmt.Sprintf(
			"only the first %d of %d hints are listed", maxHints, len(found.Hints)))
		found.Hints = found.Hints[:maxHints]
	}
	return found, nil
}

func (m *Manager) serverHandling(file string) (string, bool) {
	for name, server := range m.servers {
		if _, handled := server.entry.Filetypes[filepath.Ext(file)]; handled {
			return name, true
		}
	}
	return "", false
}

func (m *Manager) linesToCheck(
	ctx context.Context, options HintOptions,
) (map[string]lineSet, error) {
	if len(options.Files) == 0 && options.Since == "" {
		return nil, refused(fmt.Errorf("name files, a git revision, or both"))
	}
	wanted := make(map[string]lineSet)
	for _, file := range options.Files {
		path, err := m.resolvePath(ctx, file)
		if err != nil {
			return nil, err
		}
		if _, handled := m.serverHandling(path); !handled {
			return nil, refused(fmt.Errorf(
				"no configured language server for file extension %q", filepath.Ext(path)))
		}
		wanted[path] = nil
	}
	if options.Since == "" {
		return wanted, nil
	}
	changes, err := changedLines(ctx, m.root, options.Since)
	if err != nil {
		return nil, err
	}
	if len(options.Files) > 0 {
		maps.DeleteFunc(changes, func(file string, _ lineSet) bool {
			_, isWanted := wanted[file]
			return !isWanted
		})
	}
	return changes, nil
}

func (m *Manager) hintsFrom(
	ctx context.Context, proc *serverProcess, files []string,
	lines map[string]lineSet, found *Hints,
) (err error) {
	started := time.Now()
	defer func() { proc.recordRequest(started, err) }()
	if err := m.waitReady(ctx, proc, m.readinessTimeout, 0); err != nil {
		return err
	}
	if err := proc.syncWorkspace(ctx, ""); err != nil {
		return err
	}
	index, err := newSymbolIndex(proc)
	if err != nil {
		return err
	}
	patterns, err := compileHints(proc.entry.Hints)
	if err != nil {
		return err
	}
	var readable []string
	for _, file := range files {
		hints, err := index.patternHints(ctx, file, lines[file], patterns)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			found.Gaps = append(found.Gaps, fmt.Sprintf("%s was not checked: %s", file, err))
			continue
		}
		found.Hints = append(found.Hints, hints...)
		readable = append(readable, file)
	}
	found.Files += len(readable)
	if !proc.listsFileSymbols() {
		found.Gaps = append(found.Gaps, fmt.Sprintf("language server %q does not list the "+
			"symbols of a file, so hidden uses were not looked for", proc.entry.Name))
		return nil
	}
	return index.hiddenUses(ctx, readable, lines, found)
}

type hintPattern struct {
	expression *regexp.Regexp
	message    string
}

func compileHints(hints []config.Hint) ([]hintPattern, error) {
	patterns := make([]hintPattern, len(hints))
	for index, hint := range hints {
		expression, err := regexp.Compile(hint.Pattern)
		if err != nil {
			return nil, fmt.Errorf("hints pattern %q: %w", hint.Pattern, err)
		}
		patterns[index] = hintPattern{expression: expression, message: hint.Message}
	}
	return patterns, nil
}

// patternHints matches each line that counts against patterns. A comment
// that takes the whole line runs nothing, so it does not count.
func (x *symbolIndex) patternHints(
	ctx context.Context, file string, lines lineSet, patterns []hintPattern,
) ([]Hint, error) {
	if _, err := x.line(ctx, Location{File: file, Line: 1}); err != nil {
		return nil, err
	}
	var hints []Hint
	for index, line := range x.lines[file] {
		if !lines.has(index+1) || isCommentLine(line) || strings.Contains(line, hintAllowMark) {
			continue
		}
		for _, pattern := range patterns {
			match := pattern.expression.FindStringIndex(line)
			if match == nil {
				continue
			}
			hints = append(hints, Hint{
				Kind: HintPattern, Message: pattern.message, Text: mentionText(line, match[0]),
				Location: Location{
					File: file, Line: index + 1, Column: utf16Column(line, match[0]),
				},
			})
		}
	}
	return hints, nil
}

// hiddenUses looks for functions declared on the lines that count which
// nothing uses, and whose name a string or a data file holds.
func (x *symbolIndex) hiddenUses(
	ctx context.Context, files []string, lines map[string]lineSet, found *Hints,
) error {
	functions, names, err := x.unusedFunctions(ctx, files, lines, found)
	if err != nil || len(functions) == 0 {
		return err
	}
	text, err := newCheckoutText(ctx, x.proc)
	if err != nil {
		return err
	}
	// One pass over the text serves every function.
	scan, err := findMentions(ctx, text.directory, text.files, names)
	if err != nil {
		return err
	}
	for _, function := range functions {
		// Only whether there is a direct user matters, so one is enough.
		impact, err := analyzeImpact(ctx, scannedIndex{x, scan}, function.name.Location,
			ImpactOptions{DepthMax: 1, SymbolsMax: 1})
		if err != nil {
			return fmt.Errorf("look for uses of %s: %w", function.label, err)
		}
		if len(impact.Affected) > 0 {
			continue
		}
		for _, gap := range impact.Gaps {
			if !slices.Contains(found.Gaps, gap) {
				found.Gaps = append(found.Gaps, gap)
			}
		}
		hint, isHidden, err := x.hiddenUse(ctx, function, impact.Mentions)
		if err != nil {
			return err
		}
		if isHidden {
			found.Hints = append(found.Hints, hint)
		}
	}
	changed, err := x.changedSince(ctx, text)
	if err != nil {
		return err
	}
	if changed {
		found.Gaps = append(found.Gaps, filesChangedGap)
	}
	return nil
}

// unusedFunctions lists the functions declared on the lines that count for
// which the server lists no use, and their names. Most functions have one, so
// this spares them the search for uses the server does not list.
func (x *symbolIndex) unusedFunctions(
	ctx context.Context, files []string, lines map[string]lineSet, found *Hints,
) (functions []fileSymbol, names []string, err error) {
	if _, err := x.learn(ctx, files); err != nil {
		return nil, nil, err
	}
	// A file can declare one function for each of two dialects.
	seen := make(map[Location]bool)
	for _, file := range files {
		symbols, err := x.fileSymbols(ctx, file)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, err
			}
			found.Gaps = append(found.Gaps, err.Error())
			continue
		}
		for _, symbol := range symbols {
			if !isFunction(symbol.kind) || !lines[file].has(symbol.name.Line) ||
				seen[symbol.name.Location] {
				continue
			}
			seen[symbol.name.Location] = true
			isUsed, err := x.isUsed(ctx, symbol)
			if err != nil {
				return nil, nil, err
			}
			if isUsed {
				continue
			}
			if len(functions) >= maxHintFunctions {
				found.Gaps = append(found.Gaps, fmt.Sprintf(
					"hidden uses were looked for only for the first %d functions "+
						"without a visible use; name fewer files", maxHintFunctions))
				return functions, names, nil
			}
			name, err := x.nameOf(ctx, symbol.name)
			if err != nil {
				return nil, nil, err
			}
			functions = append(functions, symbol)
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return functions, names, nil
}

func isFunction(kind protocol.SymbolKind) bool {
	return kind == protocol.SymbolKindFunction || kind == protocol.SymbolKindMethod
}

// isUsed tells whether the server lists a use of function outside its body.
// An error is not reported here, because the analysis of a function that
// seems unused meets it again, and reports it.
func (x *symbolIndex) isUsed(ctx context.Context, function fileSymbol) (bool, error) {
	uses, err := x.references(ctx, function.name.Location)
	if err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		return false, nil
	}
	return slices.ContainsFunc(uses, func(use span) bool {
		return !function.body.contains(use.Location)
	}), nil
}

// hiddenUse picks the mention that names function, if one does.
func (x *symbolIndex) hiddenUse(
	ctx context.Context, function fileSymbol, mentions []Mention,
) (Hint, bool, error) {
	declaration, err := x.line(ctx, function.name.Location)
	if err != nil || strings.Contains(declaration, hintAllowMark) {
		return Hint{}, false, err
	}
	for _, mention := range mentions {
		if function.body.contains(mention.Location) {
			continue
		}
		line, err := x.line(ctx, mention.Location)
		if err != nil {
			if ctx.Err() != nil {
				return Hint{}, false, err
			}
			// The search read it a moment ago, so it changed, and the
			// request reports that at its end.
			continue
		}
		from := byteOffset(line, mention.Location.Column)
		if strings.Contains(line, hintAllowMark) ||
			!namesCode(mention.Location.File, line, from, from+len(mention.Name)) {
			continue
		}
		return Hint{
			Kind: HintHiddenUse, Name: function.label, Location: function.name.Location,
			Text:    mentionText(declaration, 0),
			NamedAt: mention.Location, NamedText: mention.Text,
			Message: fmt.Sprintf("no use of %s can be seen, but its name stands in a string or "+
				"a data file; if that runs it, refer to it from code, directly or in a table "+
				"from names to functions", function.label),
		}, true, nil
	}
	return Hint{}, false, nil
}

// namesCode tells whether a mention can be a use by name rather than prose:
// it stands in a data file, or in a quoted string without spaces.
func namesCode(file, line string, from, to int) bool {
	if isCommentLine(line) {
		return false
	}
	switch strings.ToLower(filepath.Ext(file)) {
	case ".yaml", ".yml", ".json", ".edn", ".toml", ".xml", ".properties", ".ini", ".conf",
		".cfg", ".env", ".sql", ".csv":
		return true
	case ".md", ".txt", ".rst", ".adoc":
		return false
	}
	begin := strings.LastIndexAny(line[:from], "\"'`")
	if begin < 0 {
		return false
	}
	end := strings.IndexByte(line[to:], line[begin])
	return end >= 0 && !strings.ContainsAny(line[begin:to+end], " \t")
}

// isCommentLine goes by how most languages start a comment. A line it
// misjudges costs a hint, not an answer.
func isCommentLine(line string) bool {
	line = strings.TrimSpace(line)
	return slices.ContainsFunc([]string{"//", "/*", "* ", "# ", ";", "--"},
		func(start string) bool { return strings.HasPrefix(line, start) })
}

// scannedIndex answers text searches from one that was already made.
type scannedIndex struct {
	*symbolIndex
	scan mentionScan
}

func (x scannedIndex) search(_ context.Context, names []string) (mentionScan, error) {
	scan := mentionScan{byName: make(map[string][]mention, len(names)), unread: x.scan.unread}
	for _, name := range names {
		scan.byName[name] = x.scan.byName[name]
		if slices.Contains(x.scan.truncated, name) {
			scan.truncated = append(scan.truncated, name)
			// Its other mentions were dropped, so every file counts.
			scan.files = x.scan.files
		}
		for _, one := range scan.byName[name] {
			scan.files = append(scan.files, one.place.File)
		}
	}
	slices.SortFunc(scan.files, cmp.Compare[string])
	scan.files = slices.Compact(scan.files)
	return scan, nil
}
