package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/store"
)

// awayThenBack sends two batches while the receiver's runtime is away, the
// second after the admission windows of the first have passed, so both are
// admitted and charged, and then brings the runtime back.
func (n *limitNet) awayThenBack(first, gap int64, second int) []string {
	n.t.Helper()
	a, b := n.senders[0], n.receiver
	n.turns.failure = "stale"
	ids := n.burst(a, int(first))
	n.syncAway(b)
	n.advance(gap)
	ids = append(ids, n.burst(a, second)...)
	n.syncAway(b)
	for _, id := range ids {
		if item, err := b.db.Inbox(n.t.Context(), id); err != nil || item.Routing != "live" {
			n.t.Fatalf("not admitted as live input: %+v %v", item, err)
		}
	}
	n.turns.failure = ""
	n.sync(b)
	return ids
}

// Third review of SLF-6621, blocking 1: input admitted and charged in earlier
// windows was handed out all at once when the runtime came back. Every limit
// of the grant is measured over what was handed out. Burst: five at once,
// then one every six seconds.
func TestDeliveryBurstCountsWhatWasHandedOut(t *testing.T) {
	n := newLimitNet(t, 1, grant.DefaultLimits())
	ids := n.awayThenBack(5, 60, 5)
	if got := n.turnsOf(ids); !slices.Equal(got, ids[:5]) {
		t.Fatalf("%d handed out at once, the burst is 5", len(got))
	}
	n.advance(5)
	n.sync(n.receiver)
	if got := len(n.turnsOf(ids)); got != 5 {
		t.Fatalf("%d after five seconds", got)
	}
	n.advance(1)
	n.sync(n.receiver)
	if got := n.turnsOf(ids); !slices.Equal(got, ids[:6]) {
		t.Fatalf("%d after six seconds, want 6", len(got))
	}
}

// Messages a minute, over the last sixty seconds of handoffs.
func TestDeliveryMinuteCountsWhatWasHandedOut(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxBurst, limits.MaxMessagesPerMinute, limits.MaxTurnsPerTenMinutes = 100, 3, 100
	n := newLimitNet(t, 1, limits)
	ids := n.awayThenBack(3, 61, 3)
	if got := n.turnsOf(ids); !slices.Equal(got, ids[:3]) {
		t.Fatalf("%d handed out at once, the limit is 3 a minute", len(got))
	}
	n.advance(59)
	n.sync(n.receiver)
	if got := len(n.turnsOf(ids)); got != 3 {
		t.Fatalf("%d within one minute", got)
	}
	n.advance(2)
	n.sync(n.receiver)
	if got := n.turnsOf(ids); !slices.Equal(got, ids) {
		t.Fatalf("%d after the minute, want all 6 in order", len(got))
	}
}

// Turns in ten minutes, over the session's handoffs.
func TestDeliveryTurnsCountWhatWasHandedOut(t *testing.T) {
	limits := grant.DefaultLimits()
	limits.MaxBurst, limits.MaxMessagesPerMinute, limits.MaxTurnsPerTenMinutes = 100, 100, 6
	n := newLimitNet(t, 1, limits)
	ids := n.awayThenBack(5, 601, 5)
	if got := n.turnsOf(ids); !slices.Equal(got, ids[:6]) {
		t.Fatalf("%d handed out at once, the limit is 6 turns in ten minutes", len(got))
	}
	n.advance(599)
	n.sync(n.receiver)
	if got := len(n.turnsOf(ids)); got != 6 {
		t.Fatalf("%d within ten minutes", got)
	}
	n.advance(2)
	n.sync(n.receiver)
	if got := n.turnsOf(ids); !slices.Equal(got, ids) {
		t.Fatalf("%d after ten minutes, want all 10 in order", len(got))
	}
}

// While a sender's message is held, its next one is held behind it even when
// the windows could admit it: it pays its admission in order at handoff and
// cannot take the windows its earlier message waits for.
func TestLiveInputNeverOvertakesHeldInput(t *testing.T) {
	n := newLimitNet(t, 1, grant.DefaultLimits())
	a, b := n.senders[0], n.receiver
	n.turns.failure = "stale"
	ids := n.burst(a, 6)
	n.syncAway(b)
	n.advance(12)
	ids = append(ids, n.say(a, "behind a held one"))
	n.syncAway(b)
	for i, want := range []string{"live", "live", "live", "live", "live", string(store.RouteHeld), string(store.RouteHeld)} {
		if item, err := b.db.Inbox(t.Context(), ids[i]); err != nil || string(item.Routing) != want {
			t.Fatalf("message %d is %q, want %q: %v", i+1, item.Routing, want, err)
		}
	}
	n.turns.failure = ""
	for i, want := range []int{5, 6, 7} {
		if i > 0 {
			n.advance(6)
		}
		n.sync(b)
		if got := n.turnsOf(ids); !slices.Equal(got, ids[:want]) {
			t.Fatalf("pass %d: %d started, want the first %d in order", i+1, len(got), want)
		}
	}
}

// Third review of SLF-6621, blocking 2: a receiver without a native runtime
// reads coauthor input with peerturn inbox. Held messages are listed and say
// that no turn has started, and later mail is listed with them, not hidden
// behind them.
func TestHeldInputIsReadableAndBlocksNoLaterMail(t *testing.T) {
	n := newLimitNet(t, 1, grant.DefaultLimits())
	a, b := n.senders[0], n.receiver
	b.state.Codex = nil
	ids := n.burst(a, 8)
	n.sync(b)
	n.advance(60)
	ids = append(ids, n.say(a, "after the window"))
	n.sync(b)
	value, err := b.Dispatch(t.Context(), localipc.Request{Method: "inbox", Session: b.state.Label})
	if err != nil {
		t.Fatal(err)
	}
	page, ok := value.(InboxPage)
	if !ok {
		t.Fatalf("inbox result %T", value)
	}
	// The CLI and MCP check every page strictly; held input must pass it.
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = localipc.InformDeliveryIDs(raw); err != nil {
		t.Fatalf("the page fails the clients' check: %v", err)
	}
	if notice := localipc.HeldNotice(raw); !strings.Contains(notice, "4 message(s) above have routing \"held\"") {
		t.Fatalf("held input not explained: %q", notice)
	}
	listed := map[string]InboxMessage{}
	for _, m := range page.Messages {
		listed[m.MessageID] = m
	}
	for i, id := range ids {
		m, found := listed[id]
		want := "live"
		// Mail after the window comes behind held input of its sender
		// and is held too, but listed and readable like the rest.
		if i >= 5 {
			want = string(store.RouteHeld)
		}
		if !found || m.Routing != want {
			t.Fatalf("message %d listed %t as %q, want %q", i+1, found, m.Routing, want)
		}
	}
}
