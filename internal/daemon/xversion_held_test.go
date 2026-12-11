//go:build xversion

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/localipc"
)

func init() {
	xvScenarios["held_kept_through_downgrade"] = xvHeldKept
	xvScenarios["held_revoked_on_downgrade"] = xvHeldRevoked
}

// xvHeld is what the held scenarios carry between phases, beside facts.json.
type xvHeld struct {
	Clock    int64    `json:"clock"`
	Admitted []string `json:"admitted"`
	Held     []string `json:"held"`
	Later    string   `json:"later,omitempty"`
	Page     []string `json:"page,omitempty"`
	Cursor   string   `json:"cursor,omitempty"`
	// Wire is the inbox page this tree's daemon answered in check1.
	Wire string `json:"wire,omitempty"`
}

// Live input over a grant window is held: pending with route "held", which
// 0.2.2 never hands to a runtime. check1 holds 25 of 30 in this tree and
// keeps the inbox page its daemon answers. 0.2.2's CLI and MCP check accepts
// that page; 0.2.2 then lists the messages, hands its bound Claude session
// only the five admitted and one new message, rechecks the channel and runs
// its expiry, and leaves every held row as it was. Back in this tree the
// listing continues from the real next_cursor 0.2.2 gave inside one second,
// and Claude gets all held input in the sender's order within the grant's
// limits, over what 0.2.2 already handed.
func xvHeldKept(t *testing.T, s *xvStand) {
	if s.phase == "build" {
		facts := s.invite(600)
		s.linked()
		s.save(facts)
		return
	}
	h := s.heldFacts()
	switch s.phase {
	case "check1":
		h.Clock = s.freeze(time.Now().Unix())
		s.linked()
		s.burstTo(s.a, 30, &h)
		page, err := s.a.inbox(t.Context(), "")
		if err != nil {
			t.Fatal("check1: inbox:", safeCode(err))
		}
		raw, err := json.Marshal(page)
		if err != nil || !strings.Contains(string(raw), `"routing":"held"`) {
			t.Fatalf("check1: page %s: %v", raw, err)
		}
		h.Wire = string(raw)
	case "check2":
		// A 0.2.2 client, CLI or MCP, beside this tree's daemon.
		if ids, err := localipc.InformDeliveryIDs(json.RawMessage(h.Wire)); err != nil || len(ids) != 0 {
			t.Fatalf("check2: 0.2.2 rejects this tree's page: %v %v", ids, err)
		}
		h.Clock = s.freeze(max(time.Now().Unix(), h.Clock+6))
		value, err := s.a.inbox(t.Context(), "")
		if err != nil {
			t.Fatal("check2: inbox:", safeCode(err))
		}
		page := value.(InboxPage)
		if len(page.Messages) != 24 || page.NextCursor == "" {
			t.Fatalf("check2: 0.2.2 listed %d with cursor %q", len(page.Messages), page.NextCursor)
		}
		for _, m := range page.Messages {
			h.Page = append(h.Page, m.MessageID)
		}
		h.Cursor = page.NextCursor
		claude := s.bindClaude(s.a)
		if taken := s.take(s.a, claude); !xvSameSet(taken, h.Admitted) {
			t.Fatalf("check2: 0.2.2 handed %v, admitted were %v", taken, h.Admitted)
		}
		h.Later = s.send(s.b, s.a, "after the downgrade")
		s.must(s.sync(s.b), s.sync(s.a), s.sync(s.a))
		if err = s.a.db.Expire(t.Context(), unixNow()); err != nil {
			t.Fatal("check2: expiry:", safeCode(err))
		}
		if taken := s.take(s.a, claude); !slices.Equal(taken, []string{h.Later}) {
			t.Fatalf("check2: 0.2.2 handed %v after the new message", taken)
		}
		s.stillHeld(h.Held)
	case "check3":
		clock := s.freeze(max(time.Now().Unix(), h.Clock+1))
		s.stillHeld(h.Held)
		var want []string
		for _, id := range append(slices.Clone(h.Admitted), h.Held...) {
			if !slices.Contains(h.Page, id) && !slices.Contains(h.Admitted, id) {
				want = append(want, id)
			}
		}
		slices.Sort(want)
		if rest := s.listed(s.a, h.Cursor); !slices.Equal(rest, want) {
			t.Fatalf("check3: after 0.2.2's cursor the listing is %v, want %v", rest, want)
		}
		claude := s.bindClaude(s.a)
		var taken []string
		at := map[string]int64{}
		// Within the minute the relay accepts, enough is taken that the rest
		// and b's next message fit one inbox page for the exchange.
		clock = s.takeHeld(claude, clock, time.Now().Unix()+50, 3, &taken, at)
		if len(taken) < 3 {
			t.Fatalf("check3: Claude got %v within the relay's minute", taken)
		}
		// The link still works both ways; what b sends now is held behind
		// its earlier input and comes after it.
		s.exchange()
		s.takeHeld(claude, clock+6, clock+40*60, len(h.Held), &taken, at)
		if len(taken) < len(h.Held) || !slices.Equal(taken[:len(h.Held)], h.Held) {
			t.Fatalf("check3: Claude got %v, want the held ones in order %v", taken, h.Held)
		}
		// Each ten minutes hold at most the turn limit, 0.2.2's six included.
		limit := grant.DefaultLimits().MaxTurnsPerTenMinutes
		for _, id := range taken {
			window := uint64(0)
			if h.Clock > at[id]-600 {
				window = uint64(len(h.Admitted) + 1)
			}
			for _, other := range taken {
				if at[other] <= at[id] && at[other] > at[id]-600 {
					window++
				}
			}
			if window > limit {
				t.Fatalf("check3: %d turns within ten minutes at %d", window, at[id])
			}
		}
	}
	s.saveHeld(h)
}

