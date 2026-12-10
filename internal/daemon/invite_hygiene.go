package daemon

import peercrypto "github.com/temirlankasen/peerturn/internal/crypto"

// Completed onboarding keeps only the digest needed for local idempotency.
// Possession secrets have no use once retry publication/claim has stopped.
func (d *Daemon) pruneOnboarding() error {
	changed := false
	now := unixNow()
	for id, entry := range d.state.Issued {
		if !entry.Terminal && !entry.Sent {
			continue
		}
		if entry.Descriptor.ExpiresAt <= now && !d.awaitsHello(entry, now) {
			delete(d.state.Issued, id)
			changed = true
		} else if entry.URL != "" {
			entry.URL = ""
			entry.Descriptor.EnrollmentVoucher = ""
			changed = true
		}
	}
	for id, entry := range d.state.Joining {
		if !entry.Terminal && !entry.AckSent {
			continue
		}
		if entry.Descriptor.ExpiresAt <= now {
			delete(d.state.Joining, id)
			changed = true
		} else if entry.URL != "" {
			entry.URLDigest = peercrypto.Digest([]byte(entry.URL))
			entry.URL = ""
			entry.Descriptor.EnrollmentVoucher = ""
			changed = true
		}
	}
	if changed {
		return d.save()
	}
	return nil
}

// awaitsHello keeps an accepted claim while the claimant's answer can still
// arrive. Sent covers only this daemon's own hello; the claimant answers
// when it fetches that hello, as late as the hello's expiry, and the answer
// lives a message lifetime of its own. The claim is the only proof that
// makes the answer valid. Without it the link never completes and the
// answer's floor never releases parked mail. A claim is accepted before its
// invitation expires, so the invitation bounds the answer at two lifetimes.
// This keeps the proof only: the link itself stays expired and unusable.
func (d *Daemon) awaitsHello(entry *issuedInvite, now int64) bool {
	if entry.Terminal || entry.Claim == nil || now >= answerHorizon(entry) {
		return false
	}
	p := d.state.Peers[peerID(entry.Claim.Claimant)]
	return p != nil && !p.HelloReceived
}

// answerHorizon is when the last valid answer to this claim expires.
func answerHorizon(entry *issuedInvite) int64 {
	horizon := entry.Descriptor.ExpiresAt + 2*messageTTL
	if entry.Response != nil {
		horizon = min(horizon, entry.Response.Header.ExpiresAt+messageTTL)
	}
	return horizon
}

func (d *Daemon) activeInvites() int {
	active := 0
	for _, entry := range d.state.Issued {
		if !entry.Terminal && !entry.Sent {
			active++
		}
	}
	return active
}

func (d *Daemon) activeJoins() int {
	active := 0
	for _, entry := range d.state.Joining {
		if !entry.Terminal && !entry.AckSent {
			active++
		}
	}
	return active
}
