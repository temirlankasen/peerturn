package store

import (
	"fmt"
	"testing"
)

// holding commits one message the way the daemon does: a live message over a
// window of its grant is held. The fixture's grant takes five at once.
func holding(t *testing.T, s *Store, f *testFixture, seq uint64, now int64) Custody {
	t.Helper()
	options := f.options
	options.Now = now
	got, err := s.InboxCommit(t.Context(), InboxRequest{Packet: f.packet(t, seq), Mailbox: "mailbox_b", MailboxSeq: seq, GrantID: "grant_one", Open: options, Receipt: f.receipt, Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A held message is pending like any other: it consumes its sequence, gets a
// storage receipt, is listed, and its admission is not charged yet.
func TestOverAWindowALiveMessageIsHeldNotRefused(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	for seq := uint64(1); seq <= 7; seq++ {
		want := "receiver_stored"
		if seq > 5 {
			want = StageHeld
		}
		if got := holding(t, s, f, seq, testNow); got.Stage != want || got.Frontier != seq {
			t.Fatalf("sequence %d: %+v", seq, got)
		}
	}
	if snapshot := gcSnapshot(t, s, f); snapshot.NextSeq != 8 || len(snapshot.Pending) != 0 {
		t.Fatalf("a held message must consume its sequence: %+v", snapshot)
	}
	if got := turns(t, s); got != 5 {
		t.Fatalf("held messages were charged: %d turns", got)
	}
	listed, err := s.ListInbox(t.Context(), 25)
	if err != nil || len(listed) != 7 {
		t.Fatalf("listed %d of 7: %v", len(listed), err)
	}
	held := 0
	for _, item := range listed {
		if item.Routing == RouteHeld {
			held++
		}
	}
	if held != 2 {
		t.Fatalf("%d listed as held, want 2", held)
	}
}

// What is held occupies the link's queue like any pending message, in count
// and in bytes; a full queue refuses as before.
func TestHeldMessagesFillTheQueue(t *testing.T) {
	for name, fill := range map[string]string{
		"count": `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
INSERT INTO inbox(id,channel,grant_id,epoch,sender_seq,digest,packet,body,route,lane,state,expires_at,bytes,created_at)
SELECT 'other'||i,'other','grant_one',1,i,'d',x'',x'','held','data','pending',?,0,? FROM n`,
		"bytes": `INSERT INTO inbox(id,channel,grant_id,epoch,sender_seq,digest,packet,body,route,lane,state,expires_at,bytes,created_at)
SELECT 'other',?,'grant_one',1,1,'d',x'',x'','held','data','pending',?,?,?`,
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			f := fixture(t, s)
			args := []any{MaxQueuedMessages, testNow + 300, testNow}
			if name == "bytes" {
				args = []any{"other", testNow + 300, MaxQueuedBytes - 100, testNow}
			}
			if _, err := s.db.ExecContext(t.Context(), fill, args...); err != nil {
				t.Fatal(err)
			}
			if got := holding(t, s, f, 1, testNow); got.Stage != StageRejected || got.Reason != Backpressure {
				t.Fatalf("beside a queue full of held messages: %+v", got)
			}
		})
	}
}

// The burst at delivery is the admission bucket replayed over handoffs: five
// at once, then one every six seconds.
func TestBurstReplaysTheAdmissionBucket(t *testing.T) {
	const now = int64(10_000)
	for _, tc := range []struct {
		name   string
		handed []int64
		at     int64
		allows bool
	}{
		{"nothing handed", nil, now, true},
		{"four at once", []int64{now, now, now, now}, now, true},
		{"five at once", []int64{now, now, now, now, now}, now, false},
		{"five, then six seconds", []int64{now, now, now, now, now}, now + 6, true},
		{"five, then five seconds", []int64{now, now, now, now, now}, now + 5, false},
		{"long ago", []int64{now - 590, now - 590, now - 590, now - 590, now - 590}, now, true},
	} {
		if got := burstAllows(tc.handed, 5, tc.at); got != tc.allows {
			t.Errorf("%s: allows %t", tc.name, got)
		}
	}
}

// take hands one message to a runtime as Codex and Claude do.
func take(t *testing.T, s *Store, f *testFixture, seq uint64, now int64) Attempt {
	t.Helper()
	id := f.message.MessageID
	if seq != 1 {
		id = fmt.Sprintf("%032x", seq)
	}
	attempt, err := s.DeliveryIntent(t.Context(), id, fmt.Sprintf("%032x", 1<<40+seq), now)
	if err != nil {
		t.Fatal(err)
	}
	return attempt
}

// Fourth review of SLF-6621, blocking 2: the session's limit of automatic
// turns covers coauthor turns and responder runs together. Responder
// reservations charge the session's turn window; held input admitted at
// handoff must find it full too.
func TestHeldInputWaitsForTheSharedTurnWindow(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	for seq := uint64(1); seq <= 6; seq++ {
		holding(t, s, f, seq, testNow)
	}
	for seq := uint64(1); seq <= 5; seq++ {
		if !take(t, s, f, seq, testNow).Start {
			t.Fatalf("admitted message %d not taken", seq)
		}
	}
	// Fifteen responder runs were reserved in the same window.
	if _, err := s.db.ExecContext(t.Context(), `UPDATE sessions SET turns=20,turn_window=? WHERE turns>0`, testNow); err != nil {
		t.Fatal(err)
	}
	if attempt := take(t, s, f, 6, testNow+60); attempt.Start || attempt.State != "waiting" {
		t.Fatalf("held input started with the shared turn window full: %+v", attempt)
	}
}

// Responder runs count in the delivery window like coauthor turns.
func TestResponderRunsCountInTheDeliveryWindow(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	if _, err := s.db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO inbox(id,channel,grant_id,epoch,sender_seq,digest,packet,body,route,lane,state,expires_at,bytes,created_at)
SELECT printf('%032x',1000+i),'asks','grant_one',1,i,'d',x'',x'','responder','data','responder_started',?,0,? FROM n`, testNow+300, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO delivery_attempts(id,message_id,grant_epoch,lease_generation,state,created_at) SELECT printf('%032x',2000+sender_seq),id,1,0,'responder_started',? FROM inbox WHERE channel='asks'`, testNow); err != nil {
		t.Fatal(err)
	}
	if got := holding(t, s, f, 1, testNow+30); got.Stage != "receiver_stored" {
		t.Fatalf("admission: %+v", got)
	}
	if attempt := take(t, s, f, 1, testNow+30); attempt.Start || attempt.State != "waiting" {
		t.Fatalf("a coauthor turn started after 20 responder runs in ten minutes: %+v", attempt)
	}
}

// Behind held input of its sender a message is held too, even when the
// windows could admit it: its sender's earlier messages pay first.
func TestArrivalBehindHeldInputIsHeld(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	for seq := uint64(1); seq <= 6; seq++ {
		holding(t, s, f, seq, testNow)
	}
	if got := holding(t, s, f, 7, testNow+12); got.Stage != StageHeld {
		t.Fatalf("an arrival overtook held input at admission: %+v", got)
	}
}
