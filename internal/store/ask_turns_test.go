package store

import (
	"fmt"
	"testing"

	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

// sharedTurns is a link that outlasts its ten-minute window: three automatic
// turns in ten minutes, one message at once, grants and messages valid for
// most of an hour, and a return grant for responder notices.
func sharedTurns(t *testing.T) (*Store, *testFixture) {
	t.Helper()
	s := testStore(t)
	limits := grant.DefaultLimits()
	limits.MaxTurnsPerTenMinutes, limits.MaxBurst = 3, 1
	f := fixtureWith(t, s, limits, testNow+3000, testNow+2900)
	installReturnGrant(t, s, f)
	return s, f
}

// arrive commits one message of kind at now the way the daemon does: live
// input over a window is held.
func arrive(t *testing.T, s *Store, f *testFixture, seq uint64, kind protocol.Kind, now int64) Custody {
	t.Helper()
	f.message.Kind = kind
	options := f.options
	options.Now = now
	got, err := s.InboxCommit(t.Context(), InboxRequest{Packet: f.packet(t, seq), Mailbox: "mailbox_b", MailboxSeq: seq, GrantID: "grant_one", Open: options, Receipt: f.receipt, Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func askAt(f *testFixture, seq uint64, now int64) AskAdmission {
	id := f.message.MessageID
	if seq != 1 {
		id = fmt.Sprintf("%032x", seq)
	}
	return AskAdmission{MessageID: id, NotificationGrantID: "grant_reverse", Parent: f.recipient.cert.Binding,
		ParentContext: []byte("verified-native-context"), Now: now}
}

// Fifth review of SLF-6621: the session's limit of automatic turns holds
// coauthor turns and responder runs together over the last ten minutes. Turns
// handed out to the limit refuse the next ask, though the fixed window that
// charged them already ended; once the oldest leaves the ten minutes the ask
// is reserved, its own attempt written before the reservation counted once.
func TestAskWaitsForTurnsHandedOutInTheLastTenMinutes(t *testing.T) {
	s, f := sharedTurns(t)
	for i, want := range []string{"receiver_stored", StageHeld, StageHeld} {
		if got := arrive(t, s, f, uint64(i+1), protocol.Coauthor, testNow); got.Stage != want {
			t.Fatalf("message %d: %+v", i+1, got)
		}
	}
	// Ten minutes on the fixed window is new: the live one was charged in
	// the old one, the held ones are charged as they are handed out.
	t1 := testNow + 600
	for i, seq := range []uint64{1, 2, 3} {
		if !take(t, s, f, seq, t1+6*int64(i)).Start {
			t.Fatalf("message %d not handed out", seq)
		}
	}
	if got := arrive(t, s, f, 4, protocol.Ask, t1+18); got.Stage != "receiver_stored" {
		t.Fatalf("ask: %+v", got)
	}
	a := askAt(f, 4, t1+18)
	if err := s.CheckAskAdmission(t.Context(), a); !fault.IsCode(err, fault.BudgetExceeded) {
		t.Fatalf("an ask passed admission after three turns in ten minutes: %v", err)
	}
	attempt := take(t, s, f, 4, t1+18)
	r := reservationFromAdmission(a)
	r.AttemptID = attempt.ID
	if _, err := s.ReserveAsk(t.Context(), r); !fault.IsCode(err, fault.BudgetExceeded) {
		t.Fatalf("a fourth turn was reserved within ten minutes: %v", err)
	}
	r.Now = t1 + 601
	reserveAsk(t, s, r)
}

// The other order: a reserved ask is a turn of the session, and live and held
// input handed out after it wait for the same ten minutes.
func TestInputWaitsForAReservedAsk(t *testing.T) {
	s, f := sharedTurns(t)
	if got := arrive(t, s, f, 1, protocol.Ask, testNow); got.Stage != "receiver_stored" {
		t.Fatalf("ask: %+v", got)
	}
	a := askAt(f, 1, testNow)
	if err := s.CheckAskAdmission(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	r := reservationFromAdmission(a)
	r.AttemptID = take(t, s, f, 1, testNow).ID
	reserveAsk(t, s, r)
	for i, at := range []int64{testNow + 6, testNow + 12} {
		if got := arrive(t, s, f, uint64(i+2), protocol.Coauthor, at); got.Stage != "receiver_stored" {
			t.Fatalf("message %d: %+v", i+2, got)
		}
	}
	if got := arrive(t, s, f, 4, protocol.Coauthor, testNow+12); got.Stage != StageHeld {
		t.Fatalf("message 4: %+v", got)
	}
	for i, seq := range []uint64{2, 3} {
		if !take(t, s, f, seq, testNow+12+6*int64(i)).Start {
			t.Fatalf("message %d not handed out", seq)
		}
	}
	if attempt := take(t, s, f, 4, testNow+24); attempt.Start || attempt.State != "waiting" {
		t.Fatalf("held input started as a fourth turn in ten minutes: %+v", attempt)
	}
	if !take(t, s, f, 4, testNow+601).Start {
		t.Fatal("held input still waits after the ask left the ten minutes")
	}
}
