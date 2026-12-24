package lsp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"

	"github.com/gustavofsantos/waythrough/internal/config"
)

func (s *recordingSyncServer) DidChangeWatchedFiles(
	_ context.Context, params *protocol.DidChangeWatchedFilesParams,
) error {
	for _, event := range params.Changes {
		s.record(fmt.Sprintf("watched %d %s",
			event.Type, filepath.Base(filePathFromURI(event.URI))))
	}
	return nil
}

func (s *recordingSyncServer) DidClose(
	_ context.Context, params *protocol.DidCloseTextDocumentParams,
) error {
	s.record("didClose " + filepath.Base(filePathFromURI(params.TextDocument.URI)))
	return nil
}

func writeWorkspaceFile(t *testing.T, root, name, content string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// workspaceProcess is a ready server at a project root, which was told
// about every file already there.
func workspaceProcess(t *testing.T, root string) (*serverProcess, *recordingSyncServer) {
	t.Helper()
	server := &recordingSyncServer{}
	proc := readyProcessFor(server)
	proc.root = root
	proc.entry.RootMarkers = config.RootMarkers{{"project.mod"}}
	files, err := proc.scanBeforeStart(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	proc.workspaceFiles = files
	return proc, server
}

// The agent edits files no request named. Each must reach the server once,
// open documents as documents, and files the server does not handle never.
func TestSyncWorkspaceReportsEveryChangeOnce(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "project.mod", "one")
	open := writeWorkspaceFile(t, root, "open.fake", "one")
	openDeleted := writeWorkspaceFile(t, root, "gone.fake", "one")
	closed := writeWorkspaceFile(t, root, "closed.fake", "one")
	proc, server := workspaceProcess(t, root)
	for _, path := range []string{open, openDeleted} {
		if err := proc.syncFile(context.Background(), path); err != nil {
			t.Fatal(err)
		}
	}
	server.notifications = nil

	writeWorkspaceFile(t, root, "project.mod", "changed")
	writeWorkspaceFile(t, root, "open.fake", "changed")
	writeWorkspaceFile(t, root, "closed.fake", "changed")
	writeWorkspaceFile(t, root, "sub/new.fake", "new")
	writeWorkspaceFile(t, root, "notes.txt", "ignored")
	writeWorkspaceFile(t, root, ".hidden/a.fake", "ignored")
	writeWorkspaceFile(t, root, "node_modules/a.fake", "ignored")
	if err := os.Remove(openDeleted); err != nil {
		t.Fatal(err)
	}

	// The second call finds nothing new and must send nothing.
	for range 2 {
		if err := proc.syncWorkspace(context.Background(), closed); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"watched 2 closed.fake", "watched 3 gone.fake", "watched 2 open.fake",
		"watched 2 project.mod", "watched 1 new.fake",
		"didClose gone.fake", "didClose open.fake", "didOpen v2 changed", "didOpen v1 new",
		// The file in question goes last.
		"didOpen v1 changed",
	}
	if !slices.Equal(server.notifications, want) {
		t.Fatalf("got notifications\n%q\nwant\n%q", server.notifications, want)
	}
}

func TestScanWorkspaceBounds(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.fake", "a")

	proc, _ := workspaceProcess(t, root)
	files, err := proc.scanWorkspace(context.Background(), 10)
	if err != nil || len(files) != 0 {
		t.Fatalf("a root that is no project gave %v, error %v; want no files", files, err)
	}

	writeWorkspaceFile(t, root, "project.mod", "")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	proc.root = link
	files, err = proc.scanWorkspace(context.Background(), 3)
	if _, found := files[filepath.Join(link, "a.fake")]; err != nil || !found {
		t.Fatalf("a symlinked root gave %v, error %v; want a.fake", files, err)
	}

	_, err = proc.scanWorkspace(context.Background(), 2)
	if err == nil || !strings.Contains(err.Error(), "more than 2") {
		t.Fatalf("error = %v, want the entry limit", err)
	}
}

// A branch switch changes too many files to send whole. The server is still
// told about each one, and the resent file still orders the request after.
func TestSyncWorkspaceOpensNoFileInALargeChange(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "project.mod", "")
	asked := writeWorkspaceFile(t, root, "asked.fake", "asked")
	proc, server := workspaceProcess(t, root)
	for index := range maxChangedFilesOpened + 1 {
		writeWorkspaceFile(t, root, fmt.Sprintf("f%d.fake", index), "new")
	}
	if err := proc.syncWorkspace(context.Background(), asked); err != nil {
		t.Fatal(err)
	}
	if got, want := len(server.notifications), maxChangedFilesOpened+2; got != want {
		t.Fatalf("got %d notifications, want %d", got, want)
	}
	if last := server.notifications[len(server.notifications)-1]; last != "didOpen v1 asked" {
		t.Fatalf("last notification = %q, want the file in question", last)
	}
}

// Closing a document under a request that is still running would leave that
// request asking about a file the server no longer holds.
func TestSyncWorkspaceKeepsADocumentInUseOpen(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "project.mod", "")
	asked := writeWorkspaceFile(t, root, "asked.fake", "asked")
	used := writeWorkspaceFile(t, root, "used.fake", "one")
	proc, server := workspaceProcess(t, root)
	if err := proc.syncFile(context.Background(), used); err != nil {
		t.Fatal(err)
	}
	proc.beginUse(used)
	writeWorkspaceFile(t, root, "used.fake", "changed")
	if err := proc.syncWorkspace(context.Background(), asked); err != nil {
		t.Fatal(err)
	}
	proc.endUse(used)

	want := []string{
		"didOpen v1 one", "watched 2 used.fake", "didChange v2 changed", "didOpen v1 asked",
	}
	if !slices.Equal(server.notifications, want) {
		t.Fatalf("got notifications\n%q\nwant\n%q", server.notifications, want)
	}
	if len(proc.inUse) != 0 {
		t.Fatalf("files still in use: %v", proc.inUse)
	}
}

// A server that stopped reading blocks the write of its own shutdown
// request, and whoever sends it must still go on to kill it.
func TestSayGoodbyeOutlastsAServerThatStoppedReading(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	returned := make(chan struct{})
	go func() {
		sayGoodbye(ctx, deafServer{release: release})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("sayGoodbye waited for a write that never ends")
	}
}

type deafServer struct {
	protocol.Server
	release <-chan struct{}
}

func (s deafServer) Shutdown(context.Context) error { <-s.release; return nil }
func (s deafServer) Exit(context.Context) error     { return nil }

// Tools such as rsync set the modification time of what they write, so an
// edit of equal length can leave both it and the size as they were.
func TestScanNoticesAnEditThatKeepsSizeAndModificationTime(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "project.mod", "")
	path := writeWorkspaceFile(t, root, "main.fake", "one")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	proc, _ := workspaceProcess(t, root)
	// Longer than one tick of the file system's clock.
	time.Sleep(20 * time.Millisecond)
	writeWorkspaceFile(t, root, "main.fake", "two")
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	current, err := proc.scanBeforeStart(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if events := workspaceEvents(proc.workspaceFiles, current); len(events) != 1 {
		t.Fatalf("got %d events, want the edit", len(events))
	}
}