// A revocation by 0.2.2 quarantines held input like any pending message, and
// this tree neither hands it out nor waits for it: a new link to the same
// session works at once.
func xvHeldRevoked(t *testing.T, s *xvStand) {
	if s.phase == "build" {
		facts := s.invite(600)
		s.linked()
		s.save(facts)
		return
	}
	h := s.heldFacts()
	switch s.phase {
	case "check1":
		h.Clock = s.freeze(time.Now().Unix())
		s.linked()
		s.burstTo(s.a, 8, &h)
	case "check2":
		g, err := s.a.incomingGrant(s.a.state.Peers[peerID(s.b.state.Chain)])
		if err != nil {
			t.Fatal("check2:", safeCode(err))
		}
		s.call(s.a, localipc.Request{Method: "revoke", GrantID: g.GrantID}, nil)
		s.quarantined(append(slices.Clone(h.Admitted), h.Held...))
	case "check3":
		s.quarantined(h.Held)
		// The field is this tree's; the file also compiles into 0.2.2.
		if raw, err := json.Marshal(s.a.peers()); err != nil || strings.Contains(string(raw), "held_by_limit") {
			t.Fatalf("check3: quarantined input still counted as held: %s %v", raw, err)
		}
		s.invite(600)
		s.exchange()
	}
	s.saveHeld(h)
}

// takeHeld lets Claude take what it is offered every six seconds from clock
// until want started or the clock passed end, and returns the clock. When no
// relay request follows, the clock may run past the minute the relay accepts
// as far as the turn window needs.
func (s *xvStand) takeHeld(instance string, clock, end int64, want int, taken *[]string, at map[string]int64) int64 {
	s.t.Helper()
	for ; len(*taken) < want && clock <= end; clock += 6 {
		clockFrozen.Store(clock)
		for _, id := range s.take(s.a, instance) {
			*taken = append(*taken, id)
			at[id] = clock
		}
	}
	return clock - 6
}

// burstTo sends count messages from b to a at one second; the burst of five
// is admitted and the rest held.
func (s *xvStand) burstTo(d *Daemon, count int, h *xvHeld) {
	s.t.Helper()
	var ids []string
	for i := range count {
		ids = append(ids, s.send(s.b, d, fmt.Sprintf("burst %d", i)))
	}
	s.must(s.sync(s.b), s.sync(d), s.sync(d))
	h.Admitted, h.Held = ids[:5], ids[5:]
	for i, id := range ids {
		item, err := d.db.Inbox(s.t.Context(), id)
		want := "live"
		if i >= 5 {
			want = "held"
		}
		if err != nil || item.State != "pending" || string(item.Routing) != want {
			s.t.Fatalf("%s: burst message %d is %+v, want pending %s: %v", s.phase, i, item, want, err)
		}
	}
}

