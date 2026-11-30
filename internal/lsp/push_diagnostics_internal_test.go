package lsp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/gustavofsantos/waythrough/internal/config"
)

// failingDidChangeServer accepts didOpen and fails every didChange, the way
// a write to a stream that broke between two syncs would.
type failingDidChangeServer struct {
	protocol.Server
}

func (failingDidChangeServer) DidOpen(
	context.Context, *protocol.DidOpenTextDocumentParams,
) error {
	return nil
}

func (failingDidChangeServer) DidChange(
	context.Context, *protocol.DidChangeTextDocumentParams,
) error {
	return errors.New("stream closed")
}

// A failed didChange leaves the server holding the content it held before.
// Once the file on disk is back to that content, a sync sends nothing, so
// the diagnostics published for it must still count as current; otherwise
// every later call waits out the whole timeout for a publication that will
// never come.
func TestFailedPushSyncKeepsEarlierPublicationCurrent(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.fake")
	writeContent := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeContent("first()")

	proc := &serverProcess{
		entry:      config.LanguageServer{Filetypes: map[string]string{".fake": "fake"}},
		generation: 1,
		server:     failingDidChangeServer{},
		status:     StatusReady,
		retiredCh:  make(chan struct{}),
		syncSlot:   make(chan struct{}, 1),
	}
	ctx := context.Background()

	if err := proc.syncFile(ctx, path); err != nil {
		t.Fatalf("didOpen sync: %v", err)
	}
	published := &protocol.PublishDiagnosticsParams{
		URI:         uri.File(path),
		Diagnostics: []protocol.Diagnostic{{Message: protocol.String("about first()")}},
	}
	published.Version.Set(1)
	proc.diagnosticsPublished(1, published)

	writeContent("second()")
	if err := proc.syncFile(ctx, path); err == nil {
		t.Fatal("didChange sync succeeded against a server that fails every didChange")
	}

	writeContent("first()")
	if err := proc.syncFile(ctx, path); err != nil {
		t.Fatalf("sync of content the server already holds: %v", err)
	}
	items, err := proc.awaitPushedDiagnostics(ctx, "fake", path, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("diagnostics for the content the server holds: %v", err)
	}
	if len(items) != 1 || textFromTooltip(items[0].Message) != "about first()" {
		t.Fatalf("diagnostics = %+v, want the one published about first()", items)
	}
}
