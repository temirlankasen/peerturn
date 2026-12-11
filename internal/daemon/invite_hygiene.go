package daemon

import (
	peercrypto "github.com/temirlankasen/peerturn/internal/crypto"
	"github.com/temirlankasen/peerturn/internal/grant"
)

// Completed onboarding keeps only the digest needed for local idempotency.
// Possession secrets have no use once retry publication/claim has stopped.
func (d *Daemon) pruneOnboarding() error {
	changed := false
	now := unixNow()
	for id, entry := range d.state.Issued {
		// A valid answer proves the hello reached the claimant even when the
		// relay's receipt for it was lost, as releases up to 0.2.2 recorded.
		if p := d.answeredPeer(entry); p != nil {
			entry.Sent, p.HelloSent = true, true
			changed = true
		}
		if invitePending(entry, now) {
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
		expired := entry.Descriptor.ExpiresAt <= now
		finished := entry.Terminal || entry.AckSent
		// A claim with its permit in place waits for the hello after its
		// invitation expired; any other unfinished join ends at the expiry.
		waiting := !finished && !entry.Complete && entry.Claimed && entry.Enrolled && expired
		switch {
		case finished && expired, waiting && now >= d.grantEnds(entry.Claim.ReturnGrant, entry.Descriptor.ExpiresAt):
			delete(d.state.Joining, id)
			changed = true
		case (finished || waiting) && entry.URL != "":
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

// Two lifetimes apply to an exchange. Active work, which is the fast sync loop
// and sending this side's packet, ends with that packet. Keeping the record
// that admits the other side's packet costs no traffic, so it lasts until the
// grant that must sign that packet expires: no clock read, pause or skew on
// either machine can produce a valid packet after that.

// awaitsHello keeps an accepted claim while the claimant's answer can still be
// valid. The claim is the only proof that makes the answer acceptable: without
// it the link never completes and the answer's floor never releases parked
// mail. This keeps the proof only: the link itself stays expired and unusable.
// A revoked invitation keeps nothing.
func (d *Daemon) awaitsHello(entry *issuedInvite, now int64) bool {
	if entry.Terminal || entry.Claim == nil || now >= d.grantEnds(entry.ForwardGrant, entry.Descriptor.ExpiresAt) {
		return false
	}
	p := d.state.Peers[peerID(entry.Claim.Claimant)]
	return p != nil && !p.HelloReceived && !replaced(p, entry)
}

// replaced says that a newer link has taken the peer record this accepted
// claim made: a replacement carries a grant of its own. The claim then admits
// nothing and keeps nothing.
func replaced(p *peerState, entry *issuedInvite) bool {
	return entry.ForwardGrant != "" && p.Incoming != entry.ForwardGrant
}

// answeredPeer is the record of a live claim whose answer arrived while its own
// hello has no receipt. The claimant can answer only a hello it holds, so the
// answer proves the hello was delivered. Only the record this very claim made
// may be completed.
func (d *Daemon) answeredPeer(entry *issuedInvite) *peerState {
	if entry.Terminal || entry.Sent || entry.Claim == nil || entry.ForwardGrant == "" {
		return nil
	}
	p := d.state.Peers[peerID(entry.Claim.Claimant)]
	if p == nil || !p.HelloReceived || p.Incoming != entry.ForwardGrant {
		return nil
	}
	return p
}

// grantEnds is the expiry of a grant this session signed. A grant is signed
// before its invitation expires, which bounds one that cannot be read.
func (d *Daemon) grantEnds(signed string, invitationExpires int64) int64 {
	g, err := grant.Authenticate(signed, d.cert)
	if err != nil {
		return invitationExpires + grant.MaxLifetime
	}
	return g.ExpiresAt
}

// helloEnds is when the inviter's own hello stops being worth sending.
func helloEnds(entry *issuedInvite) int64 {
	if entry.Response != nil {
		return entry.Response.Header.ExpiresAt
	}
	return entry.Descriptor.ExpiresAt + messageTTL
}

// invitePending is an invitation that still has something of its own to do.
func invitePending(entry *issuedInvite, now int64) bool {
	return !entry.Terminal && !entry.Sent && (entry.Claim == nil || now < helloEnds(entry))
}

// joinPending is a join that still has something to send or to expect soon:
// the inviter builds its hello before the invitation expires, so one message
// lifetime later the fast loop has nothing left to wait for.
func joinPending(j *joiningInvite, now int64) bool {
	return !j.Terminal && !j.AckSent && (j.Complete || now < j.Descriptor.ExpiresAt+messageTTL)
}

// joinResting is a claimed join with its permit in place that is past its
// fast loop: it only waits for mail, so nothing in it is served each cycle.
func joinResting(j *joiningInvite, now int64) bool {
	return !j.Terminal && !j.Complete && j.Claimed && j.Enrolled && !joinPending(j, now)
}

func (d *Daemon) activeInvites() int {
	active, now := 0, unixNow()
	for _, entry := range d.state.Issued {
		if invitePending(entry, now) {
			active++
		}
	}
	return active
}

func (d *Daemon) activeJoins() int {
	active, now := 0, unixNow()
	for _, entry := range d.state.Joining {
		if joinPending(entry, now) {
			active++
		}
	}
	return active
}
