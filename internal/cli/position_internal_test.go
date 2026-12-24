package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSymbolColumnFindsOneWholeWord(t *testing.T) {
	cases := []struct {
		name, line, symbol string
		want               int
	}{
		{"declaration", "func Execute(args []string) int {", "Execute", 6},
		{"longer word before it", "ExecuteAll(); Execute()", "Execute", 15},
		{"pointer", "\tvar x *Foo", "Foo", 9},
		{"hyphenated name given whole", "(defn parse-header [x]", "parse-header", 7},
		{"spaced subtraction", "total - used", "used", 9},
		// LSP counts UTF-16 units: é is one, and the emoji is two.
		{"text outside ASCII", "é😀 name", "name", 5},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := symbolColumn(test.line, test.symbol)
			if err != nil || got != test.want {
				t.Fatalf("got column %d, error %v; want %d", got, err, test.want)
			}
		})
	}
}

func TestSymbolColumnRefusesToGuess(t *testing.T) {
	cases := []struct{ name, line, symbol, want string }{
		{"absent", "func main() {", "Execute", "no symbol"},
		{"only inside a longer word", "ExecuteAll()", "Execute", "no symbol"},
		{"repeated", "x = foo.x", "x", "one of: 1, 9"},
		{"part of a hyphenated name", "(defn parse-header [x]", "parse", "column 7"},
		{"end of a hyphenated name", "(defn parse-header [x]", "header", "column 13"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := symbolColumn(test.line, test.symbol)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got error %v, want one containing %q", err, test.want)
			}
		})
	}
}

func TestParsePosition(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "a.x")
	if err := os.WriteFile(path, []byte("one\ntwo :key/name\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	valid := map[string]symbolPosition{
		"a.x:1:2":            {path, 1, 2},
		path + ":1:one":      {path, 1, 1},
		"a.x:2::key/name":    {path, 2, 5},
		"./sub/../a.x:2:two": {path, 2, 1},
	}
	for argument, want := range valid {
		got, err := parsePosition(context.Background(), argument, directory)
		if err != nil || got != want {
			t.Errorf("%s: got %+v, error %v; want %+v", argument, got, err, want)
		}
	}

	invalid := map[string]string{
		"a.x":                 "must be FILE:LINE",
		"a.x:1":               "must be FILE:LINE",
		"a.x:0:one":           "at least 1",
		"a.x:1:0":             "at least 1",
		"a.x:99999999999:one": "out of range",
		"a.x:9:one":           "no line 9",
		"absent.x:1:one":      "absent.x",
		".:1:one":             "regular file",
	}
	for argument, want := range invalid {
		_, err := parsePosition(context.Background(), argument, directory)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got error %v, want one containing %q", argument, err, want)
		}
	}
}
