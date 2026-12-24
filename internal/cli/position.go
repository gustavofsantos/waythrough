package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// symbolPosition is a place in a file as a tool takes it: line and column
// are 1-based, and column counts UTF-16 code units, as LSP does.
type symbolPosition struct {
	file   string
	line   int
	column int
}

// positionPattern splits FILE:LINE:TARGET at the first line number, so a
// target may itself hold colons, as names in some languages do.
var positionPattern = regexp.MustCompile(`^(.+?):([0-9]+):(.+)$`)

// parsePosition reads FILE:LINE:COLUMN or FILE:LINE:SYMBOL. A symbol spares
// an agent from counting columns: text search already gives it the file and
// the line. workingDirectory is absolute, and a relative file resolves
// against it.
func parsePosition(
	ctx context.Context, argument, workingDirectory string,
) (symbolPosition, error) {
	parts := positionPattern.FindStringSubmatch(argument)
	if parts == nil {
		return symbolPosition{}, fmt.Errorf(
			"position %q must be FILE:LINE:SYMBOL or FILE:LINE:COLUMN", argument)
	}
	file := parts[1]
	if !filepath.IsAbs(file) {
		file = filepath.Join(workingDirectory, file)
	}
	line, err := positiveNumber(parts[2])
	if err != nil {
		return symbolPosition{}, fmt.Errorf("line in %q: %w", argument, err)
	}
	position := symbolPosition{file: filepath.Clean(file), line: line}

	target := parts[3]
	if strings.Trim(target, "0123456789") == "" {
		position.column, err = positiveNumber(target)
		if err != nil {
			return symbolPosition{}, fmt.Errorf("column in %q: %w", argument, err)
		}
		return position, nil
	}

	content, err := lsp.ReadSourceFile(ctx, position.file)
	if err != nil {
		return symbolPosition{}, fmt.Errorf("find %q in %s: %w", target, position.file, err)
	}
	lines := strings.Split(string(content), "\n")
	if line > len(lines) {
		return symbolPosition{}, fmt.Errorf(
			"%s has %d lines, so it has no line %d", position.file, len(lines), line)
	}
	position.column, err = symbolColumn(lines[line-1], target)
	if err != nil {
		return symbolPosition{}, fmt.Errorf("%s:%d: %w", parts[1], line, err)
	}
	return position, nil
}

// positiveNumber reads a 1-based number that also fits LSP's uint32.
func positiveNumber(text string) (int, error) {
	number, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parse number: %w", err)
	}
	if number < 1 {
		return 0, errors.New("numbers are 1-based and must be at least 1")
	}
	return int(number), nil
}

// symbolColumn returns the 1-based UTF-16 column of the one whole-word
// occurrence of symbol in line.
//
// It reports columns for the caller to choose from, rather than guess, in
// the two cases where a guess could answer for another symbol: several
// occurrences, such as a variable and a field, and an occurrence joined to
// another word by a hyphen, which is a subtraction in some languages and
// part of one name in others.
func symbolColumn(line, symbol string) (int, error) {
	var columns []string
	column := 0
	hyphenated := false
	// Bounded: every pass moves start forward by at least one byte.
	for start := 0; start < len(line); {
		offset := strings.Index(line[start:], symbol)
		if offset < 0 {
			break
		}
		begin := start + offset
		end := begin + len(symbol)
		if isWholeWord(line, begin, end) {
			column = len(utf16.Encode([]rune(line[:begin]))) + 1
			columns = append(columns, strconv.Itoa(column))
			hyphenated = hyphenated || touchesHyphenatedWord(line, begin, end)
		}
		start = end
	}

	switch {
	case len(columns) == 0:
		return 0, fmt.Errorf("line has no symbol %q", symbol)
	case len(columns) > 1:
		return 0, fmt.Errorf("symbol %q appears %d times; pass a column instead, one of: %s",
			symbol, len(columns), strings.Join(columns, ", "))
	case hyphenated:
		return 0, fmt.Errorf(
			"symbol %q is joined to another word by a hyphen; pass the whole name, or column %d",
			symbol, column)
	default:
		return column, nil
	}
}

func isWholeWord(line string, begin, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(line[:begin])
	after, _ := utf8.DecodeRuneInString(line[end:])
	return !isWordRune(before) && !isWordRune(after)
}

func touchesHyphenatedWord(line string, begin, end int) bool {
	if head, found := strings.CutSuffix(line[:begin], "-"); found {
		if before, _ := utf8.DecodeLastRuneInString(head); isWordRune(before) {
			return true
		}
	}
	if tail, found := strings.CutPrefix(line[end:], "-"); found {
		after, _ := utf8.DecodeRuneInString(tail)
		return isWordRune(after)
	}
	return false
}

func isWordRune(character rune) bool {
	return unicode.IsLetter(character) || unicode.IsDigit(character) ||
		character == '_' || character == '$'
}
