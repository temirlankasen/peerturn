package daemon

import (
	"bytes"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/grant"
)

// SLF-6621: an ordinary conversation passed 20 turns in 10 minutes and the
// receiver dropped every message above the limit after the relay had accepted
// it. 11 of 109 vanished in the 0.2.2 acceptance run, with the sender told
// they still waited.
func TestConversationOverTheTurnLimitArrivesCompleteAndInOrder(t *testing.T) {
	n := newLimitNet(t, 1, grant.DefaultLimits())
	a, b := n.senders[0], n.receiver
	var ids []string
	for i := range 30 {
		n.advance(7)
		ids = append(ids, n.say(a, "turn "+strconv.Itoa(i)))
		n.sync(b, a)
	}
	if got := len(n.turnsOf(ids)); got != 20 {
		t.Fatalf("the turn limit is 20 in 10 minutes, %d turns started", got)
	}
	n.drain(ids, len(ids), 15)
	if got := n.turnsOf(ids); !slices.Equal(got, ids) {
		t.Fatalf("after the window %d of %d messages started a turn, or out of order", len(got), len(ids))
	}
	refused, err := b.db.Rejections(t.Context())
	if err != nil || len(refused) != 0 {
		t.Fatalf("a message the limit could still take was refused: %+v %v", refused, err)
	}
}

// Held messages are in local custody: the relay keeps nothing for them and
// other peers' mail goes on. The warning names this grant's own limits.
func TestHeldMessagesStallNeitherTheRelayNorOtherPeers(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxBurst, limits.MaxMessagesPerMinute = 100, 3
	n := newLimitNet(t, 2, limits)
	a, c, b := n.senders[0], n.senders[1], n.receiver
	var log bytes.Buffer
	b.log = slog.New(slog.NewTextHandler(&log, nil))
	flood := n.burst(a, 8)
	n.sync(b)
	if got := n.turnsOf(flood); !slices.Equal(got, flood[:3]) {
		t.Fatalf("the limit is 3 a minute, started %d", len(got))
	}
	if got := n.retained(); got != 0 {
		t.Fatalf("the relay still keeps %d packets", got)
	}
	others := n.burst(c, 3)
	n.sync(b)
	if got := n.turnsOf(others); !slices.Equal(got, others) {
		t.Fatalf("the other peer waited: %d of %d", len(got), len(others))
	}
	if admitted, held := strings.Count(log.String(), "message admitted"), strings.Count(log.String(), "message held: budget"); admitted != 6 || held != 5 {
		t.Fatalf("logged %d admitted and %d held, want 6 and 5", admitted, held)
	}
	warnings := n.warnings(b)
	if want := "5 message(s) from"; !strings.Contains(warnings, want) || !strings.Contains(warnings, "(20 turns in 10 minutes, 3 messages a minute, 100 at once)") {
		t.Fatalf("warning does not show what waits under which limit:\n%s", warnings)
	}
	n.drain(flood, len(flood), 25)
	if got := n.turnsOf(flood); !slices.Equal(got, flood) || len(n.turns.ids) != 11 {
		t.Fatalf("waiting sender got %d of %d, %d turns in all", len(got), len(flood), len(n.turns.ids))
	}
}

// What is held is in the database, so a restart loses none and starts no turn
// twice, and status still shows it.
func TestRestartKeepsHeldMessagesOnce(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxTurnsPerTenMinutes = 5
	n := newLimitNet(t, 1, limits)
	ids := n.burst(n.senders[0], 12)
	n.sync(n.receiver)
	if got := len(n.turnsOf(ids)); got != 5 {
		t.Fatalf("the turn limit is 5, started %d", got)
	}
	n.restart()
	peers, err := n.receiver.peerList(t.Context())
	if err != nil || peers[0].HeldByLimit != 7 {
		t.Fatalf("after the restart %+v %v", peers, err)
	}
	n.drain(ids, len(ids), 25)
	if !slices.Equal(n.turns.ids, ids) {
		t.Fatalf("after the restart %d turns for %d messages, or out of order", len(n.turns.ids), len(ids))
	}
}

// Revocation is final: nothing that was held is ever handed out afterwards.
func TestRevokedLinkNeverHandsOutWhatWasHeld(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxTurnsPerTenMinutes = 5
	n := newLimitNet(t, 1, limits)
	a, b := n.senders[0], n.receiver
	ids := n.burst(a, 8)
	n.sync(b)
	g, err := b.incomingGrant(b.state.Peers[peerID(a.state.Chain)])
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.revoke(t.Context(), g.GrantID); err != nil {
		t.Fatal(err)
	}
	n.drain(ids, len(ids), 25)
	if got := n.turnsOf(ids); !slices.Equal(got, ids[:5]) {
		t.Fatalf("a revoked link started %d turns, want the 5 from before", len(got))
	}
	for _, id := range ids[5:] {
		if item, readErr := b.db.Inbox(t.Context(), id); readErr != nil || item.State != "quarantined" {
			t.Fatalf("held message after revoke: %+v %v", item, readErr)
		}
	}
}
