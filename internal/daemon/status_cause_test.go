package daemon

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/claude"
	"github.com/temirlankasen/peerturn/internal/localipc"
)

// silentRelay accepts connections and never answers, as a relay host that
// drops packets looks from a laptop: the client waits for the whole budget.
func silentRelay(t *testing.T, d *Daemon) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan net.Conn, 64)
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			held <- c
		}
	}()
	t.Cleanup(func() {
		if closeErr := ln.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		for {
			select {
			case c := <-held:
				if closeErr := c.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			default:
				return
			}
		}
	})
	d.relay = relayAt(t, d, "https://"+ln.Addr().String(), &http.Client{})
}

// The owner's daemon reported store_unavailable for a day while its disk was
// fine: every sync waited its 20 s for a relay that never accepted the
// connection, and the first store call after the deadline failed. The loop
// must name the relay, and status must send the owner to the network.
func TestSilentRelaySyncIsReportedAsRelayTimeout(t *testing.T) {
	parallelDaemonTest(t)
	a, _ := pairedStores(t)
	a.state.Enrolled = true
	log := captureLog(a)
	silentRelay(t, a)
	a.syncBudget = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); a.loop(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	code := ""
	for code == "" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		a.mu.Lock()
		code = a.lastError
		a.mu.Unlock()
	}
	cancel()
	<-done
	if code != relayTimeout || a.failingSince == 0 {
		t.Fatalf("silent relay reported as %q since %d", code, a.failingSince)
	}
	if text := log.String(); !strings.Contains(text, "code=relay_timeout") || strings.Contains(text, "store_unavailable") {
		t.Fatalf("log misnames the relay outage:\n%s", text)
	}
	result, err := a.Dispatch(t.Context(), localipc.Request{Method: "status"})
	if err != nil {
		t.Fatal(err)
	}
	status, ok := result.(Status)
	if !ok {
		t.Fatalf("status %T", result)
	}
	warnings := strings.Join(status.Warnings, "\n")
	if !strings.Contains(warnings, "has not answered since") || !strings.Contains(warnings, "network") || strings.Contains(warnings, "disk") {
		t.Fatalf("status does not send the owner to the relay:\n%s", warnings)
	}
}

// A closed bound session cannot be fixed by binding the session the owner is
// in: the daemon refuses another session's helper, and unbinding revokes the
// links. The hint must say which case it is.
func TestBindingWarningSeparatesClosedSessionFromRestart(t *testing.T) {
	t.Parallel()
	now := int64(1_800_000_000)
	s := Status{Binding: "needs_rebind", OwnerInvitationHook: "unbound", CertificateExpiresAt: now + 300*86400}
	closed := strings.Join(statusWarnings(s, nil, now, statusFacts{HelperGone: true, HelperAbsentSince: now - 86400}), "\n")
	for _, want := range []string{"No helper of the bound Claude session has been connected since", "Resume that same session", "peerturn session unbind would revoke every link"} {
		if !strings.Contains(closed, want) {
			t.Fatalf("closed-session hint lacks %q:\n%s", want, closed)
		}
	}
	if strings.Contains(closed, "within seconds") {
		t.Fatalf("closed session promised to rebind by itself:\n%s", closed)
	}
	restart := strings.Join(statusWarnings(s, nil, now, statusFacts{}), "\n")
	if !strings.Contains(restart, "within seconds") || strings.Contains(restart, "Resume that same session") {
		t.Fatalf("restart hint:\n%s", restart)
	}
}

func TestRelayFailureWarningsNameTheRelay(t *testing.T) {
	t.Parallel()
	now := int64(1_800_000_000)
	for code, want := range map[string]string{relayTimeout: "The relay relay.example has not answered since", "transport_unavailable": "The relay relay.example cannot be reached since"} {
		s := Status{Binding: "native_claude", OwnerInvitationHook: "active", RelayURL: "https://relay.example", LastError: code, CertificateExpiresAt: now + 300*86400}
		got := strings.Join(statusWarnings(s, nil, now, statusFacts{FailingSince: now - 3600}), "\n")
		if !strings.Contains(got, want) || !strings.Contains(got, "last success never") || strings.Contains(got, "disk") {
			t.Fatalf("%s warning %q", code, got)
		}
	}
}

