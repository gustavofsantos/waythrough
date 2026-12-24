package lsp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

func TestStderrTailKeepsTheEnd(t *testing.T) {
	tail := &stderrTail{}
	for index := range 1000 {
		if _, err := fmt.Fprintf(tail, "line %d\n", index); err != nil {
			t.Fatal(err)
		}
	}
	text := tail.String()
	if len(text) > stderrTailBytesMax || !strings.HasSuffix(text, "line 999") {
		t.Fatalf("kept %d bytes ending %q", len(text), text[len(text)-20:])
	}
}

// A server decides how much it says, so what is kept must be bounded, and a
// retired attempt must not speak for its replacement.
func TestServerMessagesAreBounded(t *testing.T) {
	proc := &serverProcess{generation: 2}
	current, retired := &client{proc: proc, generation: 2}, &client{proc: proc, generation: 1}
	show := func(from *client, kind protocol.MessageType, message string) {
		if err := from.ShowMessage(context.Background(),
			&protocol.ShowMessageParams{Type: kind, Message: message}); err != nil {
			t.Fatal(err)
		}
	}
	show(retired, protocol.MessageTypeError, "retired")
	show(current, protocol.MessageTypeInfo, "information")
	show(current, protocol.MessageTypeError, strings.Repeat("x", 10_000))
	for index := range 100 {
		show(current, protocol.MessageTypeWarning, fmt.Sprintf("warning %d", index/2))
	}
	if len(proc.messages) != serverMessagesMax || proc.messages[2] != "warning 1" {
		t.Fatalf("messages = %q", proc.messages)
	}
	// Truncation adds a short marker past the bound.
	if len(proc.messages[0]) > serverMessageBytesMax+32 {
		t.Fatalf("a message kept %d bytes", len(proc.messages[0]))
	}
}
