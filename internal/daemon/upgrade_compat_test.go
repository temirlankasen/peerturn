package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Third review of SLF-7952, Б1: the permit for the inviter's route can answer
// slowly while messages flow, and the hello arrives under a permit already in
// place. Like 0.2.2 and main, the answer then goes out within the normal Sync
// budget instead of waiting for the permit's receipt.
func TestAnswerIsNotHeldBehindASlowPermit(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	j := b.state.Joining["relink"]
	j.Enrolled = false
	relay := installOnboardingRelay(t, b)
	relay.permitStall = true
	relay.deliver(relinkHello(t, a, b))
	// The public Sync: each onboarding phase may run out on the stalled
	// permit, which is reported; the mailbox and the answer do not wait for it.
	for range 2 {
		if err := b.Sync(t.Context()); err != nil {
			t.Log("sync reported:", safeCode(err))
		}
	}
	if !j.Complete || !j.AckSent || !relay.received(j.Ack.Header.MessageID) {
		t.Fatalf("the answer waited for the permit: complete=%t ack sent=%t posted=%d", j.Complete, j.AckSent, len(relay.posted()))
	}
}

// Third review, Б3: a joiner that has the hello but no receipt for its answer
// records the pair as 0.2.2 and main do, hello flags set, so 0.2.2 after a
// rollback finds what it expects. Б4: opening that journal rewrites nothing.
func TestJoinerJournalKeepsTheFlagsEarlierReleasesWrite(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	relay := installOnboardingRelay(t, b)
	relay.sendCode = http.StatusServiceUnavailable
	if err := cycle(t, b, 1, relinkHello(t, a, b)); err != nil {
		t.Fatal(err)
	}
	if err := cycle(t, b, 2); err == nil {
		t.Fatal("fixture: the relay was to refuse the answer")
	}
	saved, err := loadState(b.options.StateDir, b.sealer)
	if err != nil {
		t.Fatal(err)
	}
	p, j := saved.Peers[peerID(a.state.Chain)], saved.Joining["relink"]
	if !j.Complete || j.AckSent || !p.HelloReceived || !p.HelloSent {
		t.Fatalf("journal differs from 0.2.2: complete=%t ack sent=%t hello received=%t hello sent=%t", j.Complete, j.AckSent, p.HelloReceived, p.HelloSent)
	}
	before := journalBytes(t, b)
	b = reopenSelfServiceDaemon(t, b)
	if after := journalBytes(t, b); string(after) != string(before) {
		t.Fatal("opening the journal rewrote it")
	}
}

// Third review, Б4: a journal that 0.2.2 wrote right at the size limit, with a
// join between its hello and its answer's receipt, opens unchanged; the open
// adds nothing that would no longer fit.
func TestJournalAtTheLimitOpensUnchanged(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	relay := installOnboardingRelay(t, b)
	relay.sendCode = http.StatusServiceUnavailable
	if err := cycle(t, b, 1, relinkHello(t, a, b)); err != nil {
		t.Fatal(err)
	}
	// What 0.2.2 holds at this point, whatever this build recorded.
	b.state.Peers[peerID(a.state.Chain)].HelloSent = true
	probe, err := b.sealer.Seal(journalAAD, []byte("probe"))
	if err != nil {
		t.Fatal(err)
	}
	padJournal(t, b, journalLimit-(len(probe)-len("probe")))
	if err = b.save(); err != nil {
		t.Fatal("fixture: the journal at the limit was not written:", err)
	}
	before := journalBytes(t, b)
	if len(before) != journalLimit {
		t.Fatalf("fixture: journal file has %d bytes, want %d", len(before), journalLimit)
	}
	if err = b.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), b.options)
	if err != nil {
		t.Fatal("a journal 0.2.2 could open was refused:", safeCode(err))
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	if after := journalBytes(t, reopened); string(after) != string(before) {
		t.Fatal("opening the journal rewrote it")
	}
}

// Third review, Б2 on the inviter: 0.2.2 marked only the answer when it came
// for a hello whose receipt was lost. That answer proves the hello arrived, so
// the claim completes the link instead of being dropped with its proof once
// its hello could no longer be sent.
func TestAnswerTakenByAnEarlierReleaseCompletesTheLink(t *testing.T) {
	a, b, entry := unsentClaim(t, time.Now().Unix())
	ap := a.state.Peers[peerID(b.state.Chain)]
	ap.HelloReceived = true
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	atClock(t, helloEnds(entry)+1)
	if err := a.pruneOnboarding(); err != nil {
		t.Fatal(err)
	}
	if !ap.HelloSent || peerView(a, peerID(b.state.Chain)) != "connected" {
		t.Fatalf("the answered claim did not complete the link: hello sent=%t view=%s", ap.HelloSent, peerView(a, peerID(b.state.Chain)))
	}
	if a.state.Issued[entry.Descriptor.InviteID] != nil {
		t.Fatal("a completed claim past its invitation was kept")
	}
	saved, err := loadState(a.options.StateDir, a.sealer)
	if err != nil || !saved.Peers[peerID(b.state.Chain)].HelloSent {
		t.Fatal("the completion was not saved:", err)
	}
}

