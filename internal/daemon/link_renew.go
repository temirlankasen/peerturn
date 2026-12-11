package daemon

import (
	"context"

	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/identity"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/store"
)

// floorGrace tolerates clock skew before an own expired packet counts as lost.
const floorGrace int64 = 10 * 60

func (p *peerState) incomingGrants() []string { return liveSigned(p.Incoming, p.PriorIncoming) }
func (p *peerState) outgoingGrants() []string { return liveSigned(p.Outgoing, p.PriorOutgoing) }

func liveSigned(current, prior string) []string {
	if prior == "" {
		return []string{current}
	}
	return []string{current, prior}
}

func (p *peerState) hasIncoming(hash string) bool {
	for _, signed := range p.incomingGrants() {
		if grant.Hash(signed) == hash {
			return true
		}
	}
	return false
}

// incomingFor selects the incoming grant a packet names. Packets sealed before
// the peer installed a renewal still name the prior grant.
func (p *peerState) incomingFor(hash string) string {
	if p.PriorIncoming != "" && grant.Hash(p.PriorIncoming) == hash {
		return p.PriorIncoming
	}
	return p.Incoming
}

func (p *peerState) connected() bool {
	return p.HelloSent && p.HelloReceived && !p.Revoked && !p.IncomingRevoked
}

// renewLink reissues the grant this daemon gave the peer once the link is in
// use and the grant has less than half its lifetime left. The renewed grant
// keeps scope, limits and reply route; only its window moves.
func (d *Daemon) renewLink(ctx context.Context, p *peerState, used string) error {
	if !p.connected() {
		return nil
	}
	now := unixNow()
	// The peer still seals under the prior grant: the update was lost.
	if used != p.Incoming && p.Update == nil && now-p.UpdatedAt >= floorGrace {
		return d.scheduleUpdate(p)
	}
	cert, err := identity.VerifyChain(p.Chain, identity.RootFingerprint(p.Chain.RootPublicKey), now)
	if err != nil {
		return nil
	}
	current, err := grant.Verify(p.Incoming, d.cert, cert, 1, now)
	if err != nil || current.ExpiresAt-now >= grant.DefaultLifetime/2 {
		return nil
	}
	next := current
	next.GrantID, next.NotBefore = randomID(), now
	next.ExpiresAt = min(now+grant.DefaultLifetime, d.cert.ExpiresAt, cert.ExpiresAt)
	if next.ExpiresAt <= current.ExpiresAt {
		return nil
	}
	signed, err := grant.Issue(next, d.signingKey())
	if err != nil {
		return err
	}
	if err = d.installGrant(ctx, signed, d.state.Chain, p.Chain); err != nil {
		return err
	}
	p.PriorIncoming, p.Incoming = p.Incoming, signed
	d.logger().Info("grant renewed", "peer", shortID(peerID(p.Chain)), "expires_at", next.ExpiresAt)
	return d.scheduleUpdate(p)
}

// scheduleUpdate builds one link update carrying the current incoming grant
// and the announced floor. It replaces an unsent update, which is a subset.
func (d *Daemon) scheduleUpdate(p *peerState) error {
	// Without a live grant from the peer there is no lane for an update; the
	// state is still saved, and the next use or loss check retries.
	if packet, err := d.handshakePacket(p, handshake{Grant: p.Incoming, Floor: p.Floor}); err == nil {
		p.Update = &packet
	}
	return d.save()
}

// acceptLinkUpdate applies an authenticated update from the exact peer: a
// renewed grant for this daemon's sends and a floor over the peer's own lost
// sequences. Replays are harmless because both only move forward.
func (d *Daemon) acceptLinkUpdate(ctx context.Context, p *peerState, cert identity.SessionCertificate, u handshake) error {
	if u.InviteID != "" || u.ClaimID != "" || u.ForwardGrant != "" || u.ReturnGrantHash != "" || u.NextSeq != 0 {
		return invalidHandshake()
	}
	if u.Heartbeat {
		return d.acceptHeartbeat(p, u)
	}
	if u.Grant != "" {
		if err := d.acceptRenewedGrant(ctx, p, cert, u.Grant); err != nil {
			return err
		}
	}
	return d.skipLost(ctx, p, cert, u.Floor)
}

