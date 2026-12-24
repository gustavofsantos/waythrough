package lsp

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/gustavofsantos/waythrough/internal/config"
)

// An analysis asks many questions, so an edit between two of them mixes two
// states of the code, whether or not the server was told of the edit yet.
func TestChangedSinceSeesEdits(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.fake")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one")
	process := newServerProcess(config.LanguageServer{
		Filetypes: map[string]string{".fake": "fake"},
	}, root, root, slog.New(slog.DiscardHandler))
	process.generation, process.status = 1, StatusReady
	process.server = &recordingSyncServer{}
	process.syncSlot = make(chan struct{}, 1)
	files, err := process.scanWorkspace(context.Background(), maxWorkspaceEntries)
	if err != nil {
		t.Fatal(err)
	}
	process.workspaceFiles = files

	expect := func(index *symbolIndex, want bool) {
		t.Helper()
		changed, err := index.changedSince(context.Background())
		if err != nil || changed != want {
			t.Fatalf("changedSince = %v, %v; want %v", changed, err, want)
		}
	}
	index, err := newSymbolIndex(process)
	if err != nil {
		t.Fatal(err)
	}
	expect(index, false)
	process.markIndexed(path, index.attempt)
	write("two words")
	expect(index, true)
	if err := process.syncWorkspace(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	expect(index, true)
	if process.isIndexed(path, index.attempt) {
		t.Fatal("a changed file still counts as indexed")
	}
}
