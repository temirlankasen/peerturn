package daemon

import (
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/grant"
)

// Review С3-Д2-2 and SLF-7952: a claimed join that gets no hello stops
// driving the fast loop, and holding the peer record, one message lifetime
// after its invitation expired. It stays, passively, until the return grant
// its claim carried expires, and no hello can be valid after that.
func TestJoinAwaitingHelloTurnsPassiveThenEnds(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	relay := installOnboardingRelay(t, b)
	j, inviter := b.state.Joining["relink"], peerID(a.state.Chain)
	last := j.Descriptor.ExpiresAt + messageTTL
	atClock(t, last-1)
	if err := b.syncJoins(t.Context()); err != nil || j.Terminal || b.activeJoins() != 1 || b.replaceable(inviter) {
		t.Fatalf("join gave up while the hello was expected: err=%v terminal=%t active=%d", err, j.Terminal, b.activeJoins())
	}
	atClock(t, last)
	if err := b.syncJoins(t.Context()); err != nil || j.Terminal {
		t.Fatalf("a passive join was ended: err=%v terminal=%t", err, j.Terminal)
	}
	if b.activeJoins() != 0 || !b.replaceable(inviter) || relay.total() != 0 {
		t.Fatalf("a passive join still works: active=%d replaceable=%t relay calls=%d", b.activeJoins(), b.replaceable(inviter), relay.total())
	}
	returned, err := grant.Authenticate(j.Claim.ReturnGrant, b.cert)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		at   int64
		kept bool
	}{{returned.ExpiresAt - 1, true}, {returned.ExpiresAt, false}} {
		atClock(t, step.at)
		if err = b.pruneOnboarding(); err != nil {
			t.Fatal(err)
		}
		if kept := b.state.Joining["relink"] != nil; kept != step.kept {
			t.Fatalf("at grant expiry%+d: kept=%t, want %t", step.at-returned.ExpiresAt, kept, step.kept)
		}
	}
}