// A revoked claim, or one whose peer record a newer link replaced, completes
// nothing from an earlier answer.
func TestOnlyALiveClaimIsCompletedByAnEarlierAnswer(t *testing.T) {
	for name, spoil := range map[string]func(*Daemon, *issuedInvite){
		"revoked":  func(_ *Daemon, entry *issuedInvite) { entry.Terminal, entry.Failure = true, "revoked" },
		"replaced": func(a *Daemon, entry *issuedInvite) { a.state.Peers[peerID(entry.Claim.Claimant)].Incoming = "newer" },
	} {
		t.Run(name, func(t *testing.T) {
			a, b, entry := unsentClaim(t, time.Now().Unix())
			ap := a.state.Peers[peerID(b.state.Chain)]
			ap.HelloReceived = true
			spoil(a, entry)
			atClock(t, entry.Descriptor.ExpiresAt-1)
			if err := a.pruneOnboarding(); err != nil {
				t.Fatal(err)
			}
			if ap.HelloSent || entry.Sent {
				t.Fatal("an earlier answer completed a claim that is no longer live")
			}
		})
	}
}

// Third review, Б5: joins that 0.2.2 and main ended at their invitation's
// expiry still end there. They hold no fast loop, no slot of the 32 and no
// claim on the peer record, so a new link to the same session is allowed.
func TestJoinsMainEndedAtExpiryStillEnd(t *testing.T) {
	for name, state := range map[string]func(*Daemon, *joiningInvite){
		// The claim's receipt is missing on a relink, whose mailbox already
		// permits the inviter.
		"unclaimed relink": func(b *Daemon, j *joiningInvite) {
			j.Claimed, j.Enrolled = false, false
			b.state.Peers[peerID(j.Descriptor.Inviter)].PermitEpoch = 3
		},
		// The permit's receipt is missing and the relay keeps refusing it.
		"unpermitted claim": func(_ *Daemon, j *joiningInvite) { j.Enrolled = false },
	} {
		t.Run(name, func(t *testing.T) {
			a, b, _ := claimedRelink(t, time.Now().Unix())
			b.state.Enrolled = true
			j := b.state.Joining["relink"]
			state(b, j)
			relay := installOnboardingRelay(t, b)
			relay.permitCode = http.StatusServiceUnavailable
			atClock(t, j.Descriptor.ExpiresAt+10)
			if err := cycle(t, b, 1); err == nil {
				t.Fatal("the end of the join was not reported")
			}
			id := peerID(a.state.Chain)
			if !j.Terminal || b.activeJoins() != 0 || !b.replaceable(id) {
				t.Fatalf("terminal=%t active joins=%d replaceable=%t", j.Terminal, b.activeJoins(), b.replaceable(id))
			}
			if err := cycle(t, b, 1); err != nil {
				t.Fatal(err)
			}
			if b.state.Joining["relink"] != nil || relay.count("POST", "/claims") != 0 {
				t.Fatalf("join kept=%t, claims=%d", b.state.Joining["relink"] != nil, relay.count("POST", "/claims"))
			}
		})
	}
}

// The one join kept past its invitation, claimed with its permit in place,
// keeps the fast loop and the peer record only for a message lifetime.
func TestAWaitingJoinStopsHoldingAfterALifetime(t *testing.T) {
	a, b, _ := claimedRelink(t, time.Now().Unix())
	b.state.Enrolled = true
	j := b.state.Joining["relink"]
	id := peerID(a.state.Chain)
	atClock(t, j.Descriptor.ExpiresAt+messageTTL-1)
	if b.activeJoins() != 1 || b.replaceable(id) {
		t.Fatal("a join that can still expect a hello stopped holding")
	}
	atClock(t, j.Descriptor.ExpiresAt+messageTTL)
	if b.activeJoins() != 0 || !b.replaceable(id) || !joinResting(j, unixNow()) {
		t.Fatal("a join past every hello it could expect still holds the loop or the peer")
	}
}

func journalBytes(t *testing.T, d *Daemon) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(d.options.StateDir, "client.sealed"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// peerView is the state the owner's peer list shows for a peer.
func peerView(d *Daemon, id string) string {
	for _, p := range d.peers() {
		if p.ID == id {
			return p.State
		}
	}
	return "absent"
}
