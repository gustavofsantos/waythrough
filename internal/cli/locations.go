package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// sourceTextRunesMax bounds the source shown for one result, so that a
// match in a minified file does not flood an agent's context.
const sourceTextRunesMax = 200

// sourceLocation is one result: where it is, and the source line there.
type sourceLocation struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	// Text is empty when the file cannot be read, as with a definition
	// inside an archive. The location still stands.
	Text string `json:"text,omitempty"`
}

// selectLocations orders locations by file and position and returns at most
// limit of them, or all when limit is 0. A language server promises no
// order, and one question must print one answer every time.
func selectLocations(locations []sourceLocation, limit int) []sourceLocation {
	slices.SortFunc(locations, func(left, right sourceLocation) int {
		return cmp.Or(
			cmp.Compare(left.File, right.File),
			cmp.Compare(left.Line, right.Line),
			cmp.Compare(left.Column, right.Column),
		)
	})
	if limit > 0 && len(locations) > limit {
		return locations[:limit]
	}
	return locations
}

// addSourceText fills in each location's source line. It fails only when
// ctx ends, so that a timeout is never mistaken for files without text.
//
// Precondition: locations are sorted by file, so each file is read once and
// only one is held at a time.
func addSourceText(ctx context.Context, locations []sourceLocation) error {
	var file string
	var lines []string
	for index := range locations {
		location := &locations[index]
		if location.File != file {
			file, lines = location.File, nil
			if content, err := lsp.ReadSourceFile(ctx, file); err == nil {
				lines = strings.Split(string(content), "\n")
			}
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read source of results: %w", err)
		}
		if location.Line >= 1 && location.Line <= len(lines) {
			location.Text = excerpt(lines[location.Line-1])
		}
	}
	return nil
}

// excerpt returns the start of line, cleaned for a terminal. It cuts the
// raw bytes first, because a minified line can be megabytes long and can
// hold every result.
func excerpt(line string) string {
	const lineBytesMax = 4096
	line = strings.ToValidUTF8(line[:min(len(line), lineBytesMax)], "")
	text := []rune(printable(line))
	return string(text[:min(len(text), sourceTextRunesMax)])
}

func writeLocationsJSON(stdout io.Writer, locations []sourceLocation, total int) error {
	output := struct {
		Locations []sourceLocation `json:"locations"`
		// Total counts every result, including those past --limit.
		Total int `json:"total"`
	}{Locations: locations, Total: total}
	if output.Locations == nil {
		output.Locations = []sourceLocation{}
	}
	return writeJSON(stdout, output)
}

func writeLocationsCSV(stdout, stderr io.Writer, locations []sourceLocation, total int) error {
	rows := make([][]string, len(locations))
	for index, location := range locations {
		rows[index] = []string{
			location.File, strconv.Itoa(location.Line), strconv.Itoa(location.Column),
			location.Text,
		}
	}
	if err := writeCSV(stdout, []string{"file", "line", "column", "text"}, rows); err != nil {
		return err
	}
	return writeLocationsNote(stderr, len(locations), total)
}

// writeLocationsText prints results alone to stdout. What is missing from
// them goes to stderr, so a pipe never mistakes a note for a result.
func writeLocationsText(
	stdout, stderr io.Writer, locations []sourceLocation, total int, workingDirectory string,
) error {
	var text strings.Builder
	for _, location := range locations {
		file := printablePath(displayFile(workingDirectory, location.File))
		fmt.Fprintf(&text, "%s:%d:%d: %s\n", file, location.Line, location.Column, location.Text)
	}
	if _, err := io.WriteString(stdout, text.String()); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	return writeLocationsNote(stderr, len(locations), total)
}

// writeLocationsNote says what the printed results leave out.
func writeLocationsNote(stderr io.Writer, shown, total int) error {
	note := ""
	switch {
	case total == 0:
		note = "no results\n"
	case total > shown:
		note = fmt.Sprintf("showing %d of %d results; pass --limit 0 for all\n",
			shown, total)
	}
	if _, err := io.WriteString(stderr, note); err != nil {
		return fmt.Errorf("write note: %w", err)
	}
	return nil
}

// displayFile shortens file to a path relative to workingDirectory when it
// is inside it, which is also a path the next command accepts.
func displayFile(workingDirectory, file string) string {
	relative, err := filepath.Rel(workingDirectory, file)
	if err != nil || relative == ".." || strings.HasPrefix(relative, "../") {
		return file
	}
	return relative
}

// printablePath replaces what a terminal would act on. Unlike printable, it
// keeps every space, so that the path still names the file.
func printablePath(path string) string {
	return strings.Map(func(character rune) rune {
		if unicode.IsPrint(character) {
			return character
		}
		return '?'
	}, path)
}
