package daemon

import (
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/invite"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

// atClock stops the daemon clock at unix until the next step or the end of
// the test: no second passes between two steps, however slow the run. Only
// tests that never call t.Parallel may use it: Go starts parallel tests only
// after every sequential one has finished.
func atClock(t *testing.T, unix int64) {
	t.Helper()
	clockFrozen.Store(unix)
	t.Cleanup(func() { clockFrozen.Store(0) })
}

// claimedRelink leaves a with an accepted claim from b whose own hello was
// sent at start and an invitation that expires a minute later; b's message 2
// waits behind sequence 1, lost with the old link.
func claimedRelink(t *testing.T, start int64) (*Daemon, *Daemon, protocol.EncryptedPacket) {
	t.Helper()
	atClock(t, start)
	a, b := pairedStores(t)
	ap, bp := a.state.Peers[peerID(b.state.Chain)], b.state.Peers[peerID(a.state.Chain)]
	ap.HelloReceived, bp.HelloReceived = false, false
	b.state.Sequences[peerID(a.state.Chain)] = 1
	claim := invite.Claim{InviteID: "relink", ClaimID: "claim", Claimant: b.state.Chain, ReturnGrant: ap.Outgoing}
	hello := relinkHello(t, a, b)
	a.state.Issued["relink"] = &issuedInvite{Sent: true, Descriptor: invite.Descriptor{NotBefore: start - 10, ExpiresAt: start + 60}, Claim: &claim, ForwardGrant: ap.Incoming, Response: &hello}
	b.state.Joining["relink"] = &joiningInvite{Descriptor: invite.Descriptor{Inviter: a.state.Chain, ExpiresAt: start + 60}, Claim: claim, Claimed: true, Enrolled: true}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	return a, b, hello
}

// relinkHello is the hello a builds for b's claim at the current test clock.
func relinkHello(t *testing.T, a, b *Daemon) protocol.EncryptedPacket {
	t.Helper()
	return claimHello(t, a, b, "relink", "claim")
}

func claimHello(t *testing.T, a, b *Daemon, inviteID, claimID string) protocol.EncryptedPacket {
	t.Helper()
	ap := a.state.Peers[peerID(b.state.Chain)]
	hello, err := a.handshakePacket(ap, handshake{InviteID: inviteID, ClaimID: claimID, ForwardGrant: ap.Incoming, ReturnGrantHash: grant.Hash(ap.Outgoing), Hello: true})
	if err != nil {
		t.Fatal(err)
	}
	return hello
}

// Review С1-Д1: the joiner answers the inviter's hello when it fetches it,
// possibly a minute before that hello expires, and the answer then lives a
// full message lifetime of its own. The inviter restarted after invitation
// expiry plus one lifetime, when both the answer and the parked message were
// still valid; it had already dropped the claim and refused the answer, so the
// message stayed parked until it expired.
func TestReplyHelloHasItsOwnLifetime(t *testing.T) {
	start := time.Now().Unix()
	a, b, hello := claimedRelink(t, start)
	atClock(t, hello.Header.ExpiresAt-60)
	if err := b.receive(t.Context(), hello, 1); err != nil {
		t.Fatal(err)
	}
	ack := b.state.Joining["relink"].Ack
	if ack == nil {
		t.Fatal("the inviter's hello produced no answer")
	}
	data := commitData(t, b, a, "data before the delayed answer")
	if err := a.receive(t.Context(), data.Packet, 1); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, a); len(got) != 0 {
		t.Fatalf("message past the lost sequence admitted early: %v", got)
	}
	atClock(t, start+messageTTL+120)
	if ack.Header.ExpiresAt <= unixNow() || data.Packet.Header.ExpiresAt <= unixNow() {
		t.Fatal("fixture expired before the restart")
	}
	a = reopenSelfServiceDaemon(t, a)
	if err := a.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	kept := a.state.Issued["relink"] != nil
	if err := a.receive(t.Context(), *ack, 2); err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if got := inboxBodies(t, a); len(got) != 1 || !ap.HelloReceived {
		t.Fatalf("unexpired late answer lost: claim kept=%t connected=%t inbox=%v answer left=%ds", kept, ap.HelloReceived, got, ack.Header.ExpiresAt-unixNow())
	}
}

