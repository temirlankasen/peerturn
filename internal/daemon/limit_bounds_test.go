package daemon

import (
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/store"
)

// A crash between the journal reservation and the database commit replays the
// admission; over a full window it must be held, not refused.
func TestRecoveredAdmissionOverAFullWindowWaits(t *testing.T) {
	atClock(t, unixNow())
	a, b := pairedStores(t)
	for i := range 5 {
		if err := b.receive(t.Context(), commitData(t, a, b, "fills the burst").Packet, uint64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	sixth := commitData(t, a, b, "reserved, not committed")
	id := peerID(a.state.Chain)
	body, err := codec.Canonical(protocol.ReceiptPayload{MessageID: sixth.Message.MessageID, AttemptID: sixth.Message.MessageID, Stage: "receiver_stored", EvidenceKind: "local_commit", At: unixNow()})
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := b.makePacket(id, b.state.Peers[id], protocol.Receipt, string(body), nil)
	if err != nil {
		t.Fatal(err)
	}
	reserved.Inbound, reserved.MailboxSeq, reserved.InboundGrant = &sixth.Packet, 6, b.state.Peers[id].Incoming
	b.state.Reserved = &reserved
	b.state.Sequences[id]++
	if err = b.recoverReserved(t.Context()); err != nil {
		t.Fatal(err)
	}
	if item, readErr := b.db.Inbox(t.Context(), sixth.Message.MessageID); readErr != nil || item.State != "pending" || item.Routing != store.RouteHeld {
		t.Fatalf("recovered admission: %+v %v", item, readErr)
	}
}

// A reply chain ends at its hop limit; the sender is told which limit, not
// that there are too many invitations.
func TestReplyBeyondTheHopLimitNamesTheLimit(t *testing.T) {
	n := newLiveLimitNet(t, 1, grant.DefaultLimits())
	a, b := n.senders[0], n.receiver
	parent := n.say(a, "root")
	from, to := b, a
	for range grant.DefaultLimits().MaxHops {
		n.sync(from)
		result, err := from.send(t.Context(), replyTo(parent))
		if err != nil {
			t.Fatal(err)
		}
		receipt, ok := result.(protocol.ReceiptPayload)
		if !ok {
			t.Fatalf("reply result %T", result)
		}
		parent, from, to = receipt.MessageID, to, from
	}
	n.sync(from)
	_, err := from.send(t.Context(), replyTo(parent))
	public := localipc.PublicError(err)
	if public.Code != "budget_exceeded" || !strings.Contains(public.Message, "limit of 8 hops") || strings.Contains(public.Message, "invitation") {
		t.Fatalf("ninth hop: %q %q", public.Code, public.Message)
	}
}
