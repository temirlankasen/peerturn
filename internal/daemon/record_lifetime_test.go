package daemon

import (
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

// recordRow is one record that releasing parked mail or accepting a control
// packet depends on: the latest moment a valid packet can still need it, and
// whether the record is still usable at a given moment after the routine
// that deletes it has run.
type recordRow struct {
	name   string
	latest int64
	usable func(t *testing.T, at int64) bool
}

// The rule behind review С1 and С1-Д1: a record lives at least as long as
// the latest valid packet that needs it. Every row runs its deleting routine
// one second before that packet expires; the record must still be usable.
// The lifetime table in the delivery report lists these rows.
func TestRecordsOutliveTheirLatestPacket(t *testing.T) {
	for _, build := range []func(*testing.T, int64) recordRow{
		claimWithHelloRow, claimWithoutHelloRow, unsentHelloRow, joinAwaitingHelloRow, unsentAnswerRow,
		parkedMessageRow, incomingGrantRow, priorGrantRow,
	} {
		start := time.Now().Unix()
		row := build(t, start)
		t.Run(row.name, func(t *testing.T) {
			if !row.usable(t, row.latest-1) {
				t.Fatalf("record gone at %d, before its latest packet expires at %d", row.latest-1, row.latest)
			}
		})
		clockFrozen.Store(0)
	}
}

// The claimant's answer to a hello is built when it fetches the hello, as late
// as that hello expires, and lives a message lifetime of its own. The claim
// has to outlive the real answer to the real latest hello: the hello of a
// claim accepted in the invitation's last second, taken in its last second.
func claimWithHelloRow(t *testing.T, start int64) recordRow {
	a, b, _ := claimedRelink(t, start)
	hello := lastSecondHello(t, a, b)
	answer := answerAtLastSecond(t, b, hello)
	a.state.Issued["relink"].Response = &hello
	return recordRow{"sent invitation awaiting the answer", answer.Header.ExpiresAt, issuedUsable(a, "relink")}
}

// A claim is accepted before its invitation expires, so its hello is built by
// then even when the record of it is gone, and the answer ends within two
// message lifetimes after.
func claimWithoutHelloRow(t *testing.T, start int64) recordRow {
	a, b, _ := claimedRelink(t, start)
	answer := answerAtLastSecond(t, b, lastSecondHello(t, a, b))
	a.state.Issued["relink"].Response = nil
	return recordRow{"sent invitation without its hello on record", answer.Header.ExpiresAt, issuedUsable(a, "relink")}
}

// The hello of a claim accepted in the invitation's last second may still be
// unsent after the invitation expires; it is sent, and its record kept, until
// the hello itself expires. The row runs the sync that sends it, which is
// what would end the invitation, before the maintenance that deletes it.
func unsentHelloRow(t *testing.T, start int64) recordRow {
	a, _, entry := unsentClaim(t, start)
	return recordRow{"accepted claim with its hello unsent", entry.Response.Header.ExpiresAt, func(t *testing.T, at int64) bool {
		atClock(t, at)
		// The relay is offline, so the sync fails and keeps the record; only a
		// verdict that the invitation expired would end it.
		if err := a.syncInvites(t.Context()); err == nil {
			t.Fatal("the offline relay accepted the hello")
		}
		if err := a.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		return a.state.Issued[entry.Descriptor.InviteID] != nil
	}}
}

// The inviter's hello is built before the invitation expires and lives a
// message lifetime. The row runs the onboarding sync as well as maintenance,
// since the sync is what could make the join terminal.
func joinAwaitingHelloRow(t *testing.T, start int64) recordRow {
	a, b, _ := claimedRelink(t, start)
	// The fixture's join is enrolled; the flag keeps the sync off the relay.
	b.state.Enrolled = true
	hello := lastSecondHello(t, a, b)
	return recordRow{"join awaiting the inviter's hello", hello.Header.ExpiresAt, func(t *testing.T, at int64) bool {
		atClock(t, at)
		// An expired join is the record's end, not a failure of the sync.
		if err := b.syncJoins(t.Context()); err != nil && !fault.IsCode(err, fault.Expired) {
			t.Fatal(err)
		}
		if err := b.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		return b.state.Joining["relink"] != nil
	}}
}

// lastSecondHello is the latest hello a claim can get: built by a in the last
// second its invitation is valid.
func lastSecondHello(t *testing.T, a, b *Daemon) protocol.EncryptedPacket {
	t.Helper()
	atClock(t, a.state.Issued["relink"].Descriptor.ExpiresAt-1)
	return relinkHello(t, a, b)
}

// answerAtLastSecond is what b builds when it takes the hello in the last
// second the hello is valid.
func answerAtLastSecond(t *testing.T, b *Daemon, hello protocol.EncryptedPacket) protocol.EncryptedPacket {
	t.Helper()
	atClock(t, hello.Header.ExpiresAt-1)
	if err := b.receive(t.Context(), hello, 1); err != nil {
		t.Fatal(err)
	}
	if b.state.Joining["relink"].Ack == nil {
		t.Fatal("the inviter's hello produced no answer")
	}
	return *b.state.Joining["relink"].Ack
}

// An answer not yet handed to the relay is resent until it expires.
func unsentAnswerRow(t *testing.T, start int64) recordRow {
	_, b, hello := claimedRelink(t, start)
	if err := b.receive(t.Context(), hello, 1); err != nil {
		t.Fatal(err)
	}
	j := b.state.Joining["relink"]
	if j.Ack == nil || j.AckSent {
		t.Fatal("no unsent answer")
	}
	return recordRow{"join holding its unsent answer", j.Ack.Header.ExpiresAt, joiningUsable(b, "relink")}
}

// A parked message stays releasable for its whole lifetime.
func parkedMessageRow(t *testing.T, start int64) recordRow {
	a, b, _ := claimedRelink(t, start)
	data := commitData(t, b, a, "parked")
	if err := a.receive(t.Context(), data.Packet, 1); err != nil {
		t.Fatal(err)
	}
	return recordRow{"parked message", data.Packet.Header.ExpiresAt, func(t *testing.T, at int64) bool {
		atClock(t, at)
		if err := a.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, parked, err := a.db.ParkedAtOrBelow(t.Context(), b.cert.Binding, a.cert.Binding, 2)
		if err != nil {
			t.Fatal(err)
		}
		return parked
	}}
}

// No packet outlives the grant it is sealed under: data, an update and a
// hello under a grant that ends in an hour all end with it.
func incomingGrantRow(t *testing.T, start int64) recordRow {
	atClock(t, start)
	a, b := pairedStores(t)
	ap, bp := a.state.Peers[peerID(b.state.Chain)], b.state.Peers[peerID(a.state.Chain)]
	short := issueGrantFor(t, a, b, start+3600)
	ap.Incoming, bp.Outgoing = short, short
	latest := int64(0)
	for _, build := range []func() (protocol.EncryptedPacket, error){
		func() (protocol.EncryptedPacket, error) {
			r, err := b.makePacket(peerID(a.state.Chain), bp, protocol.Coauthor, "under a short grant", nil)
			return r.Packet, err
		},
		func() (protocol.EncryptedPacket, error) {
			return b.handshakePacket(bp, handshake{Grant: bp.Incoming, Floor: 1})
		},
		func() (protocol.EncryptedPacket, error) { return b.handshakePacket(bp, handshake{Hello: true}) },
	} {
		packet, err := build()
		if err != nil {
			t.Fatal(err)
		}
		latest = max(latest, packet.Header.ExpiresAt)
	}
	return recordRow{"incoming grant under its packets", latest, grantUsable(a, b, short)}
}

// A renewal keeps the grant it replaces; the next renewal, which drops it,
// comes only when the new grant is half spent, after the old one expired.
func priorGrantRow(t *testing.T, start int64) recordRow {
	atClock(t, start)
	a, b := pairedStores(t)
	old := shortenGrant(t, b, a)
	bp := b.state.Peers[peerID(a.state.Chain)]
	packet, err := b.makePacket(peerID(a.state.Chain), bp, protocol.Coauthor, "sealed before the renewal", nil)
	if err != nil {
		t.Fatal(err)
	}
	ap := a.state.Peers[peerID(b.state.Chain)]
	if err = a.renewLink(t.Context(), ap, ap.Incoming); err != nil || ap.PriorIncoming != old {
		t.Fatalf("renewal did not keep the prior grant: %v", err)
	}
	return recordRow{"prior grant after a renewal", packet.Packet.Header.ExpiresAt, func(t *testing.T, at int64) bool {
		atClock(t, at)
		if err := a.renewLink(t.Context(), ap, ap.Incoming); err != nil {
			t.Fatal(err)
		}
		return ap.incomingFor(grant.Hash(old)) == old && grantUsable(a, b, old)(t, at)
	}}
}

// The row closures take the subtest's t, so a failure inside one is reported
// by that subtest rather than by its parent.
func issuedUsable(d *Daemon, id string) func(*testing.T, int64) bool {
	return func(t *testing.T, at int64) bool {
		atClock(t, at)
		if err := d.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		return d.state.Issued[id] != nil
	}
}

func joiningUsable(d *Daemon, id string) func(*testing.T, int64) bool {
	return func(t *testing.T, at int64) bool {
		atClock(t, at)
		if err := d.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		return d.state.Joining[id] != nil
	}
}

// grantUsable says whether a's grant to b still verifies at a moment.
func grantUsable(a, b *Daemon, signed string) func(*testing.T, int64) bool {
	return func(_ *testing.T, at int64) bool {
		_, err := grant.Verify(signed, a.cert, b.cert, 1, at)
		return err == nil
	}
}

func issueGrantFor(t *testing.T, a, b *Daemon, expires int64) string {
	t.Helper()
	g, err := grant.Verify(a.state.Peers[peerID(b.state.Chain)].Incoming, a.cert, b.cert, 1, unixNow())
	if err != nil {
		t.Fatal(err)
	}
	g.GrantID, g.ExpiresAt = randomID(), expires
	signed, err := grant.Issue(g, a.signingKey())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []*Daemon{a, b} {
		if err = d.installGrant(t.Context(), signed, a.state.Chain, b.state.Chain); err != nil {
			t.Fatal(err)
		}
	}
	return signed
}
