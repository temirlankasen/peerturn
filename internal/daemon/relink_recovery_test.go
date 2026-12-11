package daemon

import (
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/invite"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

// relinkedPair leaves b's message 2 parked at a behind sequence 1, lost with
// the old link, and returns b's hello acknowledgement for a's sent invitation,
// whose lifetime has already passed.
func relinkedPair(t *testing.T, inviteExpiry int64) (*Daemon, *Daemon, protocol.EncryptedPacket) {
	t.Helper()
	a, b := pairedStores(t)
	ap, bid := a.state.Peers[peerID(b.state.Chain)], peerID(a.state.Chain)
	bp := b.state.Peers[bid]
	ap.HelloReceived = false
	b.state.Sequences[bid] = 1
	a.state.Issued["relink"] = &issuedInvite{Sent: true, Descriptor: invite.Descriptor{ExpiresAt: inviteExpiry},
		Claim: &invite.Claim{InviteID: "relink", ClaimID: "claim", Claimant: b.state.Chain, ReturnGrant: ap.Outgoing}}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	ack, err := b.handshakePacket(bp, handshake{InviteID: "relink", ClaimID: "claim", ReturnGrantHash: grant.Hash(ap.Outgoing), Hello: true})
	if err != nil {
		t.Fatal(err)
	}
	data := commitData(t, b, a, "durable before crash")
	if err = a.receive(t.Context(), data.Packet, 1); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, a); len(got) != 0 {
		t.Fatalf("message past the lost sequence admitted early: %v", got)
	}
	return a, b, ack
}

// Review С1: the hello's floor and HelloReceived were durable, the daemon
// stopped before rechecking the parking, and the invitation expired while it
// was down. Pruning the sent invitation makes the replayed hello invalid, so
// the stored message must be released by recovery itself, before any mail is
// fetched, and not wait for a packet the offline peer may never send.
func TestParkedMessageReleasedAfterCrashPastHelloFloor(t *testing.T) {
	parallelDaemonTest(t)
	a, b, ack := relinkedPair(t, unixNow()-1)
	if err := a.db.RaiseReplayFloor(t.Context(), b.cert.Binding, a.cert.Binding, 1); err != nil {
		t.Fatal(err)
	}
	a.state.Peers[peerID(b.state.Chain)].HelloReceived = true
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	a = reopenSelfServiceDaemon(t, a)
	if err := a.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, a); len(got) != 1 || got[0] != "durable before crash" {
		t.Fatalf("recovery left the stored message parked: %v", got)
	}
	if err := a.receive(t.Context(), ack, 2); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, a); len(got) != 1 {
		t.Fatalf("the replayed hello changed the inbox: %v", got)
	}
}

// The neighbouring cut point: the daemon stopped before the hello raised the
// floor. A sent invitation is the only proof that makes the claimant's hello
// valid, so it must outlive its lifetime while that hello can still arrive.
func TestSentInvitationAwaitsTheClaimantsHello(t *testing.T) {
	parallelDaemonTest(t)
	a, b, ack := relinkedPair(t, unixNow()-1)
	a = reopenSelfServiceDaemon(t, a)
	if err := a.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.state.Issued["relink"] == nil {
		t.Fatal("an invitation still waiting for its hello was pruned")
	}
	if err := a.receive(t.Context(), ack, 2); err != nil {
		t.Fatal(err)
	}
	if !a.state.Peers[peerID(b.state.Chain)].HelloReceived {
		t.Fatal("the claimant's hello was refused after the invitation expired")
	}
	if got := inboxBodies(t, a); len(got) != 1 || got[0] != "durable before crash" {
		t.Fatalf("the hello's floor left the stored message parked: %v", got)
	}
}

// Review С1-Д1 and SLF-7952 №2: the claim is the proof that admits the
// claimant's answer, and the forward grant must sign that answer. So the claim
// stays until that grant expires; one whose grant cannot be read stays for the
// longest a grant signed before the invitation expired can last.
func TestSentInvitationPrunedOnceItsHelloCannotArrive(t *testing.T) {
	start := time.Now().Unix()
	a, _, _ := claimedRelink(t, start)
	forward, err := grant.Authenticate(a.state.Issued["relink"].ForwardGrant, a.cert)
	if err != nil {
		t.Fatal(err)
	}
	a.state.Issued["unreadable"] = &issuedInvite{Sent: true, Descriptor: invite.Descriptor{ExpiresAt: start + 60}, Claim: a.state.Issued["relink"].Claim}
	for _, test := range []struct {
		id   string
		last int64
	}{
		{"relink", forward.ExpiresAt},
		{"unreadable", start + 60 + grant.MaxLifetime},
	} {
		atClock(t, test.last-1)
		if err := a.pruneOnboarding(); err != nil {
			t.Fatal(err)
		}
		if a.state.Issued[test.id] == nil {
			t.Fatalf("%s: claim pruned while its answer could still be valid", test.id)
		}
		atClock(t, test.last)
		if err := a.pruneOnboarding(); err != nil {
			t.Fatal(err)
		}
		if a.state.Issued[test.id] != nil {
			t.Fatalf("%s: claim kept after every possible answer expired", test.id)
		}
	}
}
