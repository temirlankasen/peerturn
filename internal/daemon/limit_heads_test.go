package daemon

import (
	"slices"
	"testing"

	"github.com/temirlankasen/peerturn/internal/grant"
)

// Fourth review of SLF-6621, blocking 3: one sender's waiting input fills
// a page of a hundred even after a pass takes what its windows allow. Codex
// still gets the other sender's mail within that sender's own windows,
// whichever channel sorts first.
func TestCodexGetsOtherSendersMailPastAFloodingOne(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxBurst, limits.MaxMessagesPerMinute = 3, 3
	n := newLimitNet(t, 2, limits)
	b := n.receiver
	n.turns.failure = "stale"
	first, second := n.burst(n.senders[0], 105), n.burst(n.senders[1], 105)
	n.syncAway(b)
	n.turns.failure = ""
	for pass, want := range []int{3, 6} {
		if pass > 0 {
			n.advance(61)
		}
		n.sync(b)
		for sender, ids := range [][]string{first, second} {
			if got := n.turnsOf(ids); !slices.Equal(got, ids[:want]) {
				t.Fatalf("pass %d: sender %d got %d turns, want its first %d", pass+1, sender+1, len(got), want)
			}
		}
	}
}

// The same for Claude: the flood is older than the other sender's mail, so
// the oldest hundred waiting messages are the flooding sender's even after
// its burst is taken.
func TestClaudeGetsOtherSendersMailPastAFloodingOne(t *testing.T) {
	start := unixNow()
	atClock(t, start)
	admin := routingKey(t)
	f := newRelayFixture(t, admin)
	a := openRecoveryDaemon(t, f, admin)
	flood, other := openRecoveryDaemon(t, f, routingKey(t)), openRecoveryDaemon(t, f, routingKey(t))
	attachPair(t, a, flood)
	attachPair(t, a, other)
	instance := bindClaude(t, a)
	mailbox := uint64(0)
	receive := func(from *Daemon, count int) []string {
		var ids []string
		for range count {
			p := commitData(t, from, a, "waiting")
			mailbox++
			if err := a.receive(t.Context(), p.Packet, mailbox); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, p.Message.MessageID)
			keepClaudeLease(a, instance)
		}
		return ids
	}
	flooded := receive(flood, 105)
	atClock(t, start+1)
	others := receive(other, 3)
	limits := grant.DefaultLimits()
	taken := claudeTakeAll(t, a, instance)
	want := append(slices.Clone(flooded[:limits.MaxBurst]), others...)
	if !slices.Equal(taken, want) {
		t.Fatalf("the session took %d: the flooding sender's burst of %d, then the other's %d, was expected", len(taken), limits.MaxBurst, len(others))
	}
}
