package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/temirlankasen/peerturn/internal/daemon"
	"github.com/temirlankasen/peerturn/internal/localipc"
)

// Fourth review of SLF-6621, blocking 1: a field the daemon added for held
// input made the strict page check refuse the whole page. A page with live,
// held and no-wake input, built from the daemon's own type, prints in full,
// acknowledges only the no-wake message and explains held input on stderr.
func TestCLIInboxPrintsAMixedPageAndExplainsHeldInput(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir, err := daemon.DefaultRuntimeDir()
	if err != nil {
		t.Fatal(err)
	}
	server, err := localipc.Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	live, held, inform := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	page := daemon.InboxPage{Messages: []daemon.InboxMessage{
		{MessageID: live, Peer: "peer", BodyUTF8: "runs", Routing: "live", State: "pending", Stage: "receiver_stored"},
		{MessageID: held, Peer: "peer", BodyUTF8: "waits", Routing: "held", State: "pending", Stage: "receiver_stored"},
		{MessageID: inform, Peer: "peer", BodyUTF8: "notice", Routing: "inbox_no_wake", State: "pending", Stage: "receiver_stored"},
	}}
	var mu sync.Mutex
	var acked []string
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(ctx, func(_ context.Context, r localipc.Request) (any, error) {
			if r.Method == "inbox.delivered" {
				mu.Lock()
				defer mu.Unlock()
				acked = append(acked, r.MessageID)
				return map[string]bool{"delivered": true}, nil
			}
			return page, nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		if serveErr := <-done; serveErr != nil {
			t.Error(serveErr)
		}
		if closeErr := server.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	var stdout, stderr bytes.Buffer
	if code := runInput([]string{"inbox", "--session", "chosen"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("code %d, stderr %s", code, stderr.String())
	}
	var printed daemon.InboxPage
	if err = json.Unmarshal(stdout.Bytes(), &printed); err != nil || len(printed.Messages) != 3 || strings.Count(stdout.String(), "\n") != 1 {
		t.Fatalf("stdout is not the whole page: %q %v", stdout.String(), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(acked) != 1 || acked[0] != inform {
		t.Fatalf("acknowledged %v, want only the no-wake message", acked)
	}
	if !strings.Contains(stderr.String(), `1 message(s) above have routing "held"`) || !strings.Contains(stderr.String(), "no turn has started") {
		t.Fatalf("held input not explained: %q", stderr.String())
	}
}
