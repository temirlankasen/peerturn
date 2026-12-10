package daemon

import "testing"

// SLF-7937: thirdNativePeer used to run four Sync rounds, the exact number an
// unloaded handshake needs. A relay that refused a few posts, or a slow disk
// that cut a round short, left the third session half connected and the test
// that used it failed on its first send.
func TestThirdNativePeerIsConnectedWhenTheHelperReturns(t *testing.T) {
	parallelDaemonTest(t)
	const refusals = 4
	b, _, _ := nativePair(t)
	c := joinThirdNativePeer(t, b)
	relay := relayFixtureOf(t, b)
	// Only the traffic of the pair under test is delayed: a refusal spent on
	// another mailbox would leave this pair's handshake as fast as ever.
	relay.refuseMessagesTo(refusals, b.mailbox(), c.mailbox())
	connectThirdNativePeer(t, b, c)
	if refused, left := relay.refusals(); refused != refusals || left != 0 {
		t.Fatalf("the relay refused %d of %d planned posts to the pair, %d still pending: the handshake was never delayed", refused, refusals, left)
	}
	if peers := c.peers(); len(peers) != 1 || peers[0].State != "connected" {
		t.Fatalf("third session sees its peer as %+v", peers)
	}
	for _, p := range b.peers() {
		if p.ID == peerID(c.state.Chain) && p.State == "connected" {
			return
		}
	}
	t.Fatalf("inviter does not see the third session as connected: %+v", b.peers())
}

// A refusal planned for the pair is spent on its mailboxes only.
func TestPlannedRefusalsAreSpentOnTheNamedMailboxesOnly(t *testing.T) {
	f := &relayFixture{}
	f.refuseMessagesTo(1, "pair")
	if f.refuseNext("/v1/mailboxes/other/messages") {
		t.Fatal("a post to another mailbox was refused")
	}
	if refused, left := f.refusals(); refused != 0 || left != 1 {
		t.Fatalf("another mailbox spent the plan: refused %d, left %d", refused, left)
	}
	if !f.refuseNext("/v1/mailboxes/pair/messages") {
		t.Fatal("a post to the pair's mailbox was not refused")
	}
	if f.refuseNext("/v1/mailboxes/pair/messages") {
		t.Fatal("a refusal outlived its plan")
	}
	if refused, left := f.refusals(); refused != 1 || left != 0 {
		t.Fatalf("plan accounting: refused %d, left %d", refused, left)
	}
}
