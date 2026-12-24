package lsp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/gustavofsantos/waythrough/internal/config"
)

// maxWorkspaceEntries bounds the directory entries one scan visits, and so
// its time and memory. A workspace past it fails with an error, because
// answering without the scan could answer from files that have changed.
const maxWorkspaceEntries = 1_000_000

// maxChangedFilesOpened bounds how many changed files one request sends whole.
// An agent's edits between two questions are a handful. A branch switch can
// change thousands, and those the server reads from disk at its own pace.
const maxChangedFilesOpened = 64

// fileStamp identifies a file's content as far as one stat can tell. The
// change time catches an edit of equal length whose tool then restored the
// modification time. Two such edits within one tick of the file system's
// clock, with a scan between them, still look the same: only reading every
// file on every request would tell them apart.
type fileStamp struct {
	sizeBytes           int64
	modifiedNanoseconds int64
	changedNanoseconds  int64
}

func stampOf(info fs.FileInfo) fileStamp {
	return fileStamp{
		sizeBytes: info.Size(), modifiedNanoseconds: info.ModTime().UnixNano(),
		changedNanoseconds: changeNanoseconds(info),
	}
}

// scanBeforeStart is scanWorkspace, stopped early by a shutdown.
func (p *serverProcess) scanBeforeStart(ctx context.Context) (map[string]fileStamp, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-p.stoppingCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return p.scanWorkspace(ctx, maxWorkspaceEntries)
}

// startScanned starts attempt generation's process, unless the scan before
// it failed.
func (p *serverProcess) startScanned(ctx context.Context, generation int, scanErr error) error {
	if scanErr != nil {
		return scanErr
	}
	return p.startProcess(ctx, generation)
}

// beginUse marks path as the subject of a request until endUse. Another
// request must not close the document meanwhile: this one could reach the
// server between the close and the reopening.
//
// It must come before the request takes the sync slot, so that whoever
// holds the slot sees every request that may have synced path already.
func (p *serverProcess) beginUse(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse == nil {
		p.inUse = make(map[string]int)
	}
	p.inUse[path]++
}

// endUse ends a beginUse. A nil p or an empty path is a request that failed
// before it began one.
func (p *serverProcess) endUse(path string) {
	if p == nil || path == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inUse[path]--
	if p.inUse[path] < 0 {
		panic("lsp: endUse without beginUse for " + path)
	}
	if p.inUse[path] == 0 {
		delete(p.inUse, path)
	}
}

// syncWorkspace tells the server which files changed on disk since it was
// last told, before a request reads its index. An agent edits files through
// its own tools, so nothing else would: a server given only the file in
// question goes on answering from the old content of every other file.
//
// The watched-files notification alone is not enough: a server may put off
// acting on it, as gopls does, and answer the next request from its old
// index. So the changed files also go out as documents, and path, the file
// the request is about, is sent again last even when it did not change,
// which makes gopls apply everything before it. An empty path is a request
// about no file.
//
// It compares stamps on every request instead of subscribing to filesystem
// events. Events arrive late, can be dropped, and run into per-user watch
// limits in containers, while a scan is complete when it returns.
//
// The scan costs one directory read per directory and one stat per matching
// file. It holds the attempt's sync slot throughout, so that a concurrent
// request waits for these notifications rather than overtake them.
func (p *serverProcess) syncWorkspace(ctx context.Context, path string) error {
	attempt, err := p.syncAttempt(p.root)
	if err != nil {
		return err
	}
	if err := acquireSyncSlot(ctx, attempt, p.root); err != nil {
		return err
	}
	defer func() { <-attempt.syncSlot }()

	current, err := p.scanWorkspace(ctx, maxWorkspaceEntries)
	if err != nil {
		return err
	}
	p.mu.Lock()
	previous := p.workspaceFiles
	p.mu.Unlock()
	events := workspaceEvents(previous, current)
	if len(events) == 0 {
		return nil
	}

	p.mu.Lock()
	p.revision++
	for _, event := range events {
		// Whether the server reads the new content is not known yet.
		delete(p.indexed, filePathFromURI(event.URI))
	}
	p.mu.Unlock()
	err = attempt.server.DidChangeWatchedFiles(ctx,
		&protocol.DidChangeWatchedFilesParams{Changes: events})
	if err != nil {
		return fmt.Errorf("didChangeWatchedFiles: %w", err)
	}
	mayOpen := len(events) <= maxChangedFilesOpened
	for _, event := range events {
		changed := filePathFromURI(event.URI)
		// The file in question stays open, and is sent last below.
		if changed == path {
			continue
		}
		if err := p.sendChangedFile(ctx, changed, attempt, mayOpen); err != nil {
			return err
		}
	}
	if path != "" {
		if err := p.resendFile(ctx, path, attempt); err != nil {
			return err
		}
	}

	// Recorded only after every notification went out, so a failed one is
	// sent again by the next request.
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.attemptIsCurrent(attempt) {
		return fmt.Errorf("language server restarted while syncing %s", p.root)
	}
	p.workspaceFiles = current
	return nil
}

// resendFile makes the next sync of an open path send it whole, and syncs
// it. Forgetting the content, but not the version, keeps versions rising.
//
// The caller holds the attempt's sync slot.
func (p *serverProcess) resendFile(
	ctx context.Context, path string, attempt serverAttempt,
) error {
	p.mu.Lock()
	if file, isOpen := p.openFiles[path]; isOpen && p.attemptIsCurrent(attempt) {
		file.resend = true
		p.openFiles[path] = file
	}
	p.mu.Unlock()
	return p.syncFileHoldingSlot(ctx, path, attempt)
}

