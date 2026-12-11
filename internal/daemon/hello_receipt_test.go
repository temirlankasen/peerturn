package daemon

import (
	"net/http"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/relayclient"
)

// unconfirmedHello leaves a with a hello that the relay stored but whose
// receipt never reached it, and b with the answer built a minute before that
// hello expired. The relay now refuses a resend as expired.
func unconfirmedHello(t *testing.T) (a, b *Daemon, entry *issuedInvite, relay *onboardingRelay, answer, hello int64) {
	t.Helper()
	a, b, entry = unsentClaim(t, time.Now().Unix())
	sent := *entry.Response
	atClock(t, sent.Header.ExpiresAt-60)
	if err := b.receive(t.Context(), sent, 1); err != nil {
		t.Fatal(err)
	}
	relay = installOnboardingRelay(t, a)
	relay.sendCode = http.StatusGone
	return a, b, entry, relay, b.state.Joining[entry.Descriptor.InviteID].Ack.Header.ExpiresAt, sent.Header.ExpiresAt
}

// Review SLF-7952 №3: the relay stored the hello, the inviter lost the
// receipt, and the joiner answered. The inviter came back after the relay had
// forgotten the hello and resent it; the 410 ended the invitation, the claim
// went with it, and the valid answer was refused or left the link waiting for
// the inviter. An expired hello is not sent, and the answer to it finishes
// the link on both sides.
func TestAnswerToAnUnconfirmedHelloCompletesTheLink(t *testing.T) {
	a, b, entry, relay, answerEnds, helloEnds := unconfirmedHello(t)
	atClock(t, helloEnds+3601)
	if answerEnds <= unixNow() {
		t.Fatal("fixture: the answer expired before the inviter came back")
	}
	if err := cycle(t, a, 1); err != nil {
		t.Fatalf("an expired hello was sent again: %v", err)
	}
	if relay.count("POST", "/messages") != 0 || entry.Terminal || a.activeInvites() != 0 || !a.replaceable(peerID(b.state.Chain)) {
		t.Fatalf("expired hello: posts=%d terminal=%t active=%d replaceable=%t", relay.count("POST", "/messages"), entry.Terminal, a.activeInvites(), a.replaceable(peerID(b.state.Chain)))
	}
	answer := *b.state.Joining[entry.Descriptor.InviteID].Ack
	if err := cycle(t, a, 1, answer); err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if !ap.HelloReceived || !ap.HelloSent || !ap.connected() || !entry.Sent {
		t.Fatalf("the answer did not complete the link: received=%t sent=%t entry sent=%t", ap.HelloReceived, ap.HelloSent, entry.Sent)
	}
}

// An owner's revocation still ends everything: the revoked invitation drops
// its claim and a late answer completes nothing.
func TestOwnerRevocationStillEndsAnUnconfirmedHello(t *testing.T) {
	a, b, entry, _, _, helloEnds := unconfirmedHello(t)
	atClock(t, helloEnds+3601)
	if _, err := a.revokeInvite(t.Context(), entry.Descriptor.InviteID); err != nil {
		t.Fatal(err)
	}
	answer := *b.state.Joining[entry.Descriptor.InviteID].Ack
	if err := cycle(t, a, 1, answer); err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if ap.HelloReceived || ap.connected() || a.state.Issued[entry.Descriptor.InviteID] != nil {
		t.Fatalf("a revoked invitation was completed by a late answer: received=%t", ap.HelloReceived)
	}
}

// A relay whose clock runs ahead refuses a hello this daemon still counts as
// valid. That must not drop the claim: the joiner may hold the copy the relay
// took first, and its answer still completes the link.
func TestARelayAheadOfThisClockKeepsTheClaim(t *testing.T) {
	a, b, entry, relay, _, helloEnds := unconfirmedHello(t)
	atClock(t, helloEnds-1)
	if err := a.syncInvites(t.Context()); err == nil {
		t.Fatal("the relay accepted the hello it should refuse")
	}
	if relay.count("POST", "/messages") != 1 || entry.Terminal {
		t.Fatalf("refused hello: posts=%d terminal=%t failure=%q", relay.count("POST", "/messages"), entry.Terminal, entry.Failure)
	}
	if err := a.receive(t.Context(), *b.state.Joining[entry.Descriptor.InviteID].Ack, 1); err != nil {
		t.Fatal(err)
	}
	if !a.state.Peers[peerID(b.state.Chain)].connected() {
		t.Fatal("the answer did not complete the link")
	}
}

// Only the relay's early "expired" is forgiven, and only while there is a
// proof to keep; every other 410 still ends the exchange.
func TestOnlyAnEarlyExpiryOfARetainedPacketIsRetried(t *testing.T) {
	for _, c := range []struct {
		code     string
		retained bool
		terminal bool
	}{
		{"expired_message", true, false},
		{"expired_message", false, true},
		{"gone", true, true},
		{"expired_invite", true, true},
	} {
		err := &relayclient.Error{Status: http.StatusGone, Code: c.code}
		if got := terminalOnboarding(err, c.retained); got != c.terminal {
			t.Errorf("%s retained=%t: terminal=%t, want %t", c.code, c.retained, got, c.terminal)
		}
	}
}
