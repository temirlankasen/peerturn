package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/invite"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

// cycle is one Sync of d in its real order: maintenance, onboarding of joins
// and invitations, then the packets the mailbox returns. The first packet
// has mailbox sequence seq.
func cycle(t *testing.T, d *Daemon, seq uint64, packets ...protocol.EncryptedPacket) error {
	t.Helper()
	if err := d.maintain(t.Context()); err != nil {
		t.Fatal(err)
	}
	err := errors.Join(d.syncJoins(t.Context()), d.syncInvites(t.Context()))
	for i, packet := range packets {
		if recvErr := d.receive(t.Context(), packet, seq+uint64(i)); recvErr != nil {
			t.Fatal(recvErr)
		}
	}
	return err
}

// Review SLF-7952 №1: an inviter that reads the clock a second after it
// checked the claim builds a hello that outlives the invitation by a lifetime
// and a second. The joiner used to end the join at that lifetime, before
// reading the mailbox, and the hello that was still valid completed an
// already terminal join, which the next cycle deleted with its answer unsent.
func TestJoinerAcceptsAHelloBuiltJustAfterTheClaimCheck(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	relay := installOnboardingRelay(t, b)
	expires := b.state.Joining["relink"].Descriptor.ExpiresAt
	atClock(t, expires+1)
	hello := relinkHello(t, a, b)
	if hello.Header.ExpiresAt != expires+1+messageTTL {
		t.Fatalf("fixture: hello expires at %d", hello.Header.ExpiresAt)
	}
	atClock(t, expires+messageTTL)
	relay.deliver(hello)
	// Two real sync cycles: the first runs maintenance and onboarding before
	// it fetches the hello, the second sends the answer.
	for cycle := 1; cycle <= 2; cycle++ {
		if err := b.Sync(t.Context()); err != nil && !fault.IsCode(err, fault.Expired) {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}
	j := b.state.Joining["relink"]
	if j == nil || j.Terminal || !j.Complete || !j.AckSent || !relay.received(j.Ack.Header.MessageID) {
		t.Fatalf("the answer to a valid hello was lost: join kept=%t posted=%d", j != nil, len(relay.posted()))
	}
}

// Review SLF-7952 №2: a joiner that checks a hello in its last second and
// builds the answer a second later signs an answer that outlives the hello by
// a lifetime and a second. The inviter dropped the claim at that lifetime
// and refused an answer still valid on both machines, so the message parked
// behind the lost sequence could only expire.
func TestInviterKeepsTheClaimForAnAnswerBuiltPastItsHello(t *testing.T) {
	a, b, hello := claimedRelink(t, time.Now().Unix())
	claim := a.state.Issued["relink"].Claim
	atClock(t, hello.Header.ExpiresAt+1)
	ack, err := b.handshakePacket(b.state.Peers[peerID(a.state.Chain)], handshake{InviteID: "relink", ClaimID: "claim", ReturnGrantHash: grant.Hash(claim.ReturnGrant), Hello: true})
	if err != nil {
		t.Fatal(err)
	}
	data := commitData(t, b, a, "behind the late answer")
	if err = a.receive(t.Context(), data.Packet, 1); err != nil {
		t.Fatal(err)
	}
	last := hello.Header.ExpiresAt + messageTTL
	if ack.Header.ExpiresAt <= last || data.Packet.Header.ExpiresAt <= last || len(inboxBodies(t, a)) != 0 {
		t.Fatal("fixture: the answer or the message is not valid past the hello's lifetime, or was admitted early")
	}
	atClock(t, last)
	a = reopenSelfServiceDaemon(t, a)
	if err = cycle(t, a, 2, ack); err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if got := inboxBodies(t, a); !ap.HelloReceived || len(got) != 1 {
		t.Fatalf("a valid answer was refused: connected=%t inbox=%v", ap.HelloReceived, got)
	}
}

// Review SLF-7952 №1: the hello a claim earns lives from the clock read that
// let the claim in, however late the packet is built afterwards.
func TestHelloLivesFromTheClaimCheck(t *testing.T) {
	key := routingKey(t)
	relay := newRelayFixture(t, key)
	a := openRecoveryDaemon(t, relay, key)
	b := openRecoveryDaemon(t, relay, routingKey(t))
	if _, err := a.createInvite(t.Context(), localipc.Request{Lifetime: 60}); err != nil {
		t.Fatal(err)
	}
	var issued *issuedInvite
	for _, entry := range a.state.Issued {
		issued = entry
	}
	if _, err := b.join(t.Context(), issued.URL); err != nil {
		t.Fatal(err)
	}
	if err := b.syncJoins(t.Context()); err != nil {
		t.Fatal(err)
	}
	link, err := invite.ParseLink(issued.URL)
	if err != nil {
		t.Fatal(err)
	}
	checked := issued.Descriptor.ExpiresAt - 1
	atClock(t, checked+2)
	// The send after acceptance may fail; only the recorded hello matters.
	err = a.acceptClaim(t.Context(), issued, link, b.state.Joining[issued.Descriptor.InviteID].Packet, checked)
	if issued.Response == nil {
		t.Fatal("the claim was not accepted: ", err)
	}
	if got := issued.Response.Header.ExpiresAt; got > checked+messageTTL {
		t.Fatalf("hello expires %d s after the claim check, want at most %d", got-checked, messageTTL)
	}
}

// Review SLF-7952 №2: likewise for the answer: it lives from the clock read
// that let the hello in.
func TestAnswerLivesFromTheHelloCheck(t *testing.T) {
	a, b, hello := claimedRelink(t, time.Now().Unix())
	checked := hello.Header.ExpiresAt - 1
	atClock(t, checked+2)
	var verified protocol.MessagePayload
	handled, err := b.acceptHandshake(t.Context(), b.state.Peers[peerID(a.state.Chain)], hello, 1, &verified, checked)
	if err != nil || !handled {
		t.Fatalf("the hello was not taken: handled=%t err=%v", handled, err)
	}
	ack := b.state.Joining["relink"].Ack
	if ack == nil || ack.Header.ExpiresAt > checked+messageTTL {
		t.Fatalf("answer outlives the hello check by more than a lifetime: %+v", ack)
	}
}

// An answer that expired before the relay took it is not sent: the relay
// would refuse it, and asking again every two seconds helps nobody.
func TestExpiredAnswerIsNotSent(t *testing.T) {
	_, b, hello := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	if err := b.receive(t.Context(), hello, 1); err != nil {
		t.Fatal(err)
	}
	j := b.state.Joining["relink"]
	relay := installOnboardingRelay(t, b)
	atClock(t, j.Ack.Header.ExpiresAt)
	if err := b.syncJoins(t.Context()); !fault.IsCode(err, fault.Expired) {
		t.Fatalf("expired answer: %v", err)
	}
	if relay.total() != 0 || b.activeJoins() != 0 {
		t.Fatalf("expired answer left work: relay calls=%d active=%d", relay.total(), b.activeJoins())
	}
}
