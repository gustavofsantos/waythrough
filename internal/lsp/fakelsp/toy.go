package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// toyIndex makes this server answer from an index of a toy language, so
// that a test can ask about code spread over files. It indexes only the
// documents it was sent, as clojure-lsp does when it cannot run a project's
// build tool.
//
// In the toy language "def NAME" at the start of a line defines a function,
// and the indented lines after it are its body. Any other word that is a
// defined name uses it, except in a comment, from "#" to the end of a line.
var toyIndex = flag.Bool("toy-index", false,
	"answer symbol questions from an index of the opened documents, in a toy language")

var toyDocuments = map[string]string{}

var toyWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

type toyPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type toyRange struct {
	Start toyPosition `json:"start"`
	End   toyPosition `json:"end"`
}

type toyLocation struct {
	URI   string   `json:"uri"`
	Range toyRange `json:"range"`
}

// toyOccurrence is one word of a document. body is set on a definition.
type toyOccurrence struct {
	name     string
	location toyLocation
	body     *toyRange
}

func toyOccurrences() []toyOccurrence {
	var occurrences []toyOccurrence
	uris := make([]string, 0, len(toyDocuments))
	for uri := range toyDocuments {
		uris = append(uris, uri)
	}
	slices.Sort(uris)
	for _, uri := range uris {
		lines := strings.Split(toyDocuments[uri], "\n")
		for number, line := range lines {
			code, _, _ := strings.Cut(line, "#")
			for _, word := range toyWord.FindAllStringIndex(code, -1) {
				one := toyOccurrence{name: code[word[0]:word[1]], location: toyLocation{
					URI: uri, Range: toyRange{
						Start: toyPosition{number, utf8.RuneCountInString(code[:word[0]])},
						End:   toyPosition{number, utf8.RuneCountInString(code[:word[1]])},
					},
				}}
				if one.name == "def" {
					continue
				}
				if word[0] == len("def ") && strings.HasPrefix(code, "def ") {
					last := number
					for last+1 < len(lines) && strings.HasPrefix(lines[last+1], " ") {
						last++
					}
					one.body = &toyRange{
						Start: toyPosition{number, 0}, End: toyPosition{last, len(lines[last])},
					}
				}
				occurrences = append(occurrences, one)
			}
		}
	}
	return occurrences
}

type toyParams struct {
	TextDocument struct {
		URI  string `json:"uri"`
		Text string `json:"text"`
	} `json:"textDocument"`
	ContentChanges []struct {
		Text string `json:"text"`
	} `json:"contentChanges"`
	Position toyPosition `json:"position"`
	Query    string      `json:"query"`
}

func toySync(params json.RawMessage) {
	var in toyParams
	if err := json.Unmarshal(params, &in); err != nil {
		return
	}
	text := in.TextDocument.Text
	if len(in.ContentChanges) > 0 {
		text = in.ContentChanges[0].Text
	}
	toyDocuments[in.TextDocument.URI] = text
}

// handleToy answers a request the toy index covers, and reports whether it
// did.
func handleToy(msg message) bool {
	var in toyParams
	if !*toyIndex || json.Unmarshal(msg.Params, &in) != nil {
		return false
	}
	occurrences := toyOccurrences()
	name := ""
	for _, one := range occurrences {
		at := one.location.Range
		if one.location.URI == in.TextDocument.URI && at.Start.Line == in.Position.Line &&
			at.Start.Character <= in.Position.Character &&
			in.Position.Character < at.End.Character {
			name = one.name
		}
	}

	switch msg.Method {
	case "textDocument/definition":
		respondJSON(msg.ID, toyLocations(occurrences, name, true))
	case "textDocument/references":
		if len(toyLocations(occurrences, name, true)) == 0 {
			name = ""
		}
		respondJSON(msg.ID, toyLocations(occurrences, name, false))
	case "textDocument/documentSymbol":
		symbols := []map[string]any{}
		for _, one := range occurrences {
			if one.body != nil && one.location.URI == in.TextDocument.URI {
				symbols = append(symbols, map[string]any{
					"name": one.name, "kind": 12, "range": one.body,
					"selectionRange": one.location.Range,
				})
			}
		}
		respondJSON(msg.ID, symbols)
	case "workspace/symbol":
		symbols := []map[string]any{}
		for _, one := range occurrences {
			if one.body != nil && strings.Contains(one.name, in.Query) {
				symbols = append(symbols, map[string]any{
					"name": one.name, "kind": 12, "location": one.location,
				})
			}
		}
		respondJSON(msg.ID, symbols)
	default:
		return false
	}
	return true
}

func toyLocations(occurrences []toyOccurrence, name string, definitions bool) []toyLocation {
	locations := []toyLocation{}
	for _, one := range occurrences {
		if name != "" && one.name == name && (one.body != nil) == definitions {
			locations = append(locations, one.location)
		}
	}
	return locations
}

func respondJSON(id json.RawMessage, result any) {
	encoded, err := json.Marshal(result)
	if err != nil {
		panic(fmt.Sprintf("fakelsp: encode toy answer: %v", err))
	}
	respond(id, string(encoded))
}
