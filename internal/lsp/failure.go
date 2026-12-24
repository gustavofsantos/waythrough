package lsp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/protocol"
)

const (
	// stderrTailBytesMax bounds what an attempt keeps of its server's
	// stderr to explain a failure. The last lines are the ones that do.
	stderrTailBytesMax = 2048
	// stderrDrainMax bounds the wait for stderr to close after the process
	// exits. A child it left behind can hold the stream open for ever.
	stderrDrainMax = 2 * time.Second
	// refusedHandshakeGrace is how long a server that failed its handshake
	// may take to exit before it is killed.
	refusedHandshakeGrace = time.Second
	// serverMessagesMax and serverMessageBytesMax bound the warnings and
	// errors kept from one attempt. The first ones say what went wrong at
	// startup, so later ones are dropped rather than replace them.
	serverMessagesMax     = 8
	serverMessageBytesMax = 512
)

// stderrTail keeps the last stderrTailBytesMax bytes written to it.
type stderrTail struct {
	mu   sync.Mutex
	tail []byte
}

func (s *stderrTail) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := data[max(0, len(data)-stderrTailBytesMax):]
	s.tail = append(s.tail, kept...)
	if excess := len(s.tail) - stderrTailBytesMax; excess > 0 {
		s.tail = slices.Delete(s.tail, 0, excess)
	}
	return len(data), nil
}

func (s *stderrTail) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(s.tail), ""))
}

// recordFailure keeps why attempt generation ended: the error that ended
// it, how its process exited, and the last thing it wrote to stderr. An
// agent repairing a configuration sees only the error of its own call, so
// the cause has to travel there rather than stay in a debug log.
func (p *serverProcess) recordFailure(generation int, cause, exit error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation {
		return
	}
	var parts []string
	if cause != nil {
		parts = append(parts, truncateForLog(cause.Error()))
	}
	if p.cmd != nil {
		outcome := "exit status 0"
		if exit != nil {
			outcome = exit.Error()
		}
		parts = append(parts, fmt.Sprintf("%s ended with %s", p.entry.Command, outcome))
	}
	if text := p.stderrTail.String(); text != "" {
		parts = append(parts, "its last stderr output: "+text)
	}
	p.lastFailure = strings.Join(parts, "; ")
}

// awaitExit waits for attempt generation's process to exit and records why
// it did. handshakeErr is nil when the handshake succeeded.
//
// A server that refuses the handshake can go on running, and would then
// stay starting for ever, so it is stopped after a moment. The moment lets
// one that is already exiting report its own exit status.
func (p *serverProcess) awaitExit(generation int, handshakeErr error) {
	if handshakeErr == nil {
		exit := p.wait()
		p.leaveReady(generation)
		p.recordFailure(generation, nil, exit)
		return
	}

	p.mu.Lock()
	cmd := p.cmd
	p.mu.Unlock()
	kill := time.AfterFunc(refusedHandshakeGrace, func() {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	exit := p.wait()
	if !kill.Stop() {
		exit = errors.New("a kill, because it kept running without a handshake")
	}
	p.recordFailure(generation, handshakeErr, exit)
}

// leaveReady stops an attempt whose process has exited from counting as
// ready, so that a request waits for the next attempt.
func (p *serverProcess) leaveReady(generation int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation == p.generation && p.status == StatusReady {
		p.status = StatusStarting
		p.readyAt = time.Time{}
		p.readyCh = make(chan struct{})
	}
}

// clearFailure forgets an exit that a restart asked for, which explains
// nothing about the attempt that follows it.
func (p *serverProcess) clearFailure() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastFailure = ""
}

// failureSuffix is the last attempt's failure, ready to append to an error,
// and is empty when no attempt has failed.
func (p *serverProcess) failureSuffix() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastFailure == "" {
		return ""
	}
	return ": " + p.lastFailure
}

// messageShown keeps a warning or an error a server asks its user to see. A
// server reports a setting it rejects this way, and goes on running.
func (p *serverProcess) messageShown(
	generation int, kind protocol.MessageType, message string,
) {
	if kind != protocol.MessageTypeError && kind != protocol.MessageTypeWarning {
		return
	}
	message = truncateText(strings.ToValidUTF8(message, ""), serverMessageBytesMax)
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation || len(p.messages) >= serverMessagesMax ||
		slices.Contains(p.messages, message) {
		return
	}
	p.messages = append(p.messages, message)
}

// ShowMessage keeps what the server wants its user to know.
func (c *client) ShowMessage(_ context.Context, params *protocol.ShowMessageParams) error {
	c.proc.messageShown(c.generation, params.Type, params.Message)
	return nil
}

// ShowMessageRequest keeps the message and chooses none of its actions,
// since nobody is there to choose. Answering is better than an error, which
// a server need not expect.
func (c *client) ShowMessageRequest(
	_ context.Context, params *protocol.ShowMessageRequestParams,
) (*protocol.MessageActionItem, error) {
	c.proc.messageShown(c.generation, params.Type, params.Message)
	return nil, nil //nolint:nilnil // LSP answers null when no action is chosen.
}

// Probe starts the server that name configures for file, waits until it can
// answer, and sends it file. It returns that server's state, with the
// messages it showed, even when it also returns an error.
func (m *Manager) Probe(ctx context.Context, name, file string) (InstanceStats, error) {
	proc, path, err := m.prepare(ctx, name, file)
	if proc == nil {
		return InstanceStats{Name: name}, err
	}
	defer proc.endUse(path)
	return m.instanceStats(proc, time.Now()), err
}
