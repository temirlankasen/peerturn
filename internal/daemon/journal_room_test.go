package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/invite"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/store"
)

func journalSize(t *testing.T, d *Daemon) int {
	t.Helper()
	raw, err := codec.Canonical(d.state)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw)
}

// padJournal grows d's journal to a plaintext of exactly size bytes with a
// finished invitation that nothing serves or prunes.
func padJournal(t *testing.T, d *Daemon, size int) *issuedInvite {
	t.Helper()
	pad := &issuedInvite{Sent: true, ClaimDigest: "a", Descriptor: invite.Descriptor{ExpiresAt: unixNow() + 3600}}
	d.state.Issued["pad"] = pad
	pad.ClaimDigest = strings.Repeat("a", 1+size-journalSize(t, d))
	return pad
}

// Second review, finding 3: the writer bounded the plaintext and the loader the
// sealed file, so a journal just under the limit was written and never opened
// again. Whatever is saved must open; one byte more is refused and the
// previous journal stays.
func TestTheLargestSavedJournalOpens(t *testing.T) {
	a, _ := pairedStores(t)
	probe, err := a.sealer.Seal(journalAAD, []byte("probe"))
	if err != nil {
		t.Fatal(err)
	}
	pad := padJournal(t, a, journalLimit-(len(probe)-len("probe")))
	if err = a.save(); err != nil {
		t.Fatalf("a journal whose file is exactly at the limit was refused: %v", err)
	}
	largest := len(pad.ClaimDigest)
	pad.ClaimDigest += "a"
	err = a.save()
	saved, loadErr := loadState(a.options.StateDir, a.sealer)
	if loadErr != nil {
		t.Fatalf("the saved journal does not open (save of one more byte: %v): %v", err, loadErr)
	}
	if !fault.IsCode(err, store.Backpressure) || len(saved.Issued["pad"].ClaimDigest) != largest {
		t.Fatalf("one byte over the limit: err=%v kept=%d want=%d", err, len(saved.Issued["pad"].ClaimDigest), largest)
	}
}

// Without room a new invitation or join is refused before anything changes, and
// the link that already works keeps delivering both ways. The same run checks
// that one exchange grows the journal by less than its reserve.
func TestAFullJournalRefusesNewWorkAndKeepsTheLink(t *testing.T) {
	key := routingKey(t)
	relay := newRelayFixture(t, key)
	a := openRecoveryDaemon(t, relay, key)
	b := openRecoveryDaemon(t, relay, routingKey(t))
	if _, err := a.createInvite(t.Context(), localipc.Request{}); err != nil {
		t.Fatal(err)
	}
	var issued *issuedInvite
	for _, entry := range a.state.Issued {
		issued = entry
	}
	before := journalSize(t, a)
	if _, err := b.join(t.Context(), issued.URL); err != nil {
		t.Fatal(err)
	}
	joined := journalSize(t, b)
	ab, ba := peerID(b.state.Chain), peerID(a.state.Chain)
	pairing, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := syncFixturePair(pairing, func() bool {
		return a.state.Peers[ab] != nil && a.state.Peers[ab].connected() && b.state.Peers[ba].connected()
	}, a.Sync, b.Sync); err != nil {
		t.Fatal(err)
	}
	if grownA, grownB := journalSize(t, a)-before, journalSize(t, b)-joined; grownA > exchangeReserve || grownB > exchangeReserve {
		t.Fatalf("an exchange grew the journals by %d and %d bytes, over the reserve of %d", grownA, grownB, exchangeReserve)
	}
	other := recoveryLink(t, a, b)
	padJournal(t, a, journalLimit-journalHeadroom/2)
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	invites, joins := len(a.state.Issued), len(a.state.Joining)
	_, inviteErr := a.createInvite(t.Context(), localipc.Request{})
	_, joinErr := a.join(t.Context(), other)
	for name, err := range map[string]error{"invite": inviteErr, "join": joinErr} {
		var refusal *localipc.Error
		if !errors.As(err, &refusal) || refusal.Code != "backpressure" {
			t.Fatalf("%s without room: %v", name, err)
		}
	}
	if len(a.state.Issued) != invites || len(a.state.Joining) != joins || a.persistenceFailed {
		t.Fatalf("a refusal changed state: issued=%d joining=%d failed=%t", len(a.state.Issued), len(a.state.Joining), a.persistenceFailed)
	}
	for _, link := range []struct {
		from, to *Daemon
		peer     string
		body     string
	}{{a, b, ab, "still sending"}, {b, a, ba, "still receiving"}} {
		if _, err := link.from.Dispatch(t.Context(), localipc.Request{Method: "send", Session: link.from.state.Label, Peer: link.peer, Kind: "coauthor", Body: link.body}); err != nil {
			t.Fatal(link.body, ": ", err)
		}
		if err := link.to.Sync(t.Context()); err != nil {
			t.Fatal(link.body, ": ", err)
		}
		if got := inboxBodies(t, link.to); len(got) != 1 || got[0] != link.body {
			t.Fatalf("%s: inbox=%v", link.body, got)
		}
	}
}
