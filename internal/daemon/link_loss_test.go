package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/relayclient"
)

// stubRelay stores every posted packet in order, or refuses it with status,
// so a test carries stored packets to the peer exactly as its mailbox would.
type stubRelay struct {
	mu      sync.Mutex
	status  int
	posts   int
	packets []protocol.EncryptedPacket
}

func newStubRelay(t *testing.T, d *Daemon, status int) *stubRelay {
	t.Helper()
	r := &stubRelay{status: status}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/messages") {
			if _, err := io.WriteString(w, `{"messages":[]}`); err != nil {
				t.Error(err)
			}
			return
		}
		if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/messages") {
			w.WriteHeader(http.StatusNotFound)
			if _, err := io.WriteString(w, `{"error":"not_found"}`); err != nil {
				t.Error(err)
			}
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.posts++
		if r.status != http.StatusOK {
			w.WriteHeader(r.status)
			if _, err := io.WriteString(w, `{"error":"forbidden"}`); err != nil {
				t.Error(err)
			}
			return
		}
		var packet protocol.EncryptedPacket
		body, err := io.ReadAll(req.Body)
		if err == nil {
			err = codec.Decode(body, protocol.MaxPacket, &packet)
		}
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.packets = append(r.packets, packet)
		receipt := relayclient.Receipt{Stage: "relay_stored", Mailbox: packet.Header.DstMailbox, MessageID: packet.Header.MessageID, Seq: int64(len(r.packets))}
		if err = json.NewEncoder(w).Encode(receipt); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	d.relay = relayAt(t, d, server.URL, server.Client())
	return r
}

func (r *stubRelay) stored() []protocol.EncryptedPacket {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.EncryptedPacket(nil), r.packets...)
}