// sendChangedFile sends a changed file's new content as a document when
// mayOpen is set, and otherwise only closes it if it was open, which hands
// it back to the server to read from disk.
//
// A document that was open is closed and opened again rather than changed.
// clojure-lsp applies an opened document at once, but puts off a change and
// waits for it only in requests about that same document. Those are also
// the requests a close would disturb, so a document in use is changed.
//
// The caller holds the attempt's sync slot.
// The caller holds the attempt's sync slot.
func (p *serverProcess) sendChangedFile(
	ctx context.Context, path string, attempt serverAttempt, mayOpen bool,
) error {
	p.mu.Lock()
	file, isOpen := p.openFiles[path]
	isOpen = isOpen && !file.closed
	isUsed := p.inUse[path] > 0
	p.mu.Unlock()
	// A root marker without a configured extension, such as go.mod, has no
	// language to open it as.
	_, hasLanguage := p.entry.Filetypes[filepath.Ext(path)]
	if isOpen && isUsed {
		if err := p.syncFileHoldingSlot(ctx, path, attempt); err == nil || ctx.Err() != nil {
			return err
		}
		// It can no longer be read, so closing it is all that is left.
	}
	if isOpen {
		if err := p.closeFile(ctx, path, attempt); err != nil {
			return err
		}
	}
	if !mayOpen || !hasLanguage {
		return nil
	}
	err := p.syncFileHoldingSlot(ctx, path, attempt)
	var unreadable refusedError
	if errors.As(err, &unreadable) && ctx.Err() == nil {
		// Deleted, or too large to send: the server has only its event.
		return nil
	}
	return err
}

// closeFile closes an open document.
//
// The caller holds the attempt's sync slot.
func (p *serverProcess) closeFile(
	ctx context.Context, path string, attempt serverAttempt,
) error {
	err := attempt.server.DidClose(ctx, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
	})
	if err != nil {
		return fmt.Errorf("didClose: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.attemptIsCurrent(attempt) {
		p.openFiles[path] = openFile{version: p.openFiles[path].version, closed: true}
	}
	return nil
}

// scanWorkspace stamps every file under the root that this server handles:
// those with a configured extension, and those named as a root marker, such
// as go.mod, since a server reads its project definition from them.
//
// It returns nothing for a root that is no project, such as a home
// directory an agent was started in, where a scan would read everything the
// user has.
func (p *serverProcess) scanWorkspace(
	ctx context.Context, entriesMax int,
) (map[string]fileStamp, error) {
	files := make(map[string]fileStamp)
	isProject, err := p.rootIsProject(ctx)
	if err != nil || !isProject {
		return files, err
	}

	entries := 0
	// The trailing separator makes the walk enter a root that is a symlink.
	err = filepath.WalkDir(p.root+string(filepath.Separator),
		func(path string, entry fs.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("stopped: %w", err)
			}
			entries++
			if entries > entriesMax {
				return fmt.Errorf("more than %d files and directories", entriesMax)
			}
			// What cannot be listed, or vanished during the walk, the
			// language server cannot read either.
			if walkErr != nil {
				return nil //nolint:nilerr // Explained above.
			}
			if entry.IsDir() {
				if entries > 1 && isSkippedDirectory(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() || !handlesFile(p.entry, entry.Name()) {
				return nil
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("stat %s: %w", path, err)
			}
			files[filepath.Clean(path)] = stampOf(info)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("scan %s for changed files: %w", p.root, err)
	}
	return files, nil
}

// rootIsProject reports whether the root lies in a checkout or holds one of
// the server's own root markers.
func (p *serverProcess) rootIsProject(ctx context.Context) (bool, error) {
	if p.checkout != "" {
		return true, nil
	}
	markerRoot, found, err := rootFromMarkers(ctx, p.root, p.entry.RootMarkers)
	return found && markerRoot == p.root, err
}

// isSkippedDirectory names directories that hold no source an agent edits:
// hidden ones, which are tool state such as .git and .venv, and
// node_modules, which can outweigh the rest of a workspace many times over.
func isSkippedDirectory(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules"
}

func handlesFile(entry config.LanguageServer, name string) bool {
	if _, ok := entry.Filetypes[filepath.Ext(name)]; ok {
		return true
	}
	for _, group := range entry.RootMarkers {
		if slices.Contains(group, name) {
			return true
		}
	}
	return false
}

// workspaceEvents lists what changed from previous to current, in path
// order so that one change always sends one notification.
func workspaceEvents(previous, current map[string]fileStamp) []protocol.FileEvent {
	var events []protocol.FileEvent
	add := func(path string, change protocol.FileChangeType) {
		events = append(events, protocol.FileEvent{URI: uri.File(path), Type: change})
	}
	for path, stamp := range current {
		before, existed := previous[path]
		switch {
		case !existed:
			add(path, protocol.FileChangeTypeCreated)
		case before != stamp:
			add(path, protocol.FileChangeTypeChanged)
		}
	}
	for path := range previous {
		if _, exists := current[path]; !exists {
			add(path, protocol.FileChangeTypeDeleted)
		}
	}
	slices.SortFunc(events, func(left, right protocol.FileEvent) int {
		return strings.Compare(string(left.URI), string(right.URI))
	})
	return events
}
