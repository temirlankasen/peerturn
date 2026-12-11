package daemon

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/invite"
)

// unsentClaim leaves a with a claim it accepted in the last second of its
// invitation, before its own hello was sent or the single-use decision was
// stored: the process stopped, or the retention fence fired, in between. The
// invitation expires a minute after start, the claimant b holds the matching
// join, the relay refuses everything, and the clock stands in the last second.
func unsentClaim(t *testing.T, start int64) (*Daemon, *Daemon, *issuedInvite) {
	t.Helper()
	atClock(t, start)
	a, b := pairedStores(t)
	ap, bp := a.state.Peers[peerID(b.state.Chain)], b.state.Peers[peerID(a.state.Chain)]
	ap.HelloReceived, ap.HelloSent, bp.HelloReceived = false, false, false
	id := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 16))
	claimID := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 16))
	if err := a.db.CreateInvite(t.Context(), id, start+60); err != nil {
		t.Fatal(err)
	}
	atClock(t, start+59)
	hello := claimHello(t, a, b, id, claimID)
	claim := invite.Claim{InviteID: id, ClaimID: claimID, Claimant: b.state.Chain, ReturnGrant: ap.Outgoing}
	entry := &issuedInvite{
		Descriptor:   invite.Descriptor{InviteID: id, NotBefore: start - 10, ExpiresAt: start + 60},
		Claim:        &claim,
		ClaimDigest:  strings.Repeat("a", 64),
		ForwardGrant: ap.Incoming,
		Response:     &hello,
	}
	a.state.Issued[id] = entry
	b.state.Joining[id] = &joiningInvite{Descriptor: invite.Descriptor{InviteID: id, Inviter: a.state.Chain, ExpiresAt: start + 60}, Claim: claim, Claimed: true, Enrolled: true}
	b.state.Enrolled = true
	b.state.Sequences[peerID(a.state.Chain)] = 0
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	recoveryRelayOffline(t, a)
	return a, b, entry
}

// Review С3-Д2-1: the first ConsumeInvite ran after the invitation expired and
// refused the claim the inviter had accepted in time. The invitation became
// terminal and the hello, valid for another message lifetime, was never sent.
// The relay now takes the hello, so the test reads what was stored: the exact
// response recorded at acceptance is the single-use decision, and that same
// packet is what the relay received.
func TestAcceptedClaimIsConsumedAfterItsInvitationExpired(t *testing.T) {
	a, b, entry := unsentClaim(t, time.Now().Unix())
	relay := installOnboardingRelay(t, a)
	atClock(t, entry.Descriptor.ExpiresAt+30)
	if err := a.syncInvites(t.Context()); err != nil {
		t.Fatalf("an accepted claim was refused after its invitation expired: %v", err)
	}
	want, err := codec.Canonical(entry.Response)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := a.db.ConsumeInvite(t.Context(), entry.Descriptor.InviteID, entry.Claim.ClaimID, entry.ClaimDigest, []byte("another result"), unixNow(), unixNow())
	if err != nil || !bytes.Equal(stored, want) {
		t.Fatalf("the stored single-use decision is not the response recorded at acceptance: %v", err)
	}
	posted := relay.posted()
	if len(posted) != 1 || posted[0].Header.MessageID != entry.Response.Header.MessageID {
		t.Fatalf("the relay received %d packets, want the recorded hello once", len(posted))
	}
	if relay.count("PUT", "/permits/") != 1 || !entry.Sent || entry.Terminal || !a.state.Peers[peerID(b.state.Chain)].HelloSent {
		t.Fatalf("hello not recorded as sent: permits=%d sent=%t terminal=%t", relay.count("PUT", "/permits/"), entry.Sent, entry.Terminal)
	}
}
