package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/store"
)

// syncAway is a receiver pass while its runtime cannot take input: custody
// and maintenance run, delivery reports the runtime missing.
func (n *limitNet) syncAway(d *Daemon) {
	n.t.Helper()
	if err := d.syncWithBudget(n.t.Context(), 30*time.Second); err != nil && safeCode(err) != "needs_rebind" {
		n.t.Fatal(err)
	}
}

// Second review of SLF-6621, blocking 1: while the runtime was away the daemon
// kept charging the turn windows for what waited, and the runtime then got all
// of it at once. A waiting message is charged when a runtime takes it, and the
// turns handed to the session in ten minutes stay within the limit.
func TestCodexAwayGetsWaitingMessagesWithinTheTurnLimit(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxBurst, limits.MaxMessagesPerMinute = 100, 100
	n := newLimitNet(t, 1, limits)
	a, b := n.senders[0], n.receiver
	n.turns.failure = "stale"
	ids := n.burst(a, 30)
	n.syncAway(b)
	for range 30 {
		n.advance(60)
		n.syncAway(b)
	}
	if got := len(n.turnsOf(ids)); got != 0 {
		t.Fatalf("an absent runtime took %d turns", got)
	}
	n.turns.failure = ""
	n.sync(b)
	if got := n.turnsOf(ids); !slices.Equal(got, ids[:limits.MaxTurnsPerTenMinutes]) {
		t.Fatalf("the returning runtime got %d turns at once, the limit is %d in ten minutes", len(got), limits.MaxTurnsPerTenMinutes)
	}
	n.advance(9 * 60)
	n.sync(b)
	if got := uint64(len(n.turnsOf(ids))); got != limits.MaxTurnsPerTenMinutes {
		t.Fatalf("%d turns started inside one ten-minute window", got)
	}
	n.advance(61)
	n.sync(b)
	if got := n.turnsOf(ids); !slices.Equal(got, ids) {
		t.Fatalf("after the window %d of %d started, or out of order", len(got), len(ids))
	}
}

// keepClaudeLease renews the helper's lease while a test prepares input, as a
// running helper does. atClock does not stop that lease: it is 20 seconds of
// real time, and a loaded machine spends longer on many messages.
func keepClaudeLease(d *Daemon, instance string) {
	d.touchClaudeLease(localipc.Request{Method: "adapter.poll", Instance: instance})
}

// claudeTakeAll lets the bound Claude session accept every live message it is
// offered at the current second and returns their IDs in order.
func claudeTakeAll(t *testing.T, d *Daemon, instance string) []string {
	t.Helper()
	var taken []string
	for {
		v, err := d.Dispatch(t.Context(), localipc.Request{Method: "adapter.poll", Instance: instance})
		if err != nil {
			t.Fatal(err)
		}
		event, ok := v.(adapterEvent)
		if !ok {
			t.Fatalf("poll result %v", v)
		}
		if event.Type != "live" {
			return taken
		}
		r := localipc.Request{Method: "adapter.authorize", Instance: instance, MessageID: event.MessageID, AttemptID: event.AttemptID}
		if _, err = d.Dispatch(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(event.Text))
		r.Method, r.Outcome, r.Nonce = "adapter.result", "accepted", hex.EncodeToString(digest[:])
		if _, err = d.Dispatch(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		taken = append(taken, event.MessageID)
	}
}

// The same for Claude: the daemon runs its passes while the session does not
// poll for half an hour, and the session then gets no more than the limits
// allow at that moment.
func TestClaudeAwayGetsWaitingMessagesWithinTheLimits(t *testing.T) {
	start := unixNow()
	atClock(t, start)
	admin := routingKey(t)
	f := newRelayFixture(t, admin)
	a, b := openRecoveryDaemon(t, f, admin), openRecoveryDaemon(t, f, routingKey(t))
	attachPair(t, a, b)
	instance := bindClaude(t, a)
	limits := grant.DefaultLimits()
	var ids []string
	for i := range 30 {
		p := commitData(t, b, a, "while away")
		if err := a.receive(t.Context(), p.Packet, uint64(i+1)); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.Message.MessageID)
		keepClaudeLease(a, instance)
	}
	for minute := range int64(30) {
		atClock(t, start+60*(minute+1))
		if err := a.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		keepClaudeLease(a, instance)
	}
	taken := claudeTakeAll(t, a, instance)
	// Admission spent the burst half an hour ago; it has long returned.
	if uint64(len(taken)) != limits.MaxBurst || !slices.Equal(taken, ids[:len(taken)]) {
		t.Fatalf("the returning session took %d at once, the grant allows %d at once", len(taken), limits.MaxBurst)
	}
	// Each taken message started a turn at the second it was taken.
	var at []int64
	for range taken {
		at = append(at, unixNow())
	}
	for second := int64(6); len(taken) < len(ids) && second <= 40*60; second += 6 {
		atClock(t, start+30*60+second)
		more := claudeTakeAll(t, a, instance)
		taken = append(taken, more...)
		for range more {
			at = append(at, unixNow())
		}
		window := uint64(0)
		for _, started := range at {
			if started > unixNow()-600 {
				window++
			}
		}
		if window > limits.MaxTurnsPerTenMinutes {
			t.Fatalf("%d turns handed to the session within ten minutes", window)
		}
	}
	if !slices.Equal(taken, ids) {
		t.Fatalf("the session got %d of %d, or out of order", len(taken), len(ids))
	}
}

// A full queue refuses as before held input existed, and the owner
// sees that refusal next to the grant limit's: the sender is never told.
func TestQueueFullRefusalShowsInStatus(t *testing.T) {
	n := newLiveLimitNet(t, 1, grant.DefaultLimits())
	a, b := n.senders[0], n.receiver
	m := protocol.MessagePayload{MessageID: randomID(), Kind: protocol.Coauthor, SenderSeq: 1}
	if b.noteCustody(peerID(a.state.Chain), m, store.Custody{Stage: store.StageRejected, Reason: store.Backpressure}) {
		t.Fatal("a refused message counted as use of the link")
	}
	view, warnings := n.peerView(b)
	if view.RefusedByLimit != 1 || !strings.Contains(warnings, "Since the daemon started, the grant limit or a full queue refused 1 message(s)") {
		t.Fatalf("refusal not shown: %d\n%s", view.RefusedByLimit, warnings)
	}
	assertNoResendAdvice(t, warnings)
}