// stillHeld checks that held input is still pending and held, whatever ran.
func (s *xvStand) stillHeld(ids []string) {
	s.t.Helper()
	for _, id := range ids {
		if item, err := s.a.db.Inbox(s.t.Context(), id); err != nil || item.State != "pending" || item.Routing != "held" {
			s.t.Fatalf("%s: a held message is now %s %s: %v", s.phase, item.State, item.Routing, err)
		}
	}
}

func (s *xvStand) quarantined(ids []string) {
	s.t.Helper()
	for _, id := range ids {
		if item, err := s.a.db.Inbox(s.t.Context(), id); err != nil || item.State != "quarantined" {
			s.t.Fatalf("%s: after the revocation a message is %s: %v", s.phase, item.State, err)
		}
	}
}

func (s *xvStand) heldFacts() xvHeld {
	s.t.Helper()
	var h xvHeld
	raw, err := os.ReadFile(filepath.Join(s.dir, "held.json"))
	if err == nil {
		err = json.Unmarshal(raw, &h)
	}
	if err != nil && (s.phase != "check1" || !os.IsNotExist(err)) {
		s.t.Fatal("held facts:", err)
	}
	return h
}

func (s *xvStand) saveHeld(h xvHeld) {
	s.t.Helper()
	raw, err := json.Marshal(h)
	if err == nil {
		err = os.WriteFile(filepath.Join(s.dir, "held.json"), raw, 0o600)
	}
	if err != nil {
		s.t.Fatal(err)
	}
}

// freeze sets the daemon clock, which must stay within the minute the relay
// accepts signed requests ahead of its own.
func (s *xvStand) freeze(at int64) int64 {
	s.t.Helper()
	if at > time.Now().Unix()+55 {
		s.t.Fatalf("%s: the stand needs the clock at %d, too far ahead of the relay", s.phase, at)
	}
	clockFrozen.Store(at)
	s.t.Cleanup(func() { clockFrozen.Store(0) })
	return at
}

func (s *xvStand) send(from, to *Daemon, body string) string {
	s.t.Helper()
	var receipt struct {
		MessageID string `json:"message_id"`
	}
	s.call(from, localipc.Request{Method: "send", Peer: peerID(to.state.Chain), Kind: "coauthor", Body: body}, &receipt)
	return receipt.MessageID
}

func (s *xvStand) listed(d *Daemon, cursor string) []string {
	s.t.Helper()
	page, err := d.inbox(s.t.Context(), cursor)
	if err != nil {
		s.t.Fatalf("%s: inbox: %s", s.phase, safeCode(err))
	}
	ids := []string{}
	for _, m := range page.(InboxPage).Messages {
		ids = append(ids, m.MessageID)
	}
	return ids
}

// bindClaude binds a Claude session whose socket path lies inside the root;
// the daemon only compares it and never connects.
func (s *xvStand) bindClaude(d *Daemon) string {
	s.t.Helper()
	r := localipc.Request{Method: "adapter.open", NativeSession: "11111111-1111-4111-8111-111111111111", NativeSocket: filepath.Join(s.dir, "claude.sock"), RuntimeVersion: "2.1.306", Provider: "gateway"}
	var opened, challenged map[string]string
	s.call(d, r, &opened)
	s.call(d, localipc.Request{Method: "adapter.challenge", NativeSocket: r.NativeSocket}, &challenged)
	s.call(d, localipc.Request{Method: "adapter.confirm", NativeSession: r.NativeSession, Instance: opened["instance"], Nonce: challenged["nonce"]}, nil)
	return opened["instance"]
}

// take has the bound session accept every live message it is offered now.
func (s *xvStand) take(d *Daemon, instance string) []string {
	s.t.Helper()
	taken := []string{}
	for {
		var event adapterEvent
		s.call(d, localipc.Request{Method: "adapter.poll", Instance: instance}, &event)
		if event.Type != "live" {
			return taken
		}
		r := localipc.Request{Method: "adapter.authorize", Instance: instance, MessageID: event.MessageID, AttemptID: event.AttemptID}
		s.call(d, r, nil)
		digest := sha256.Sum256([]byte(event.Text))
		r.Method, r.Outcome, r.Nonce = "adapter.result", "accepted", hex.EncodeToString(digest[:])
		s.call(d, r, nil)
		taken = append(taken, event.MessageID)
	}
}

func xvSameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
