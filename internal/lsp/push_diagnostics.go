package lsp

import (
	"context"
	"fmt"
	"time"

	"go.lsp.dev/protocol"
)

// defaultPushDiagnosticsTimeout bounds how long Diagnostics waits, after
// syncing a file, for a push-mode server to publish that file's diagnostics.
// A server such as clojure-lsp lints one file well within a second once it
// is ready; the margin covers a cold cache without letting a server that
// never publishes for a file hold a tool call open indefinitely.
const defaultPushDiagnosticsTimeout = 10 * time.Second

// pushedDiagnostics is what a push-mode server last published for one file
// this attempt synced, and whether that publication describes the content
// the server was last sent.
//
// A server that pushes diagnostics answers no request: it publishes
// whenever it has finished looking at a document. So freshness is decided by
// ordering. syncCount counts the didOpen and didChange notifications sent
// for the file, and is raised before each one is written. publishedAtSync is
// the syncCount a publication arrived under. The two are equal exactly when
// the newest publication arrived after the newest notification was written,
// so a publication about older content never answers for newer content.
//
// When a server reports which document version it looked at, that is
// checked as well: a publication for any version but syncedVersion is
// dropped, which makes the answer exact.
//
// A server that leaves the version out, as clojure-lsp does, is trusted on
// ordering alone. That cannot tell a late publication about the previous
// content, one the server finishes after the new notification was written,
// from the answer about the new content, and nothing in such a publication
// could. Raising the count after the write instead would not close that
// gap, and would discard a genuine answer that arrives before the raise,
// leaving the caller to wait out the whole timeout.
//
// The first publication accepted is the answer. A server that publishes in
// stages for one content, such as syntax errors before analyzer results,
// has its first stage returned.
type pushedDiagnostics struct {
	syncCount       uint64
	syncedVersion   int32
	publishedAtSync uint64
	// items is replaced, never modified in place, so a caller may keep the
	// slice it was handed after the lock is released.
	items []protocol.Diagnostic
	// published closes when a publication for this file is accepted, and is
	// then replaced, waking every caller waiting for one.
	published chan struct{}
}

// receivesPushedDiagnostics reports whether this attempt's server delivers
// diagnostics by publishing them rather than answering for them. A server
// that never advertised pull diagnostics can only push.
//
// It is called only while p.mu is held.
func (p *serverProcess) receivesPushedDiagnostics() bool {
	return p.capabilities.DiagnosticProvider == nil
}

// pushSyncMark is what notePushSync replaced, so revertPushSync can undo a
// sync whose notification was never written.
type pushSyncMark struct {
	created       bool
	syncCount     uint64
	syncedVersion int32
}

// notePushSync records that a notification carrying version of path is
// about to be written, so that only a publication arriving after it counts
// as describing that content. See pushedDiagnostics.
//
// It is called only while p.mu is held, and only on a push-mode attempt.
func (p *serverProcess) notePushSync(path string, version int32) pushSyncMark {
	if p.pushed == nil {
		p.pushed = make(map[string]*pushedDiagnostics)
	}
	entry, ok := p.pushed[path]
	if !ok {
		entry = &pushedDiagnostics{published: make(chan struct{})}
		p.pushed[path] = entry
	}
	mark := pushSyncMark{
		created:       !ok,
		syncCount:     entry.syncCount,
		syncedVersion: entry.syncedVersion,
	}
	entry.syncCount++
	entry.syncedVersion = version
	return mark
}

// revertPushSync undoes notePushSync for a notification that failed. The
// server holds the content it held before, and the next sync of the same
// content sends nothing, so without this every later call would wait for a
// publication about content the server never received.
//
// A publication accepted since the mark leaves the entry as it is: it
// shows the server saw the content, and rolling back past it would leave
// publishedAtSync ahead of syncCount, which never compares fresh again.
//
// It is called only while p.mu is held, on the attempt that took mark.
func (p *serverProcess) revertPushSync(path string, mark pushSyncMark) {
	entry, ok := p.pushed[path]
	if !ok {
		return
	}
	if entry.publishedAtSync > mark.syncCount {
		return
	}
	if mark.created {
		delete(p.pushed, path)
		return
	}
	entry.syncCount = mark.syncCount
	entry.syncedVersion = mark.syncedVersion
}

// diagnosticsPublished keeps a publication from the server of attempt
// generation. It keeps only publications for files this attempt has synced:
// a server such as clojure-lsp lints the whole project after it starts, and
// diagnostics for a file nobody asked about would only hold memory. Such a
// file is synced before its diagnostics are read, and the server publishes
// again for it then.
func (p *serverProcess) diagnosticsPublished(
	generation int, params *protocol.PublishDiagnosticsParams,
) {
	path := filePathFromURI(params.URI)

	p.mu.Lock()
	defer p.mu.Unlock()

	if generation != p.generation {
		return
	}
	entry, ok := p.pushed[path]
	if !ok {
		return
	}
	if version, versioned := params.Version.Get(); versioned && version != entry.syncedVersion {
		return
	}
	entry.items = params.Diagnostics
	entry.publishedAtSync = entry.syncCount
	close(entry.published)
	entry.published = make(chan struct{})
}

// awaitPushedDiagnostics waits until the server has published diagnostics
// for path's content as last synced, and returns them. The file must have
// been synced on the current attempt first.
//
// A server that publishes in stages for one content has its first stage
// returned. See pushedDiagnostics.
//
// Every pass of the loop either returns or follows a publication for path,
// and timeout bounds the whole wait, so a server that publishes often
// cannot hold it open past timeout either.
func (p *serverProcess) awaitPushedDiagnostics(
	ctx context.Context, name, path string, timeout time.Duration,
) ([]protocol.Diagnostic, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		items, published, retired, err := p.pushedSnapshot(name, path)
		if err != nil {
			return nil, err
		}
		if published == nil {
			return items, nil
		}
		select {
		case <-published:
		case <-retired:
			return nil, fmt.Errorf(
				"language server %q restarted while this call was in flight", name)
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for diagnostics of %s: %w", path, ctx.Err())
		case <-timer.C:
			return nil, fmt.Errorf(
				"language server %q published no diagnostics for %s "+
					"within %s of receiving its content",
				name, path, timeout)
		}
	}
}

// pushedSnapshot reads path's publication state in one lock hold. When the
// newest publication describes the newest synced content it returns its
// items and a nil published channel. Otherwise it returns the channels that
// wake a waiter: the next publication, and the attempt's retirement.
func (p *serverProcess) pushedSnapshot(name, path string) (
	items []protocol.Diagnostic, published, retired <-chan struct{}, err error,
) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.status != StatusReady || p.retiring {
		return nil, nil, nil, fmt.Errorf(
			"language server %q restarted while this call was in flight", name)
	}
	// The caller synced path on some attempt. An attempt with no entry for
	// it is a replacement that began after that sync, and has not been told
	// about the file at all.
	entry, ok := p.pushed[path]
	if !ok {
		return nil, nil, nil, fmt.Errorf(
			"language server %q restarted while this call was in flight", name)
	}
	if entry.publishedAtSync == entry.syncCount {
		return entry.items, nil, nil, nil
	}
	return nil, entry.published, p.retiredCh, nil
}
