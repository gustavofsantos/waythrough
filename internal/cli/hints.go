package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

func newHintsCommand() *cobra.Command {
	var since string
	var fails bool
	return projectQuery{
		use:   "hints [FILE...]",
		short: "Find code that a language server cannot follow, and what to write instead",
		long: "Find links between parts of the code that exist only when it runs. A language " +
			"server cannot follow them, so impact, refs, and rename miss them, and so does " +
			"whoever changes the code next.\n\n" +
			"  hidden_use  nothing uses a function, but a string or a data file holds its name\n" +
			"  pattern     a line matches a pattern under hints in the configuration, such as " +
			"a lookup by a computed name\n\n" +
			"Without FILE, hints checks the lines that are not committed yet, or with --since " +
			"those changed since this branch left that revision. Existing code is left alone. " +
			"With FILE and without --since, it checks the whole file.\n\n" +
			"Each result is one line, FILE:LINE:COLUMN: KIND: MESSAGE. A hint is advice: where " +
			"the code is as it should be, put waythrough:allow in a comment on the line. Exit " +
			"status is 0 even with hints, unless --fail is given.",
		example: "  waythrough hints\n" +
			"  waythrough hints src/app/jobs.clj\n" +
			"  waythrough hints --since origin/main --fail",
		arguments: cobra.ArbitraryArgs, timeout: defaultImpactTimeout, linger: defaultQueryLinger,
		addFlags: func(cmd *cobra.Command) {
			cmd.Flags().StringVar(&since, "since", "",
				"check only lines changed since this git revision")
			cmd.Flags().BoolVar(&fails, "fail", false,
				"exit 1 when there is a hint, or something could not be checked")
		},
		call: func(_ context.Context, args []string, directory string) (daemonCall, string, error) {
			arguments := map[string]any{}
			workspaceFile := filepath.Join(directory, "project")
			if len(args) > 0 {
				files := make([]string, len(args))
				for index, file := range args {
					files[index] = absoluteFile(file, directory)
				}
				arguments["files"] = files
				workspaceFile = files[0]
			}
			if since != "" {
				arguments["since"] = since
			}
			return daemonCall{tool: "get_hints", arguments: arguments}, workspaceFile, nil
		},
		view: viewHints,
		verdict: func(raw json.RawMessage) error {
			if !fails {
				return nil
			}
			var answer hintsAnswer
			if err := decodeAnswer(raw, &answer); err != nil {
				return err
			}
			if len(answer.Hints) == 0 && len(answer.Gaps) == 0 {
				return nil
			}
			return fmt.Errorf("%d hints, and %d things that could not be checked",
				len(answer.Hints), len(answer.Gaps))
		},
	}.command()
}

type hintsAnswer struct {
	Hints []struct {
		sourceLocation
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Message string `json:"message"`
		NamedAt *struct {
			File   string `json:"file"`
			Line   int    `json:"line"`
			Column int    `json:"column"`
		} `json:"named_at"`
		NamedText string `json:"named_text"`
	} `json:"hints"`
	Gaps         []string `json:"gaps"`
	FilesChecked int      `json:"files_checked"`
}

func viewHints(raw json.RawMessage, directory string) (queryView, error) {
	var answer hintsAnswer
	if err := decodeAnswer(raw, &answer); err != nil {
		return queryView{}, err
	}
	view := queryView{header: []string{
		"kind", "name", "file", "line", "column", "message", "text",
		"named_file", "named_line", "named_column", "named_text",
	}}
	var text strings.Builder
	for _, one := range answer.Hints {
		namedFile, namedLine, namedColumn, named := "", "", "", ""
		if at := one.NamedAt; at != nil {
			namedFile = at.File
			namedLine, namedColumn = strconv.Itoa(at.Line), strconv.Itoa(at.Column)
			named = fmt.Sprintf(" (named at %s: %s)",
				placeText(directory, at.File, at.Line, at.Column), printable(one.NamedText))
		}
		fmt.Fprintf(&text, "%s: %s: %s%s\n", placeText(directory, one.File, one.Line, one.Column),
			one.Kind, printable(one.Message), named)
		view.rows = append(view.rows, []string{
			one.Kind, one.Name, one.File, strconv.Itoa(one.Line), strconv.Itoa(one.Column),
			one.Message, one.Text, namedFile, namedLine, namedColumn, one.NamedText,
		})
	}
	view.text = text.String()
	view.notes = append(view.notes,
		fmt.Sprintf("%d hints in %d files checked", len(answer.Hints), answer.FilesChecked))
	for _, gap := range answer.Gaps {
		view.notes = append(view.notes, "incomplete: "+printable(gap))
	}
	return view, nil
}
