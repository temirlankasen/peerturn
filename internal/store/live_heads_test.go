package store

import (
	"slices"
	"testing"
)

// Fourth review of SLF-6621, blocking 3: a runtime's selection holds the
// head of each channel only, so the waiting input of one sender cannot fill
// a page and hide another sender's mail, and a walk continues past a page.
func TestLiveHeadsHoldOneMessagePerChannel(t *testing.T) {
	s := testStore(t)
	f := fixture(t, s)
	// Five live and two held messages of the fixture's channel.
	for seq := uint64(1); seq <= 7; seq++ {
		holding(t, s, f, seq, testNow)
	}
	insert := `INSERT INTO inbox(id,channel,grant_id,epoch,sender_seq,digest,packet,body,route,lane,state,expires_at,bytes,created_at) VALUES(?,?,'grant_one',1,?,'d',x'',x'',?,'data',?,?,0,?)`
	for _, row := range []struct {
		id, channel  string
		seq          uint64
		route, state string
		expires, at  int64
	}{
		// The first of another channel was handed out; its third arrived
		// before its second, so the second is the head though younger.
		{"other1", "other", 1, "live", "intent", testNow + 300, testNow - 40},
		{"other3", "other", 3, "held", "pending", testNow + 300, testNow - 30},
		{"other2", "other", 2, "live", "pending", testNow + 300, testNow - 10},
		// A channel with held input only: its head is held.
		{"third1", "third", 1, "held", "pending", testNow + 300, testNow - 20},
		// Expired input is no head and holds up nothing behind it.
		{"fourth1", "fourth", 1, "live", "pending", testNow, testNow - 50},
		{"fourth2", "fourth", 2, "live", "pending", testNow + 300, testNow - 5},
		// Other routes are never live input.
		{"fifth1", "fifth", 1, "inbox_no_wake", "pending", testNow + 300, testNow - 60},
	} {
		if _, err := s.db.ExecContext(t.Context(), insert, row.id, row.channel, row.seq, row.route, row.state, row.expires, row.at); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"third1", "other2", "fourth2", f.message.MessageID}
	var walked []string
	var after LiveCursor
	for page := 1; ; page++ {
		items, next, err := s.NativeLiveHeads(t.Context(), after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) == 0 {
			break
		}
		if page > len(want) {
			t.Fatalf("the walk does not end: %v", walked)
		}
		walked = append(walked, items[0].MessageID)
		after = next
	}
	if !slices.Equal(walked, want) {
		t.Fatalf("walked %v, want %v", walked, want)
	}
	all, _, err := s.NativeLiveHeads(t.Context(), LiveCursor{}, 100)
	if err != nil || len(all) != len(want) {
		t.Fatalf("one page holds %d heads, want %d: %v", len(all), len(want), err)
	}
	// Claude reads bodies: only the fixture's channel has real ones.
	if _, err = s.db.ExecContext(t.Context(), `DELETE FROM inbox WHERE channel IN ('other','third','fourth','fifth')`); err != nil {
		t.Fatal(err)
	}
	entries, _, err := s.LiveHeads(t.Context(), LiveCursor{}, 100)
	if err != nil || len(entries) != 1 || entries[0].MessageID != f.message.MessageID {
		t.Fatalf("Claude's heads %+v: %v", entries, err)
	}
}
