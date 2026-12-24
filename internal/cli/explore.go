package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gustavofsantos/waythrough/internal/lsp"
)

const (
	// defaultImpactTimeout leaves a cold start and a long analysis time.
	defaultImpactTimeout = 15 * time.Minute
	// defaultWaitTimeout covers a server that indexes a large repository
	// and its dependencies for the first time.
	defaultWaitTimeout = 30 * time.Minute
	// defaultWaitLinger keeps an index that took minutes to build longer
	// than a query does.
	defaultWaitLinger = time.Hour
)

// answerSymbol is a symbol as the daemon's tools describe one.
type answerSymbol struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Detail  string `json:"detail"`
	File    string `json:"file"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	EndLine int    `json:"end_line"`
	Depth   int    `json:"depth"`
}

// answerProject is a project that the daemon left without a server.
type answerProject struct {
	Server string `json:"server"`
	Root   string `json:"root"`
}

func newImpactCommand() *cobra.Command {
	var depth, symbolsMax int
	return projectQuery{
		use:   "impact FILE:LINE:SYMBOL",
		short: "Find everything a change to a symbol can reach",
		long: "Find the users of a symbol, their users, and so on, up to the entry points: " +
			"the code nothing else in the project uses.\n\n" +
			"A language server cannot see a use through a string, a configuration file, or a " +
			"dynamic lookup. So impact also searches the text of the checkout for each name, " +
			"asks the server what every occurrence means, and lists those it cannot explain " +
			"as unresolved, the symbol's own first. Read them: each is a comment, or a use " +
			"that static analysis cannot follow.\n\n" +
			"Text output has one line for each finding:\n" +
			"  DEPTH NAME FILE:LINE:COLUMN [entry] [test] via NAME at FILE:LINE:COLUMN\n" +
			"  unresolved NAME FILE:LINE:COLUMN: SOURCE\n" +
			"Notes on stderr say what was left out, if anything was. JSON has them as gaps.\n\n" +
			"It cannot prove that a change is safe: reflection that builds a name from parts, " +
			"and users in other repositories, leave no trace here.",
		example: "  waythrough impact src/app/money.clj:12:round-cents\n" +
			"  waythrough impact internal/cli/cli.go:14:Execute --depth 2 --format json",
		arguments: cobra.ExactArgs(1), timeout: defaultImpactTimeout, linger: defaultQueryLinger,
		addFlags: func(cmd *cobra.Command) {
			cmd.Flags().IntVar(&depth, "depth", 0,
				"levels of users to follow; 1 is direct users, 0 follows all")
			cmd.Flags().IntVar(&symbolsMax, "max-symbols", lsp.DefaultImpactSymbols,
				"most affected symbols to report")
		},
		call: positionCall("analyze_impact", func() map[string]any {
			return map[string]any{"depth": depth, "max_symbols": symbolsMax}
		}),
		view: viewImpact,
	}.command()
}

type impactAnswer struct {
	Targets  []answerSymbol `json:"targets"`
	Affected []struct {
		answerSymbol
		Via        string         `json:"via"`
		Site       sourceLocation `json:"site"`
		Text       string         `json:"text"`
		EntryPoint bool           `json:"entry_point"`
		Test       bool           `json:"test"`
	} `json:"affected"`
	UnresolvedMentions []struct {
		sourceLocation
		Name  string `json:"name"`
		Depth int    `json:"depth"`
	} `json:"unresolved_mentions"`
	Gaps         []string `json:"gaps"`
	FilesIndexed int      `json:"files_indexed"`
}

func viewImpact(raw json.RawMessage, directory string) (queryView, error) {
	var answer impactAnswer
	if err := decodeAnswer(raw, &answer); err != nil {
		return queryView{}, err
	}
	view := queryView{header: []string{
		"finding", "depth", "name", "kind", "file", "line", "column", "entry_point", "test",
		"via", "site_file", "site_line", "site_column", "text",
	}}
	var text strings.Builder
	for _, target := range answer.Targets {
		place := placeText(directory, target.File, target.Line, target.Column)
		fmt.Fprintf(&text, "0 %s %s\n", printable(target.Name), place)
		view.rows = append(view.rows, []string{
			"target", "0", target.Name, target.Kind, target.File, strconv.Itoa(target.Line),
			strconv.Itoa(target.Column), "", "", "", "", "", "", "",
		})
	}
	entryPoints, tests := 0, 0
	for _, one := range answer.Affected {
		marks := ""
		if one.EntryPoint {
			entryPoints++
			marks += " [entry]"
		}
		if one.Test {
			tests++
			marks += " [test]"
		}
		fmt.Fprintf(&text, "%d %s %s%s via %s at %s\n", one.Depth, printable(one.Name),
			placeText(directory, one.File, one.Line, one.Column), marks, printable(one.Via),
			placeText(directory, one.Site.File, one.Site.Line, one.Site.Column))
		view.rows = append(view.rows, []string{
			"affected", strconv.Itoa(one.Depth), one.Name, one.Kind, one.File,
			strconv.Itoa(one.Line), strconv.Itoa(one.Column),
			strconv.FormatBool(one.EntryPoint), strconv.FormatBool(one.Test), one.Via,
			one.Site.File, strconv.Itoa(one.Site.Line), strconv.Itoa(one.Site.Column), one.Text,
		})
	}
	for _, one := range answer.UnresolvedMentions {
		fmt.Fprintf(&text, "unresolved %s %s: %s\n", printable(one.Name),
			placeText(directory, one.File, one.Line, one.Column), printable(one.Text))
		view.rows = append(view.rows, []string{
			"unresolved", strconv.Itoa(one.Depth), one.Name, "", one.File, strconv.Itoa(one.Line),
			strconv.Itoa(one.Column), "", "", "", "", "", "", one.Text,
		})
	}
	view.text = text.String()
	view.notes = append(view.notes, fmt.Sprintf(
		"%d affected symbols, %d of them entry points and %d in tests; %d unresolved mentions "+
			"to read", len(answer.Affected), entryPoints, tests, len(answer.UnresolvedMentions)))
	if answer.FilesIndexed > 0 {
		view.notes = append(view.notes, fmt.Sprintf(
			"the server had not indexed %d of the files searched, and has now; "+
				"waythrough doctor FILE may say why", answer.FilesIndexed))
	}
	for _, gap := range answer.Gaps {
		view.notes = append(view.notes, "incomplete: "+printable(gap))
	}
	return view, nil
}

func newSymbolsCommand() *cobra.Command {
	var file string
	return projectQuery{
		use:   "symbols NAME",
		short: "Find symbols by name, without knowing the file",
		long: "Find the project's symbols whose name matches NAME, by the language server's " +
			"own idea of a match, which usually accepts part of a name.\n\n" +
			"Each result is one line, FILE:LINE:COLUMN: KIND NAME. Every server the project " +
			"needs is asked, unless --file narrows it.",
		example:   "  waythrough symbols round-cents\n  waythrough symbols Execute --format csv",
		arguments: cobra.ExactArgs(1), timeout: defaultQueryTimeout, linger: defaultQueryLinger,
		addFlags: func(cmd *cobra.Command) {
			cmd.Flags().StringVar(&file, "file", "",
				"ask only the server of this file, for this file's project")
		},
		call: func(_ context.Context, args []string, directory string) (daemonCall, string, error) {
			call := daemonCall{tool: "find_symbol", arguments: map[string]any{"query": args[0]}}
			if file == "" {
				return call, filepath.Join(directory, "project"), nil
			}
			path := absoluteFile(file, directory)
			call.arguments["file"] = path
			return call, path, nil
		},
		view: viewSymbols,
	}.command()
}

func newOutlineCommand() *cobra.Command {
	return projectQuery{
		use:   "outline FILE",
		short: "List what a file declares, and the lines each declaration spans",
		long: "List what a file declares, so that only the part that matters needs reading.\n\n" +
			"Each result is one line, FILE:LINE:COLUMN: KIND NAME, then the last line of its " +
			"body. A nested declaration is indented.",
		example:   "  waythrough outline internal/cli/cli.go",
		arguments: cobra.ExactArgs(1), timeout: defaultQueryTimeout, linger: defaultQueryLinger,
		call: fileCall("list_file_symbols"), view: viewSymbols,
	}.command()
}

func viewSymbols(raw json.RawMessage, directory string) (queryView, error) {
	var answer struct {
		Symbols     []answerSymbol  `json:"symbols"`
		NotSearched []answerProject `json:"not_searched"`
	}
	if err := decodeAnswer(raw, &answer); err != nil {
		return queryView{}, err
	}
	view := queryView{header: []string{
		"name", "kind", "detail", "file", "line", "column", "end_line", "depth",
	}}
	var text strings.Builder
	for _, symbol := range answer.Symbols {
		endLine := ""
		fmt.Fprintf(&text, "%s: %s%s %s", placeText(directory, symbol.File, symbol.Line,
			symbol.Column), strings.Repeat("  ", symbol.Depth), symbol.Kind, printable(symbol.Name))
		if symbol.EndLine > 0 {
			endLine = strconv.Itoa(symbol.EndLine)
			fmt.Fprintf(&text, " (to line %d)", symbol.EndLine)
		}
		if symbol.Detail != "" && symbol.EndLine == 0 {
			fmt.Fprintf(&text, " in %s", printable(symbol.Detail))
		}
		text.WriteString("\n")
		view.rows = append(view.rows, []string{
			symbol.Name, symbol.Kind, symbol.Detail, symbol.File, strconv.Itoa(symbol.Line),
			strconv.Itoa(symbol.Column), endLine, strconv.Itoa(symbol.Depth),
		})
	}
	view.text = text.String()
	if len(answer.Symbols) == 0 {
		view.notes = []string{"no results"}
	}
	for _, project := range answer.NotSearched {
		view.notes = append(view.notes, fmt.Sprintf("not searched: %s, a project of its own; "+
			"use --file with one of its files", printablePath(project.Root)))
	}
	return view, nil
}

func newCallsCommand() *cobra.Command {
	var incoming bool
	return projectQuery{
		use:   "calls FILE:LINE:SYMBOL",
		short: "List the functions a function calls, or with --incoming its callers",
		long: "List the functions the function at a position calls directly. With --incoming, " +
			"list the ones that call it; impact follows those further, and finds uses that " +
			"are not calls.\n\n" +
			"Each result is one line, FILE:LINE:COLUMN: KIND NAME, then where the calls are.",
		example:   "  waythrough calls internal/cli/cli.go:14:Execute",
		arguments: cobra.ExactArgs(1), timeout: defaultQueryTimeout, linger: defaultQueryLinger,
		addFlags: func(cmd *cobra.Command) {
			cmd.Flags().BoolVar(&incoming, "incoming", false, "list the callers instead")
		},
		call: positionCall("get_call_hierarchy", func() map[string]any {
			if incoming {
				return map[string]any{"direction": "incoming"}
			}
			return map[string]any{"direction": "outgoing"}
		}),
		view: viewCalls,
	}.command()
}

func viewCalls(raw json.RawMessage, directory string) (queryView, error) {
	var answer struct {
		Roots []struct {
			Calls []struct {
				Symbol    answerSymbol     `json:"symbol"`
				CallSites []sourceLocation `json:"call_sites"`
			} `json:"calls"`
		} `json:"roots"`
	}
	if err := decodeAnswer(raw, &answer); err != nil {
		return queryView{}, err
	}
	view := queryView{header: []string{
		"name", "kind", "file", "line", "column", "site_file", "site_line", "site_column",
	}}
	var text strings.Builder
	for _, root := range answer.Roots {
		for _, call := range root.Calls {
			symbol := call.Symbol
			row := []string{
				symbol.Name, symbol.Kind, symbol.File, strconv.Itoa(symbol.Line),
				strconv.Itoa(symbol.Column),
			}
			fmt.Fprintf(&text, "%s: %s %s", placeText(directory, symbol.File, symbol.Line,
				symbol.Column), symbol.Kind, printable(symbol.Name))
			for index, site := range call.CallSites {
				separator := ","
				if index == 0 {
					separator = ", called at"
				}
				fmt.Fprintf(&text, "%s %s", separator,
					placeText(directory, site.File, site.Line, site.Column))
				view.rows = append(view.rows, append(row[:len(row):len(row)],
					site.File, strconv.Itoa(site.Line), strconv.Itoa(site.Column)))
			}
			if len(call.CallSites) == 0 {
				view.rows = append(view.rows, append(row, "", "", ""))
			}
			text.WriteString("\n")
		}
	}
	view.text = text.String()
	if view.text == "" {
		view.notes = []string{"no results"}
	}
	return view, nil
}

func newCheckCommand() *cobra.Command {
	return projectQuery{
		use:   "check FILE",
		short: "List the errors and warnings a language server finds in a file",
		long: "List the problems the language server finds in a file, such as a call with the " +
			"wrong number of arguments. Run it on each file you changed.\n\n" +
			"Each result is one line, LINE:COLUMN: SEVERITY: MESSAGE. Exit status is 0 " +
			"when the server answered, even with problems.",
		example:   "  waythrough check internal/cli/cli.go",
		arguments: cobra.ExactArgs(1), timeout: defaultQueryTimeout, linger: defaultQueryLinger,
		call: fileCall("get_diagnostics"), view: viewDiagnostics,
	}.command()
}

func viewDiagnostics(raw json.RawMessage, _ string) (queryView, error) {
	var answer struct {
		Diagnostics []struct {
			StartLine   int    `json:"start_line"`
			StartColumn int    `json:"start_column"`
			EndLine     int    `json:"end_line"`
			EndColumn   int    `json:"end_column"`
			Severity    string `json:"severity"`
			Message     string `json:"message"`
			Source      string `json:"source"`
			Code        string `json:"code"`
		} `json:"diagnostics"`
	}
	if err := decodeAnswer(raw, &answer); err != nil {
		return queryView{}, err
	}
	view := queryView{header: []string{
		"severity", "line", "column", "end_line", "end_column", "source", "code", "message",
	}}
	var text strings.Builder
	for _, one := range answer.Diagnostics {
		fmt.Fprintf(&text, "%d:%d: %s: %s", one.StartLine, one.StartColumn, one.Severity,
			printable(one.Message))
		if one.Code != "" {
			fmt.Fprintf(&text, " [%s]", printable(one.Code))
		}
		text.WriteString("\n")
		view.rows = append(view.rows, []string{
			one.Severity, strconv.Itoa(one.StartLine), strconv.Itoa(one.StartColumn),
			strconv.Itoa(one.EndLine), strconv.Itoa(one.EndColumn), one.Source, one.Code,
			one.Message,
		})
	}
	view.text = text.String()
	if len(answer.Diagnostics) == 0 {
		view.notes = []string{"no problems"}
	}
	return view, nil
}

func newWaitCommand() *cobra.Command {
	fileArgument := fileCall("wait_until_ready")
	return projectQuery{
		use:   "wait [FILE]",
		short: "Start the project's language servers, and block until they can answer",
		long: "Start the language server of each language the project uses, and block until " +
			"every one can answer. With FILE, wait only for the server of that file. Where a " +
			"checkout holds several projects side by side, only the first is started, to " +
			"spare memory, and stderr names the others.\n\n" +
			"Run it once when an environment starts, since a large repository can take minutes " +
			"to index. Later commands then answer at once, for as long as the daemon stays: " +
			"--linger after its last use. While it waits it says so on stderr.\n\n" +
			"Exit status is 0 when every server is ready, and 1 when one failed or --timeout " +
			"passed. After a timeout the servers go on starting, so wait again.",
		example:   "  waythrough wait\n  waythrough wait src/app/core.clj --timeout 10m",
		arguments: cobra.MaximumNArgs(1), timeout: defaultWaitTimeout, linger: defaultWaitLinger,
		call: func(
			ctx context.Context, args []string, directory string,
		) (daemonCall, string, error) {
			call, file, err := fileArgument(ctx, args, directory)
			call.reportsStarting = true
			return call, file, err
		},
		view: viewReady,
	}.command()
}

func viewReady(raw json.RawMessage, _ string) (queryView, error) {
	var answer struct {
		Servers []struct {
			Server              string `json:"server"`
			Root                string `json:"root"`
			Status              string `json:"status"`
			StartupMilliseconds int64  `json:"startup_ms"`
		} `json:"servers"`
		NotStarted []answerProject `json:"not_started"`
	}
	if err := decodeAnswer(raw, &answer); err != nil {
		return queryView{}, err
	}
	view := queryView{header: []string{"server", "status", "root", "startup_ms"}}
	var text strings.Builder
	for _, server := range answer.Servers {
		startup := time.Duration(server.StartupMilliseconds) * time.Millisecond
		fmt.Fprintf(&text, "%s: %s, root %s, started in %s\n", printable(server.Server),
			server.Status, printablePath(server.Root), formatDuration(startup))
		view.rows = append(view.rows, []string{
			server.Server, server.Status, server.Root,
			strconv.FormatInt(server.StartupMilliseconds, 10),
		})
	}
	view.text = text.String()
	for _, project := range answer.NotStarted {
		view.notes = append(view.notes, fmt.Sprintf("not started: %s for %s, a project of its "+
			"own; wait with one of its files starts it", printable(project.Server),
			printablePath(project.Root)))
	}
	return view, nil
}
