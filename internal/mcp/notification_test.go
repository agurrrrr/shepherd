package mcp

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

// JSON-RPC forbids answering a notification. agy drops the server's tools when
// it gets an error reply to notifications/initialized.
func TestNotificationsGetNoReply(t *testing.T) {
	var out bytes.Buffer
	s := &Server{
		reader: bufio.NewReader(strings.NewReader(
			`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}` + "\n" +
				`{"jsonrpc":"2.0","id":1,"method":"nope"}` + "\n")),
		writer: &out,
	}
	if err := s.Run(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"id":1`) {
		t.Errorf("replies = %q, want only the one for id 1", lines)
	}
}
