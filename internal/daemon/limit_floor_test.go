package daemon

import (
	"testing"

	"github.com/temirlankasen/peerturn/internal/store"
)

// Review of SLF-6621, critical 1: a floor update closed one gap, the packets
// behind it met a full window, and the update's slot was committed with the
// floor applied only up to there. Messages behind the next lost sequence then
// stayed parked until the unchanged floor was announced again, days later.
func TestFloorUpdateAppliesWholeWhenTheWindowIsFull(t *testing.T) {
	start := unixNow()
	atClock(t, start)
	a, b := pairedStores(t)
	var sent []reservedPacket
	for range 10 {
		sent = append(sent, commitData(t, a, b, "behind two lost ones"))
	}
	// Sequences 1 and 8 are lost; the others arrive and wait for them.
	slot := uint64(0)
	for i, r := range sent {
		if i == 0 || i == 7 {
			continue
		}
		slot++
		if err := b.receive(t.Context(), r.Packet, slot); err != nil {
			t.Fatal(err)
		}
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	update, err := a.handshakePacket(ap, handshake{Grant: ap.Incoming, Floor: 8})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.receive(t.Context(), update, slot+1); err != nil {
		t.Fatal(err)
	}
	// Five fit the burst; the three others wait for it, none for a sequence.
	delivered, waiting := 0, 0
	for i, r := range sent {
		if i == 0 || i == 7 {
			continue
		}
		item, readErr := b.db.Inbox(t.Context(), r.Message.MessageID)
		if readErr != nil {
			t.Fatalf("sequence %d was consumed away: %v", i+1, readErr)
		}
		switch {
		case item.State == "pending" && item.Routing == "live":
			delivered++
		case item.State == "pending" && item.Routing == store.RouteHeld:
			waiting++
		default:
			t.Errorf("sequence %d still waits for a lost one: %s %q", i+1, item.State, item.Routing)
		}
	}
	if delivered != 5 || waiting != 3 {
		t.Fatalf("after the floor: %d deliverable, %d waiting for the window", delivered, waiting)
	}
}
