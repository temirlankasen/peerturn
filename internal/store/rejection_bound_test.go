package store

import (
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
)

func TestRejectedPairsKeepBoundedSparseEvidence(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	g := grant.Grant{Version: 1, GrantID: "grant_inform", Issuer: f.recipient.cert.Binding, Subject: f.sender.cert.Binding, Scope: grant.Inform, GrantEpoch: 1, NotBefore: testNow - 5, ExpiresAt: testNow + 600, Limits: grant.DefaultLimits()}
	signed, err := grant.Issue(g, f.recipient.key)
	if err != nil {
		t.Fatal(err)
	}
	f.options.SignedGrant = signed
	f.message.GrantID, f.message.GrantHash = g.GrantID, grant.Hash(signed)
	if err = s.InstallGrant(t.Context(), f.options); err != nil {
		t.Fatal(err)
	}
	for slot := uint64(1); slot <= 100; slot++ {
		seq := slot + 1
		if slot%2 == 0 {
			seq = slot - 1
		}
		got, err := s.InboxCommit(t.Context(), InboxRequest{Packet: f.packet(t, seq), Mailbox: "mailbox_b", MailboxSeq: slot, GrantID: g.GrantID, Open: f.options, Receipt: f.receipt})
		if err != nil || got.Stage != "rejected" || got.Frontier != slot {
			t.Fatalf("paired scope refusal %d: %+v %v", seq, got, err)
		}
	}
	var sparse, used int
	if err := s.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM dedup WHERE channel IS NOT NULL),control_used FROM grants WHERE id=?`, g.GrantID).Scan(&sparse, &used); err != nil {
		t.Fatal(err)
	}
	if sparse != 0 || used != 5 {
		t.Fatalf("unbounded/unmetered refusal: sparse=%d used=%d", sparse, used)
	}
}

func TestRejectedPromotionDoesNotRemainPending(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	// A continuation of a conversation this side never had can be parked, but
	// its promotion is refused for good.
	f.message.ParentID, f.message.Hop = strings.Repeat("c", 32), 1
	commitOne(t, s, f, 2)
	f.message.ParentID, f.message.Hop = "", 0
	commitOne(t, s, f, 1)
	results, err := s.RecheckParked(t.Context(), InboxRequest{Mailbox: "mailbox_b", GrantID: "grant_one", Open: f.options, Receipt: f.receipt})
	if err != nil || len(results) != 1 || results[0].Stage != "rejected" || results[0].Reason != fault.ScopeDenied {
		t.Fatalf("rejected promotion: %+v %v", results, err)
	}
	snapshot := gcSnapshot(t, s, f)
	if snapshot.NextSeq != 3 || len(snapshot.Pending) != 0 {
		t.Fatalf("rejected promotion leaked parked evidence: %+v", snapshot)
	}
}

// A promotion a window cannot take yet is held: refusing it lost a message the
// sender already held a storage receipt for. It pays its admission once, when
// a runtime takes it and admission's windows allow, and only after the
// earlier message of its sender.
func TestPromotionOverAFullWindowIsHeld(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	commitOne(t, s, f, 2)
	commitOne(t, s, f, 1)
	if _, err := s.db.ExecContext(t.Context(), `UPDATE grants SET burst=5,burst_start=? WHERE id='grant_one'`, testNow); err != nil {
		t.Fatal(err)
	}
	results, err := s.RecheckParked(t.Context(), InboxRequest{Mailbox: "mailbox_b", GrantID: "grant_one", Open: f.options, Receipt: f.receipt})
	if err != nil || len(results) != 1 || results[0].Stage != StageHeld || results[0].Reason != fault.BudgetExceeded {
		t.Fatalf("promotion over the burst: %+v %v", results, err)
	}
	if snapshot := gcSnapshot(t, s, f); snapshot.NextSeq != 3 || len(snapshot.Pending) != 0 {
		t.Fatalf("a held promotion must consume its sequence: %+v", snapshot)
	}
	second := "00000000000000000000000000000002"
	if item, err := s.Inbox(t.Context(), second); err != nil || item.State != "pending" || item.Routing != RouteHeld {
		t.Fatalf("held: %+v %v", item, err)
	}
	if attempt, err := s.DeliveryIntent(t.Context(), second, strings.Repeat("d", 32), testNow); err != nil || attempt.Start || attempt.State != "waiting" {
		t.Fatalf("held input overtook the earlier message: %+v %v", attempt, err)
	}
	before := turns(t, s)
	if attempt, err := s.DeliveryIntent(t.Context(), f.message.MessageID, strings.Repeat("e", 32), testNow); err != nil || !attempt.Start {
		t.Fatalf("message 1 not taken: %+v %v", attempt, err)
	}
	// Admission's burst is still spent: held input waits for its token.
	if attempt, err := s.DeliveryIntent(t.Context(), second, strings.Repeat("f", 32), testNow); err != nil || attempt.Start || attempt.State != "waiting" {
		t.Fatalf("held input was admitted over the burst: %+v %v", attempt, err)
	}
	if attempt, err := s.DeliveryIntent(t.Context(), second, strings.Repeat("f", 32), testNow+6); err != nil || !attempt.Start {
		t.Fatalf("message 2 not taken when its token returned: %+v %v", attempt, err)
	}
	if item, err := s.Inbox(t.Context(), second); err != nil || item.Routing != "live" || turns(t, s) != before+1 {
		t.Fatalf("taken held input: %+v %v, turns %d after %d", item, err, turns(t, s), before)
	}
}

func turns(t *testing.T, s *Store) int {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(turns),0) FROM sessions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
