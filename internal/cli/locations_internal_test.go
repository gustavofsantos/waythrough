package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestSelectLocationsOrdersThenLimits(t *testing.T) {
	unordered := func() []sourceLocation {
		return []sourceLocation{
			{File: "b", Line: 1, Column: 1}, {File: "a", Line: 10, Column: 1},
			{File: "a", Line: 2, Column: 9}, {File: "a", Line: 2, Column: 3},
		}
	}
	got := selectLocations(unordered(), 2)
	if len(got) != 2 || got[0].Column != 3 || got[1].Column != 9 {
		t.Fatalf("got %+v, want the two on line 2 of a, in column order", got)
	}
	if got := selectLocations(unordered(), 0); len(got) != 4 {
		t.Fatalf("limit 0 kept %d locations, want all 4", len(got))
	}
}

// What is missing from the results must reach the reader without entering
// the results.
func TestWriteLocationsTextKeepsNotesOffStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	locations := []sourceLocation{{File: "/w/a.x", Line: 1, Column: 2, Text: "one"}}
	if err := writeLocationsText(&stdout, &stderr, locations, 7, "/w"); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "a.x:1:2: one\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "1 of 7") {
		t.Fatalf("stderr = %q, want the omitted results counted", stderr.String())
	}

	stdout.Reset()
	if err := writeLocationsJSON(&stdout, nil, 0); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "{\"locations\":[],\"total\":0}\n" {
		t.Fatalf("empty JSON = %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	locations[0].Text = `say "a, b"`
	if err := writeLocationsCSV(&stdout, &stderr, locations, 7); err != nil {
		t.Fatal(err)
	}
	if want := "file,line,column,text\n/w/a.x,1,2,\"say \"\"a, b\"\"\"\n"; stdout.String() != want {
		t.Fatalf("CSV = %q, want %q", stdout.String(), want)
	}
	if !strings.Contains(stderr.String(), "1 of 7") {
		t.Fatalf("stderr = %q, want the omitted results counted", stderr.String())
	}
}

func TestAddSourceTextLeavesAnUnreadableFileBare(t *testing.T) {
	locations := []sourceLocation{{File: "/absent/file", Line: 1, Column: 1}}
	if err := addSourceText(context.Background(), locations); err != nil {
		t.Fatal(err)
	}
	if locations[0].Text != "" {
		t.Fatalf("text = %q, want none", locations[0].Text)
	}
}

func TestAddSourceTextReportsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := addSourceText(ctx, []sourceLocation{{File: "/absent", Line: 1}}); err == nil {
		t.Fatal("a cancelled read succeeded, want an error")
	}
}

func TestExcerptBoundsALongLine(t *testing.T) {
	if got := len([]rune(excerpt(strings.Repeat("é", 1<<20)))); got != sourceTextRunesMax {
		t.Fatalf("excerpt has %d characters, want %d", got, sourceTextRunesMax)
	}
}