// skipLost raises the replay floor over the peer's missing sequences up to
// floor but never over a packet held parked: each one is admitted in turn.
// A packet that stays parked stops the floor below it.
func (d *Daemon) skipLost(ctx context.Context, p *peerState, cert identity.SessionCertificate, floor uint64) error {
	if floor == 0 {
		return nil
	}
	if floor > protocol.MaxSafeInteger {
		return invalidHandshake()
	}
	for {
		held, ok, err := d.db.ParkedAtOrBelow(ctx, cert.Binding, d.cert.Binding, floor)
		if err != nil {
			return err
		}
		next := floor
		if ok {
			next = held - 1
		}
		if err = d.db.RaiseReplayFloor(ctx, cert.Binding, d.cert.Binding, next); err != nil {
			return err
		}
		if err = d.recheckParked(ctx, p); err != nil {
			return err
		}
		if !ok {
			return nil
		}
		again, still, err := d.db.ParkedAtOrBelow(ctx, cert.Binding, d.cert.Binding, floor)
		if err != nil || still && again <= held {
			return err
		}
	}
}

func (d *Daemon) acceptRenewedGrant(ctx context.Context, p *peerState, cert identity.SessionCertificate, signed string) error {
	if signed == p.Outgoing || signed == p.PriorOutgoing {
		return nil
	}
	next, err := grant.Verify(signed, cert, d.cert, 1, unixNow())
	if err != nil {
		return err
	}
	current, err := grant.Authenticate(p.Outgoing, cert)
	if err != nil {
		return err
	}
	if next.Scope != current.Scope || next.Limits != current.Limits || !sameRoute(next.ReplyRoute, current.ReplyRoute) {
		return invalidHandshake()
	}
	if next.ExpiresAt <= current.ExpiresAt {
		return nil
	}
	if err = d.installGrant(ctx, signed, p.Chain, d.state.Chain); err != nil {
		return err
	}
	p.PriorOutgoing, p.Outgoing = p.Outgoing, signed
	d.logger().Info("renewed grant installed", "peer", shortID(peerID(p.Chain)), "expires_at", next.ExpiresAt)
	return d.save()
}

func sameRoute(a, b *identity.Binding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return identity.EqualBinding(*a, *b)
}

// recheckParked promotes parked packets under both grants. Releasing one
// grant's packet can unblock the other's, so passes repeat while any packet
// leaves the gap; the bound only guards against a store that never settles.
func (d *Daemon) recheckParked(ctx context.Context, p *peerState) error {
	for range 16 {
		progress := false
		for _, signed := range p.incomingGrants() {
			g, err := d.incomingGrantFor(p, signed)
			if err != nil {
				continue
			}
			results, err := d.db.RecheckParked(ctx, store.InboxRequest{GrantID: g.GrantID, Mailbox: d.mailbox(), Open: d.openOptionsFor(p, signed)})
			if err != nil {
				return err
			}
			for _, r := range results {
				progress = progress || r.Stage != string(fault.SequenceGap)
				// A promotion of other than live input over a window, or into a
				// full queue, is refused here.
				if line, counted := d.noteRefusal(peerID(p.Chain), r); counted {
					d.logger().Warn(line, "peer", shortID(peerID(p.Chain)), "message", r.MessageID, "code", r.Reason)
				}
			}
		}
		if !progress || p.PriorIncoming == "" {
			return nil
		}
	}
	return nil
}

func (p *peerState) outgoingHashes() []string {
	hashes := []string{}
	for _, signed := range p.outgoingGrants() {
		hashes = append(hashes, grant.Hash(signed))
	}
	return hashes
}

func (d *Daemon) installedGrantID(ctx context.Context, signed string) (string, error) {
	grants, err := d.db.ListGrants(ctx)
	if err != nil {
		return "", err
	}
	for _, g := range grants {
		if g.Hash == grant.Hash(signed) {
			return g.GrantID, nil
		}
	}
	return "", fault.New(store.NotFound)
}

// revokePriorIncoming ends a renewed grant's predecessor like a superseded
// link: no native delivery or ask may continue under it.
func (d *Daemon) revokePriorIncoming(ctx context.Context, p *peerState) error {
	if p.PriorIncoming == "" {
		return nil
	}
	grants, err := d.db.ListGrants(ctx)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.Revoked || g.Hash != grant.Hash(p.PriorIncoming) {
			continue
		}
		if err = d.deleteNativeGrant(ctx, g.GrantID); err != nil {
			return err
		}
		if err = d.db.GrantRevokeLocal(ctx, g.GrantID, g.Epoch, unixNow()); err != nil {
			return err
		}
		d.cancelAskWorkers()
	}
	return nil
}

// incomingGrantByID finds the live incoming grant, current or prior, that
// admitted a stored message.
func (d *Daemon) incomingGrantByID(p *peerState, id string) (grant.Grant, bool) {
	for _, signed := range p.incomingGrants() {
		if g, err := d.incomingGrantFor(p, signed); err == nil && g.GrantID == id {
			return g, true
		}
	}
	return grant.Grant{}, false
}
