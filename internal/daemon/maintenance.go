package daemon

import (
	"context"
)

// maintain renews a lapsed certificate, expires custody and tells peers which
// own sequences were lost. A never-relayed or unreceived expired packet used
// to fence the channel until a new invitation; the announced floor replaces it.
func (d *Daemon) maintain(ctx context.Context) error {
	if err := d.renewIdentity(ctx, false); err != nil {
		return err
	}
	if err := d.pruneOnboarding(); err != nil {
		return err
	}
	now := unixNow()
	expired, err := d.db.ExpiredOutboxGrants(ctx, now)
	if err != nil {
		return err
	}
	d.checkUpdates(ctx)
	if len(expired) > 0 || now-d.lastMaintenance >= 60 {
		// A floor raised just before a stop releases nothing until a recheck,
		// and the packet that raised it may be refused when replayed (its
		// invitation expired) while the peer sends nothing more. The first run
		// after a start, before any mail is fetched, releases what is due.
		if err = d.recheckAllParked(ctx); err != nil {
			return err
		}
		// Announce before expiry collects old outbox rows: after a long stop
		// the lost packet's row is the only evidence of the loss.
		if err = d.announceLoss(ctx); err != nil {
			return err
		}
		if err = d.db.Expire(ctx, now); err != nil {
			return err
		}
		d.lastMaintenance = now
	}
	return nil
}

// recheckAllParked promotes stored packets whose sequence gap has closed on
// every link that still admits mail.
func (d *Daemon) recheckAllParked(ctx context.Context) error {
	for _, p := range d.state.Peers {
		if p.Revoked || p.IncomingRevoked {
			continue
		}
		if err := d.recheckParked(ctx, p); err != nil {
			return err
		}
	}
	return nil
}
