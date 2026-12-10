package daemon

import (
	"context"
	"errors"
	"net/http"

	"github.com/temirlankasen/peerturn/internal/identity"
	"github.com/temirlankasen/peerturn/internal/relayclient"
)

// lossRetry spaces rebuilds of an unchanged floor after its update could not
// be built or was refused. The floor is old news to the relay, so waiting an
// hour loses nothing, while rebuilding every maintenance minute filled the
// owner's log with hundreds of identical announcements.
const lossRetry int64 = 60 * 60

// syncLinkUpdates hands built updates to the relay. Only a relay's own
// refusal drops an update; the next use or loss check builds a fresh one.
// Every other failure keeps it for the next sync, because the relay
// deduplicates the same packet and a dropped update left the peer waiting on
// lost sequences.
func (d *Daemon) syncLinkUpdates(ctx context.Context) error {
	for _, p := range d.state.Peers {
		if p.Update == nil {
			continue
		}
		if p.connected() {
			if err := d.refreshUpdate(p); err != nil {
				return err
			}
			if p.Update == nil {
				continue
			}
			_, err := relayCall(ctx, d, func() (relayclient.Receipt, error) { return d.relay.Send(ctx, *p.Update) })
			if retryCustody(err) {
				return err
			}
			if err != nil && !relayRefused(err) {
				continue
			}
			if err == nil {
				p.UpdatedAt = unixNow()
			}
		}
		p.Update = nil
		if err := d.save(); err != nil {
			return err
		}
	}
	return nil
}

// refreshUpdate rebuilds a kept update that would not outlive the next
// repeat. The relay deduplicates a packet it stored before checking expiry,
// so a retry whose first answer was lost can return 200 for a packet the peer
// can no longer fetch, and that 200 moves the next repeat messageTTL/2 away.
// Grant and floor only move forward, so a fresh copy is harmless to the peer.
// A copy that would not live longer is not built: the peer's grant caps it.
func (d *Daemon) refreshUpdate(p *peerState) error {
	now := unixNow()
	if p.Update.Header.ExpiresAt-now >= messageTTL/2 {
		return nil
	}
	packet, err := d.handshakePacket(p, handshake{Grant: p.Incoming, Floor: p.Floor})
	switch {
	case err == nil && packet.Header.ExpiresAt > p.Update.Header.ExpiresAt:
		p.Update = &packet
	case p.Update.Header.ExpiresAt <= now:
		p.Update = nil
	default:
		return nil
	}
	return d.save()
}

// relayRefused is a definite answer from the relay about this packet. A
// connection that failed before any response carries status 0 and proves
// nothing about the packet; a throttle or timeout asks for a later retry.
func relayRefused(err error) bool {
	problem, ok := errors.AsType[*relayclient.Error](err)
	if !ok || problem.Status < 400 || problem.Status >= 500 {
		return false
	}
	return problem.Status != http.StatusRequestTimeout && problem.Status != http.StatusTooManyRequests
}

// announceLoss tells each peer the highest own sequence it may stop waiting
// for. The relay mailbox keeps order and the peer commits each mailbox entry
// before the next, so every packet relayed before the update reaches the peer
// first: it is admitted, held parked, or lost. Only a packet still waiting
// for the relay could follow the update, so the floor stays below the lowest
// one that has not expired. It replaces the old fence, which needed a new
// invitation.
func (d *Daemon) announceLoss(ctx context.Context) error {
	now := unixNow()
	if d.lossTried == nil {
		d.lossTried = map[string]int64{}
	}
	for id, p := range d.state.Peers {
		if !p.connected() || p.Update != nil {
			continue
		}
		cert, err := identity.VerifyChain(p.Chain, identity.RootFingerprint(p.Chain.RootPublicKey), now)
		if err != nil {
			continue
		}
		lost, err := d.db.OutboundLoss(ctx, d.cert.Binding, cert.Binding, now-d.lossGrace)
		if err != nil {
			return err
		}
		floor, err := d.unrelayedFloor(ctx, id, now-d.lossGrace)
		if err != nil {
			return err
		}
		// A lost receipt is not observable, so a floor that grew without a lost
		// data packet still goes out daily. An announced floor is repeated
		// before its update could expire unread, but not more often than
		// lossRetry while the relay refuses it. A fence from an older version
		// is lifted the same way.
		grown := floor > p.Floor && (lost || now-p.UpdatedAt >= 24*60*60)
		repeat := max(p.Floor, floor) > 0 && now-p.UpdatedAt >= messageTTL/2 && now-d.lossTried[id] >= lossRetry
		if !grown && !repeat && !p.SequenceBlocked {
			continue
		}
		p.SequenceBlocked = false
		if floor == 0 {
			if err = d.save(); err != nil {
				return err
			}
			continue
		}
		p.Floor = max(p.Floor, floor)
		d.lossTried[id] = now
		if err = d.scheduleUpdate(p); err != nil {
			return err
		}
		// Logged only once an update exists: an announcement nobody can send
		// is not one, and the owner reads this line as a packet on its way.
		if p.Update != nil {
			d.logger().Warn("lost sequences announced", "peer", shortID(id), "floor", p.Floor)
		}
	}
	return nil
}

// unrelayedFloor is the highest own sequence to peer below every packet that
// still waits for the relay and has not expired by before.
func (d *Daemon) unrelayedFloor(ctx context.Context, peer string, before int64) (uint64, error) {
	floor := d.state.Sequences[peer]
	if r := d.state.Reserved; r != nil && r.PeerID == peer && r.Message.SenderSeq > 0 {
		floor = min(floor, r.Message.SenderSeq-1)
	}
	for messageID, order := range d.state.Pending {
		if order.PeerID != peer || order.SenderSeq > floor {
			continue
		}
		live, err := d.db.OutboxLive(ctx, messageID, before)
		if err != nil {
			return 0, err
		}
		if live && order.SenderSeq > 0 {
			floor = order.SenderSeq - 1
		}
	}
	return floor, nil
}
