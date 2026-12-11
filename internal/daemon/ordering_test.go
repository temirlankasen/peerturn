package daemon

import (
	"crypto/ed25519"
	"testing"

	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/relayclient"
	"github.com/temirlankasen/peerturn/internal/store"
)

func TestOfflineBacklogBeyondReplayWindowKeepsChannelOrder(t *testing.T) {
	parallelDaemonTest(t)
	a, b := pairedStores(t)
	f := newRelayFixture(t, ed25519.NewKeyFromSeed(a.state.RoutingSeed))
	var err error
	a.relay, err = relayclient.New(relayclient.Options{URL: f.server.URL, Key: ed25519.NewKeyFromSeed(a.state.RoutingSeed), HTTPClient: f.server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	b.relay, err = relayclient.New(relayclient.Options{URL: f.server.URL, Key: ed25519.NewKeyFromSeed(b.state.RoutingSeed), HTTPClient: f.server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.relay.EnrollMailbox(t.Context(), relayclient.MailboxRequest{ID: a.mailbox(), ReadKey: publicKey(a.routingPublic())}); err != nil {
		t.Fatal(err)
	}
	if _, err = a.relay.EnrollMailbox(t.Context(), relayclient.MailboxRequest{ID: b.mailbox(), ReadKey: publicKey(b.routingPublic())}); err != nil {
		t.Fatal(err)
	}
	aid, bid := peerID(b.state.Chain), peerID(a.state.Chain)
	if err = a.allowPeer(t.Context(), a.state.Peers[aid]); err != nil {
		t.Fatal(err)
	}
	if err = b.allowPeer(t.Context(), b.state.Peers[bid]); err != nil {
		t.Fatal(err)
	}
	a.state.Enrolled = true
	b.state.Enrolled = true
	var ids []string
	for range 96 {
		r, prepareErr := a.makePacket(aid, a.state.Peers[aid], protocol.Coauthor, "offline", nil)
		if prepareErr != nil {
			t.Fatal(prepareErr)
		}
		ids = append(ids, r.Message.MessageID)
		a.state.Reserved = &r
		a.state.Sequences[aid]++
		if err = a.save(); err != nil {
			t.Fatal(err)
		}
		if err = a.recoverReserved(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.state.Pending) != 96 {
		t.Fatalf("the sender queued %d of 96", len(a.state.Pending))
	}
	for len(a.state.Pending) > 0 {
		if err = a.flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err = b.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// The whole backlog is past the 64-sequence replay window and nothing of it
	// is refused or parked behind a gap: what the burst cannot take is held in
	// local custody with its sequence consumed.
	next := commitData(t, a, b, "successor")
	if next.Message.SenderSeq != 97 {
		t.Fatal("sender sequence changed")
	}
	ids = append(ids, next.Message.MessageID)
	if err = a.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = b.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	statuses, err := b.db.Rejections(t.Context())
	if err != nil || len(statuses) != 0 {
		t.Fatalf("out-of-order backlog: %+v %v", statuses, err)
	}
	frontier, err := b.db.AckFrontier(t.Context(), b.mailbox())
	if err != nil || frontier != 97 {
		t.Fatalf("successor custody gap: %d %v", frontier, err)
	}
	if len(a.state.Pending) != 0 {
		t.Fatal("relayed retry metadata retained")
	}
	// Every message of the backlog is pending: what the burst took is live,
	// the rest is held and waits for a runtime, which takes it in order.
	held := 0
	for i, id := range ids {
		item, readErr := b.db.Inbox(t.Context(), id)
		if readErr != nil || item.State != "pending" || item.Routing != "live" && item.Routing != store.RouteHeld {
			t.Fatalf("sequence %d: %+v %v", i+1, item, readErr)
		}
		if item.Routing == store.RouteHeld {
			held++
		}
	}
	// Slow storage may return a token or two during the first pass.
	if held <= len(ids)-20 || held > len(ids)-5 {
		t.Fatalf("burst 5, %d of %d held", held, len(ids))
	}
	if _, err = b.Dispatch(t.Context(), localipc.Request{Method: "status"}); err != nil {
		t.Fatal(err)
	}
}