// A send runs maintenance first, which lifts a legacy fence; between two
// maintenance runs the fence still stops it, and the error names the fence,
// not a binding failure.
func TestSendToFencedLinkNamesTheFence(t *testing.T) {
	parallelDaemonTest(t)
	a, b := pairedStores(t)
	a.state.Peers[peerID(b.state.Chain)].SequenceBlocked = true
	a.lastMaintenance = unixNow()
	id := peerID(b.state.Chain)
	_, err := a.Dispatch(t.Context(), localipc.Request{Method: "send", Session: a.state.Label, Peer: id, Kind: "coauthor", Body: "after a fence"})
	public := localipc.PublicError(err)
	if public.Code != "sequence_blocked" || !public.Retryable || localipc.ExitCode(err) != 4 {
		t.Fatalf("fenced send failed with %q retryable=%t exit=%d: %v", public.Code, public.Retryable, localipc.ExitCode(err), err)
	}
	// Review С2-3: the refusal precedes reservation, so retrying it cannot
	// duplicate an accepted message.
	own, err := a.db.OutboundUnconfirmed(t.Context(), a.cert.Binding, b.cert.Binding, unixNow())
	if err != nil {
		t.Fatal(err)
	}
	if a.state.Reserved != nil || len(a.state.Pending) != 0 || a.state.Sequences[id] != 0 || own.Waiting != 0 {
		t.Fatal("a refused send left a reservation or custody behind")
	}
}

// Review С2-2: a sync budget used up by local work is not a relay outage. An
// already expired budget fails the first store call before any relay request.
func TestLocalStallIsNotReportedAsRelayTimeout(t *testing.T) {
	parallelDaemonTest(t)
	a, b := pairedStores(t)
	a.state.Enrolled = true
	p := a.state.Peers[peerID(b.state.Chain)]
	update, err := a.handshakePacket(p, handshake{Grant: p.Incoming, Floor: 1})
	if err != nil {
		t.Fatal(err)
	}
	p.Update = &update
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	// A relay request made after the budget ran out was not what used it up.
	if err = a.syncLinkUpdates(expired); err != nil {
		t.Fatal(err)
	}
	err = a.Sync(expired)
	if err == nil {
		t.Fatal("a sync with no budget left succeeded")
	}
	if code := a.syncFailureCode(err, true); code != "sync_timeout" {
		t.Fatalf("local stall reported as %q", code)
	}
}

// Review С2-4: absence is the helper's lease, timed from its last presence. A
// crashed helper leaves a binding whose lease ran out; a short reload on a
// long-running daemon is not a closed session.
func TestHelperAbsenceFollowsTheLease(t *testing.T) {
	parallelDaemonTest(t)
	a, _ := pairedStores(t)
	now := time.Now()
	a.started = now.Add(-24 * time.Hour).Unix()
	crashed, err := claude.NewBinding("11111111-1111-4111-8111-111111111111", "/tmp/crashed.sock", "2.1.306", "gateway", now.Add(-5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		binding *claude.Binding
		left    int64
		since   int64
	}{
		"crashed without close": {crashed, 0, now.Add(-5 * time.Minute).Unix()},
		"short reload":          {nil, now.Add(-5 * time.Second).Unix(), now.Add(-5 * time.Second).Unix()},
		"never since start":     {nil, 0, a.started},
	} {
		a.claudeBinding, a.helperLeftAt = test.binding, test.left
		if got := a.helperAbsentSince(now); got != test.since {
			t.Fatalf("%s: absent since %d, want %d", name, got, test.since)
		}
	}
	live, err := claude.NewBinding("11111111-1111-4111-8111-111111111111", "/tmp/live.sock", "2.1.306", "gateway", now)
	if err != nil {
		t.Fatal(err)
	}
	a.claudeBinding = live
	if got := a.helperAbsentSince(now); got != 0 {
		t.Fatalf("a helper with a live lease counted as absent since %d", got)
	}
}
