package store

import (
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/fault"
)

const (
	acceptInviteID = "AAAAAAAAAAAAAAAAAAAAAA"
	acceptClaimID  = "AAAAAAAAAAAAAAAAAAAAAQ"
	acceptDigest   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func claimRows(t *testing.T, s *Store) int {
	t.Helper()
	var rows int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM invite_claims`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// Review С3-Д2-1: the invitation's expiry is decided when the claim was
// accepted, so a claim accepted in time is consumed after the invitation
// expired. Only that decision uses the acceptance time: the claim row and the
// audit record the real time of the call.
func TestConsumeInviteAfterExpiryRecordsTheRealTime(t *testing.T) {
	s := testStore(t)
	const expires, accepted, late = 100, 99, 500
	if err := s.CreateInvite(t.Context(), acceptInviteID, expires); err != nil {
		t.Fatal(err)
	}
	s.clock = func() time.Time { return time.Unix(late, 0) }
	got, err := s.ConsumeInvite(t.Context(), acceptInviteID, acceptClaimID, acceptDigest, []byte("hello"), late, accepted)
	if err != nil || string(got) != "hello" {
		t.Fatalf("a claim accepted before expiry was refused: %q %v", got, err)
	}
	var consumedAt, auditAt int64
	if err = s.db.QueryRowContext(t.Context(), `SELECT consumed_at FROM invite_claims WHERE invite_id=?`, acceptInviteID).Scan(&consumedAt); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(t.Context(), `SELECT at FROM audit WHERE action='invite_consume' AND message_id=?`, acceptInviteID).Scan(&auditAt); err != nil {
		t.Fatal(err)
	}
	if consumedAt != late || auditAt != late {
		t.Fatalf("recorded times consumed_at=%d audit=%d, want the real time %d", consumedAt, auditAt, late)
	}
}

// A revoked invitation still refuses a claim that was accepted in time and not
// yet consumed: the acceptance time never overrides a revocation.
func TestConsumeInviteStillRefusesARevokedInvitationAfterExpiry(t *testing.T) {
	s := testStore(t)
	if err := s.CreateInvite(t.Context(), acceptInviteID, 100); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeInvite(t.Context(), acceptInviteID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConsumeInvite(t.Context(), acceptInviteID, acceptClaimID, acceptDigest, []byte("hello"), 500, 99); !fault.IsCode(err, fault.Revoked) {
		t.Fatalf("a revoked invitation consumed an accepted claim: %v", err)
	}
	if rows := claimRows(t, s); rows != 0 {
		t.Fatalf("a refused claim left %d rows", rows)
	}
}

// A claim accepted at or after the invitation's expiry is still refused.
func TestConsumeInviteStillRefusesAClaimAcceptedAfterExpiry(t *testing.T) {
	s := testStore(t)
	if err := s.CreateInvite(t.Context(), acceptInviteID, 100); err != nil {
		t.Fatal(err)
	}
	for _, accepted := range []int64{100, 101, 500} {
		if _, err := s.ConsumeInvite(t.Context(), acceptInviteID, acceptClaimID, acceptDigest, []byte("hello"), 500, accepted); !fault.IsCode(err, fault.Expired) {
			t.Fatalf("accepted at %d after expiry 100: %v", accepted, err)
		}
	}
	if rows := claimRows(t, s); rows != 0 {
		t.Fatalf("a refused claim left %d rows", rows)
	}
}
