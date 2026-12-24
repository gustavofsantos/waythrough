package cli

import (
	"strings"
	"testing"

	"github.com/gustavofsantos/waythrough/internal/config"
)

// An agent copies the example, so it must be a valid file, and must show
// every field, including any added later.
func TestConfigReferenceExampleIsValidAndComplete(t *testing.T) {
	_, rest, found := strings.Cut(configReference, "\nlanguage_servers:\n")
	if !found {
		t.Fatal("the reference has no example")
	}
	example, _, found := strings.Cut(rest, "\n\n")
	if !found {
		t.Fatal("the example does not end")
	}
	cfg, err := config.Parse([]byte("language_servers:\n"+example), "example")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	for _, field := range config.EntryFields() {
		if !strings.Contains(example, " "+field+":") {
			t.Errorf("the example does not show %s", field)
		}
	}
}