// Keeping the accepted claim is proof retention, not a longer invitation:
// the link stays out of list, reuse and the active count, keeps its expiry
// and secrets stay erased; a terminal entry still ends acceptance.
func TestRetainedClaimDoesNotReuseAnInvitation(t *testing.T) {
	start := time.Now().Unix()
	a, b, _ := claimedRelink(t, start)
	entry := a.state.Issued["relink"]
	entry.URL, entry.Descriptor.EnrollmentVoucher = "https://relay.example/i#secret", "voucher"
	atClock(t, start+120)
	if err := a.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	entry = a.state.Issued["relink"]
	if entry == nil || entry.Descriptor.ExpiresAt != start+60 || entry.URL != "" || entry.Descriptor.EnrollmentVoucher != "" {
		t.Fatalf("retained claim changed the invitation: %+v", entry)
	}
	if len(a.listInvites()) != 0 || a.reusableInvite(unixNow(), 0) != nil || a.activeInvites() != 0 {
		t.Fatal("a retained claim made its invitation usable again")
	}
	entry.Terminal = true
	if err := a.pruneOnboarding(); err != nil {
		t.Fatal(err)
	}
	ack, err := b.handshakePacket(b.state.Peers[peerID(a.state.Chain)], handshake{InviteID: "relink", ClaimID: "claim", ReturnGrantHash: grant.Hash(entry.Claim.ReturnGrant), Hello: true})
	if err != nil {
		t.Fatal(err)
	}
	if err = a.receive(t.Context(), ack, 2); err != nil {
		t.Fatal(err)
	}
	if a.state.Issued["relink"] != nil || a.state.Peers[peerID(b.state.Chain)].HelloReceived {
		t.Fatal("an answer was accepted after its invitation ended")
	}
}

// Retention never brings back a link the owner revoked: the retained claim
// lets the late hello reach the inviter's branch, but the revoked grant keeps
// the link closed and the message unadmitted.
func TestLateHelloDoesNotRestoreARevokedLink(t *testing.T) {
	parallelDaemonTest(t)
	a, b, ack := relinkedPair(t, unixNow()-1)
	ap := a.state.Peers[peerID(b.state.Chain)]
	id, err := a.installedGrantID(t.Context(), ap.Incoming)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.revoke(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	a = reopenSelfServiceDaemon(t, a)
	if err = a.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	kept := a.state.Issued["relink"] != nil
	if err = a.receive(t.Context(), ack, 2); err != nil {
		t.Fatal(err)
	}
	ap = a.state.Peers[peerID(b.state.Chain)]
	if !kept || !ap.IncomingRevoked || ap.connected() || len(inboxBodies(t, a)) != 0 {
		t.Fatalf("a late hello restored a revoked link: kept=%t revoked=%t connected=%t", kept, ap.IncomingRevoked, ap.connected())
	}
}

// The worst case of С1-Д1, from the third review: the joiner answers in the
// last second the inviter's hello is valid, and the restarted inviter takes
// that answer in the answer's own last valid second.
func TestAnswerAtItsLastSecondIsAccepted(t *testing.T) {
	a, b, hello := claimedRelink(t, time.Now().Unix())
	atClock(t, hello.Header.ExpiresAt-1)
	if err := b.receive(t.Context(), hello, 1); err != nil {
		t.Fatal(err)
	}
	ack := b.state.Joining["relink"].Ack
	if ack == nil {
		t.Fatal("the inviter's hello produced no answer")
	}
	data := commitData(t, b, a, "behind the last-second answer")
	if err := a.receive(t.Context(), data.Packet, 1); err != nil {
		t.Fatal(err)
	}
	last := ack.Header.ExpiresAt - 1
	if got := inboxBodies(t, a); len(got) != 0 || data.Packet.Header.ExpiresAt <= last {
		t.Fatalf("fixture: admitted early %v or data expires before the answer", got)
	}
	atClock(t, last)
	a = reopenSelfServiceDaemon(t, a)
	if err := a.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	kept := a.state.Issued["relink"] != nil
	if err := a.receive(t.Context(), *ack, 2); err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if got := inboxBodies(t, a); !kept || len(got) != 1 || !ap.HelloReceived {
		t.Fatalf("last-second answer lost: kept=%t connected=%t inbox=%v", kept, ap.HelloReceived, got)
	}
}

// The joiner's loss update reaches the inviter before the answer and is
// refused; the answer's NextSeq still releases the message behind it.
func TestRefusedEarlyUpdateThenAnswerReleases(t *testing.T) {
	a, b, hello := claimedRelink(t, time.Now().Unix())
	if err := b.receive(t.Context(), hello, 1); err != nil {
		t.Fatal(err)
	}
	ack := b.state.Joining["relink"].Ack
	bp := b.state.Peers[peerID(a.state.Chain)]
	if err := b.announceLoss(t.Context()); err != nil {
		t.Fatal(err)
	}
	if bp.Update == nil {
		t.Fatal("the joiner built no loss update")
	}
	if err := a.receive(t.Context(), *bp.Update, 1); err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if ap.HelloReceived {
		t.Fatal("a loss update connected the link")
	}
	data := commitData(t, b, a, "after the refused update")
	if err := a.receive(t.Context(), data.Packet, 2); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, a); len(got) != 0 {
		t.Fatalf("message admitted before the answer: %v", got)
	}
	if err := a.receive(t.Context(), *ack, 3); err != nil {
		t.Fatal(err)
	}
	if got := inboxBodies(t, a); len(got) != 1 || !ap.HelloReceived {
		t.Fatalf("the answer after a refused update did not release: connected=%t inbox=%v", ap.HelloReceived, got)
	}
}
