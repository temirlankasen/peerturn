package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/localipc"
)

// Fourth review of SLF-6621, blocking 1: peer_inbox returned a tool error for
// a page with held input. The page is the first text block, unchanged; a
// second block explains held input; only the no-wake message is acknowledged.
func TestMCPInboxReturnsAMixedPageAndExplainsHeldInput(t *testing.T) {
	inform := strings.Repeat("c", 32)
	page := `{"messages":[` +
		`{"message_id":"` + strings.Repeat("a", 32) + `","peer":"p","body_utf8":"runs","routing":"live","state":"pending","stage":"receiver_stored"},` +
		`{"message_id":"` + strings.Repeat("b", 32) + `","peer":"p","body_utf8":"waits","routing":"held","state":"pending","stage":"receiver_stored"},` +
		`{"message_id":"` + inform + `","peer":"p","body_utf8":"notice","routing":"inbox_no_wake","state":"pending","stage":"receiver_stored"}]}`
	caller := &mixedInboxCaller{page: page}
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"peer_inbox","arguments":{}}}` + "\n"
	var out strings.Builder
	if err := Serve(t.Context(), strings.NewReader(input), &out, Options{Session: "chosen", Caller: caller}); err != nil {
		t.Fatal(err)
	}
	var last struct {
		Result struct {
			Content []struct{ Text string } `json:"content"`
			IsError bool                    `json:"isError"`
		} `json:"result"`
	}
	lines := bufio.NewScanner(strings.NewReader(out.String()))
	for lines.Scan() {
		if err := json.Unmarshal(lines.Bytes(), &last); err != nil {
			t.Fatal(err)
		}
	}
	content := last.Result.Content
	if last.Result.IsError || len(content) != 2 || content[0].Text != page {
		t.Fatalf("tool result: %+v", last.Result)
	}
	if !strings.Contains(content[1].Text, `1 message(s) above have routing "held"`) {
		t.Fatalf("held input not explained: %q", content[1].Text)
	}
	if len(caller.acked) != 1 || caller.acked[0] != inform {
		t.Fatalf("acknowledged %v, want only the no-wake message", caller.acked)
	}
}

type mixedInboxCaller struct {
	page  string
	acked []string
}

func (c *mixedInboxCaller) Call(_ context.Context, r localipc.Request) (json.RawMessage, error) {
	switch r.Method {
	case "hello":
		return json.RawMessage(`{"capability":"bound-token"}`), nil
	case "inbox":
		return json.RawMessage(c.page), nil
	case "inbox.delivered":
		c.acked = append(c.acked, r.MessageID)
	}
	return json.RawMessage(`{"delivered":true}`), nil
}