func relayAt(t *testing.T, d *Daemon, url string, client *http.Client) *relayclient.Client {
	t.Helper()
	relay, err := relayclient.New(relayclient.Options{URL: url, Key: routePrivate(d.state.RoutingSeed), HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	return relay
}

// refusedRelay is a relay that drops every connection at once, like a laptop
// between sleep and network. It keeps its port, so no other listener can
// take the address and answer instead.
func refusedRelay(t *testing.T, d *Daemon) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			if closeErr := c.Close(); closeErr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		if closeErr := ln.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	d.relay = relayAt(t, d, "https://"+ln.Addr().String(), &http.Client{})
}

func captureLog(d *Daemon) *bytes.Buffer {
	var buf bytes.Buffer
	d.log = slog.New(slog.NewTextHandler(&buf, nil))
	return &buf
}

// lostBeforePeer leaves a with an own sequence that expired undelivered and b
// holding a's next message parked behind it: the peer that was away waits
// for the loss announcement.
func lostBeforePeer(t *testing.T) (*Daemon, *Daemon, *peerState) {
	t.Helper()
	a, b := pairedStores(t)
	aid := peerID(b.state.Chain)
	a.lossGrace = 0
	a.state.Enrolled = true
	_, expires := expiringPacket(t, a, b, "lost while the peer was away")
	p := a.state.Peers[aid]
	next, err := a.makePacket(aid, p, protocol.Coauthor, "after loss", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(expires)
	if err = b.receive(t.Context(), next.Packet, 1); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, b); len(got) != 0 {
		t.Fatalf("message past the gap admitted before the floor: %v", got)
	}
	return a, b, p
}

// The owner's log showed the same floor announced hundreds of times while the
// relay was unreachable: each quick connection failure was taken for a relay
// refusal, the built update was dropped, and the next maintenance announced
// again. The update must survive the outage and lift the peer's block at the
// first relay contact, without waiting for another maintenance run.
func TestLostSequenceUpdateSurvivesRelayOutage(t *testing.T) {
	parallelDaemonTest(t)
	a, b, p := lostBeforePeer(t)
	log := captureLog(a)
	refusedRelay(t, a)
	for range 5 {
		a.lastMaintenance = 0
		if code := safeCode(a.Sync(t.Context())); code != "transport_unavailable" {
			t.Fatalf("outage sync code %q", code)
		}
	}
	if n := strings.Count(log.String(), "lost sequences announced"); n != 1 {
		t.Fatalf("one loss announced %d times over five outage syncs", n)
	}
	if p.Update == nil {
		t.Fatal("a connection failure discarded the built loss update")
	}
	relay := newStubRelay(t, a, http.StatusOK)
	a.lastMaintenance = unixNow()
	if err := a.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.Update != nil || p.UpdatedAt == 0 {
		t.Fatal("the kept update did not reach the relay")
	}
	for i, packet := range relay.stored() {
		if err := b.receive(t.Context(), packet, uint64(i)+2); err != nil {
			t.Fatal(err)
		}
	}
	if got := inboxBodies(t, b); len(got) != 1 || got[0] != "after loss" {
		t.Fatalf("the peer's sequence block was not lifted: %v", got)
	}
}

// A relay that refuses the update keeps the floor unannounced; rebuilding it
// every minute only fills the log and the relay. Repeats wait an hour.
func TestRefusedLossAnnouncementIsBounded(t *testing.T) {
	parallelDaemonTest(t)
	a, _, _ := lostBeforePeer(t)
	log := captureLog(a)
	relay := newStubRelay(t, a, http.StatusForbidden)
	for range 4 {
		a.lastMaintenance = 0
		// A refused update is dropped, not a failed sync: mail still flows.
		if err := a.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(log.String(), "lost sequences announced"); n != 1 {
		t.Fatalf("a refused floor was announced %d times in four minutes", n)
	}
	if relay.posts == 0 {
		t.Fatal("the update never reached the relay")
	}
}

// A legacy sequence fence on one link is not a session binding problem; the
// status must not send the owner to rebind a session that is bound.
func TestSequenceFenceIsNotReportedAsRebind(t *testing.T) {
	parallelDaemonTest(t)
	a, b := pairedStores(t)
	a.state.Peers[peerID(b.state.Chain)].SequenceBlocked = true
	result, err := a.Dispatch(t.Context(), localipc.Request{Method: "status"})
	if err != nil {
		t.Fatal(err)
	}
	status, ok := result.(Status)
	if !ok {
		t.Fatalf("status %T", result)
	}
	if status.State == "needs_rebind" || strings.Contains(strings.Join(status.Warnings, "\n"), "session bind") {
		t.Fatalf("a fenced link reported as a binding problem: %s %v", status.State, status.Warnings)
	}
}

// Review С2-1: the relay deduplicates a packet it stored before checking its
// expiry, so retrying a kept update whose first answer was lost returns the
// original 200 even when the peer can no longer fetch it. Marking that as a
// fresh announcement postponed the next repeat by messageTTL/2. A kept update
// that would not outlive that wait is rebuilt before it is sent, once.
func TestShortLivedKeptUpdateIsRebuiltBeforeSend(t *testing.T) {
	parallelDaemonTest(t)
	a, b := pairedStores(t)
	p := a.state.Peers[peerID(b.state.Chain)]
	p.Floor = 1
	old, err := a.handshakePacketTTL(p, handshake{Grant: p.Incoming, Floor: p.Floor}, 60)
	if err != nil {
		t.Fatal(err)
	}
	p.Update = &old
	refusedRelay(t, a)
	for range 2 {
		if err = a.syncLinkUpdates(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if p.Update == nil || p.Update.Header.MessageID == old.Header.MessageID {
		t.Fatal("a kept update that expires before the next repeat was not rebuilt")
	}
	rebuilt := p.Update.Header.MessageID
	if err = a.syncLinkUpdates(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.Update.Header.MessageID != rebuilt {
		t.Fatal("a fresh kept update was rebuilt again")
	}
	relay := newStubRelay(t, a, http.StatusOK)
	if err = a.syncLinkUpdates(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored := relay.stored()
	if len(stored) != 1 || stored[0].Header.MessageID != rebuilt || stored[0].Header.ExpiresAt-unixNow() < messageTTL/2 || p.UpdatedAt == 0 {
		t.Fatalf("relay got %d update(s); the announcement must outlive the next repeat", len(stored))
	}
}

// The hourly bound holds up to its edge and lets the repeat through after
// it; a grown floor and a restart are not held back by it.
func TestRefusedLossRepeatsAtTheRetryBoundary(t *testing.T) {
	parallelDaemonTest(t)
	a, b, _ := lostBeforePeer(t)
	aid := peerID(b.state.Chain)
	log := captureLog(a)
	newStubRelay(t, a, http.StatusForbidden)
	announces := func(d *Daemon, tried int64) int {
		t.Helper()
		if tried != 0 {
			d.lossTried[aid] = unixNow() - tried
		}
		d.lastMaintenance = 0
		if err := d.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		return strings.Count(log.String(), "lost sequences announced")
	}
	if n := announces(a, 0); n != 1 {
		t.Fatalf("first loss announced %d times", n)
	}
	if n := announces(a, lossRetry-30); n != 1 {
		t.Fatal("a refused floor was rebuilt before the hour passed")
	}
	if n := announces(a, lossRetry+1); n != 2 {
		t.Fatal("a refused floor was not repeated after the hour")
	}
	a.state.Sequences[aid]++
	if n := announces(a, 0); n != 3 {
		t.Fatal("a grown floor waited for the hourly bound")
	}
	a = reopenSelfServiceDaemon(t, a)
	log = captureLog(a)
	a.state.Enrolled = true
	newStubRelay(t, a, http.StatusForbidden)
	if n := announces(a, 0); n != 1 {
		t.Fatalf("after a restart the floor was announced %d times, want once", n)
	}
}
