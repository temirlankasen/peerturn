package daemon

import (
	"context"
	"testing"
	"time"
)

// Second review: a passive join, whose grant and permit are in place, only
// waits for mail. It must not verify and store its grant again every cycle;
// a cancelled context would fail any such store write.
func TestPassiveJoinLeavesTheStoreAlone(t *testing.T) {
	_, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	atClock(t, b.state.Joining["relink"].Descriptor.ExpiresAt+messageTTL)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.syncJoins(cancelled); err != nil {
		t.Fatalf("a passive join was served again: %v", err)
	}
}

// Second review: the permit before the post can be slow, so the hello's expiry
// is checked again right before it is sent.
func TestHelloThatExpiresDuringThePermitIsNotPosted(t *testing.T) {
	a, _, entry := unsentClaim(t, time.Now().Unix())
	relay := installOnboardingRelay(t, a)
	ends := entry.Response.Header.ExpiresAt
	relay.onPermit = func() { clockFrozen.Store(ends) }
	atClock(t, ends-1)
	if err := a.syncInvites(t.Context()); err != nil {
		t.Fatal(err)
	}
	if puts, posts := relay.count("PUT", "/permits/"), relay.count("POST", "/messages"); puts != 1 || posts != 0 || entry.Sent || entry.Terminal {
		t.Fatalf("permits=%d posts=%d sent=%t terminal=%t, want the permit only", puts, posts, entry.Sent, entry.Terminal)
	}
}

// Second review: once a new link replaced the peer record, the old passive
// join is not served under it: no permit with the new epoch, no old answer.
func TestRelinkEndsThePassiveJoinItReplaces(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	j := b.state.Joining["relink"]
	atClock(t, j.Descriptor.ExpiresAt+messageTTL)
	returned, err := b.issueGrant(a.cert)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.replacePeer(t.Context(), &peerState{Chain: a.state.Chain, RoutingKey: a.routingPublic(), Incoming: returned}); err != nil {
		t.Fatal(err)
	}
	relay := installOnboardingRelay(t, b)
	if err = b.syncJoins(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !j.Terminal || j.Failure != "" || relay.total() != 0 {
		t.Fatalf("the replaced join was served: terminal=%t failure=%q relay calls=%d", j.Terminal, j.Failure, relay.total())
	}
}
