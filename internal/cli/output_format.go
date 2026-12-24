package cli

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
)

// formatVariable chooses the default format for every command, so that an
// environment states once what its agents read best.
const formatVariable = "WAYTHROUGH_FORMAT"

// outputFormat is how a command prints its result. Notes and errors are
// plain text on stderr in every format, so stdout holds only the result.
type outputFormat string

const (
	formatText outputFormat = "text"
	formatJSON outputFormat = "json"
	formatCSV  outputFormat = "csv"
)

// parseOutputFormat reads a format that source, a flag or a variable, names.
func parseOutputFormat(source, value string) (outputFormat, error) {
	switch format := outputFormat(value); format {
	case formatText, formatJSON, formatCSV:
		return format, nil
	default:
		return "", fmt.Errorf("%s must be text, json, or csv, got %q", source, value)
	}
}

// addFormatFlags gives cmd --format and its shorthand --json. The function
// it returns resolves them once the flags are parsed. A command calls it
// before its work, so that a bad value costs no time.
func addFormatFlags(cmd *cobra.Command) func() (outputFormat, error) {
	format := cmd.Flags().String("format", "",
		"output format: text, json, or csv (default text, or "+formatVariable+")")
	jsonShorthand := cmd.Flags().Bool("json", false, "same as --format json")
	cmd.MarkFlagsMutuallyExclusive("format", "json")
	return func() (outputFormat, error) {
		if cmd.Flags().Changed("format") {
			return parseOutputFormat("--format", *format)
		}
		if *jsonShorthand {
			return formatJSON, nil
		}
		if value := os.Getenv(formatVariable); value != "" {
			return parseOutputFormat(formatVariable, value)
		}
		return formatText, nil
	}
}

// writeJSON prints value as one line. Source code is full of characters
// that HTML would escape, and nothing here is HTML.
func writeJSON(stdout io.Writer, value any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("write JSON result: %w", err)
	}
	return nil
}

// writeCSV prints header, then rows. The header comes even with no rows, so
// that an empty result differs from no result.
func writeCSV(stdout io.Writer, header []string, rows [][]string) error {
	for index, row := range rows {
		if len(row) != len(header) {
			panic(fmt.Sprintf("cli: CSV row %d has %d fields, and the header %d",
				index, len(row), len(header)))
		}
	}
	writer := csv.NewWriter(stdout)
	if err := writer.Write(header); err != nil {
		return fmt.Errorf("write CSV header: %w", err)
	}
	// WriteAll flushes, and reports what the flush could not write.
	if err := writer.WriteAll(rows); err != nil {
		return fmt.Errorf("write CSV result: %w", err)
	}
	return nil
}
