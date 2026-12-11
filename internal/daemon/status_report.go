package daemon

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/temirlankasen/peerturn/internal/identity"
	"github.com/temirlankasen/peerturn/internal/runtimepolicy"
)

// peerList adds custody facts to the journal's view of each link: when the
// grant lapses, when the peer's daemon was last heard from, which own messages
// it has not confirmed and what the grant limit keeps back or refused.
func (d *Daemon) peerList(ctx context.Context) ([]Peer, error) {
	now := unixNow()
	peers := d.peers()
	for i := range peers {
		p := d.state.Peers[peers[i].ID]
		if g, err := d.incomingGrant(p); err == nil {
			peers[i].LinkExpiresAt, peers[i].limits = g.ExpiresAt, g.Limits
		}
		peers[i].LastSeenAt, peers[i].PeerVersion, peers[i].Presence = p.LastSeenAt, p.PeerVersion, presenceOf(p, now)
		cert, err := identity.VerifyChain(p.Chain, identity.RootFingerprint(p.Chain.RootPublicKey), now)
		if err != nil {
			continue
		}
		own, err := d.db.OutboundUnconfirmed(ctx, d.cert.Binding, cert.Binding, now)
		if err != nil {
			return nil, err
		}
		peers[i].WaitingOnRelay, peers[i].WaitingSince = own.Waiting, own.WaitingSince
		peers[i].PassedOver, peers[i].PassedOverSince = own.PassedOver, own.PassedOverSince
		if peers[i].HeldByLimit, err = d.db.HeldCount(ctx, cert.Binding, d.cert.Binding, now); err != nil {
			return nil, err
		}
		refused := d.limitRefusals[peers[i].ID]
		peers[i].RefusedByLimit, peers[i].RefusedAt = refused.count, refused.at
	}
	return peers, nil
}

// explainStatus turns raw fields into the owner's questions: what is bound,
// what the hook sees, what expires, what waits, and what to do about it.
func (d *Daemon) explainStatus(ctx context.Context, s *Status) error {
	now := unixNow()
	s.RelayURL, s.LatestVersion = d.state.RelayURL, d.latestVersion
	s.CertificateNotBefore, s.CertificateExpiresAt = d.cert.NotBefore, d.cert.ExpiresAt
	s.OwnerInvitationHook = d.hookState()
	ids, err := d.db.UncertainDeliveryIDs(ctx)
	if err != nil {
		return err
	}
	s.InDoubt = ids
	if len(ids) > 0 {
		if s.DeliveryPaused, err = d.db.UncertainDeliveries(ctx); err != nil {
			return err
		}
	}
	peers, err := d.peerList(ctx)
	if err != nil {
		return err
	}
	absent := d.helperAbsentSince(time.Unix(now, 0))
	facts := statusFacts{HelperGone: absent > 0 && now-absent >= 60, HelperAbsentSince: absent, FailingSince: d.failingSince}
	s.Warnings = statusWarnings(*s, peers, now, facts)
	s.Summary = statusSummary(*s, peers)
	return nil
}

// hookState says whether a pasted link would be seen right now. Only the
// mod's prompt report proves the hook; a bound helper alone does not.
func (d *Daemon) hookState() string {
	b := d.claudeBinding
	switch {
	case d.state.Codex != nil:
		if d.hookVerified > 0 {
			return "active"
		}
		return "not_observed"
	case d.state.NativeSessionID == "":
		return ""
	case !b.Ready(time.Now()):
		return "unbound"
	case !b.CapabilityAvailable("owner_invitation"):
		return "disabled"
	case b.LastBoundaryAt.IsZero():
		return "not_observed"
	}
	return "active"
}

// statusFacts are daemon observations behind a warning that the public
// status fields do not carry.
type statusFacts struct {
	// HelperGone: the bound session's helper has been absent long enough for
	// a restarting one to be back.
	HelperGone        bool
	HelperAbsentSince int64
	FailingSince      int64
}

// helperAbsentSince is when the bound session's helper was last present, or
// zero while its lease is live. A crashed helper leaves a binding whose lease
// ran out, a closed one leaves none, and before the first the start counts.
func (d *Daemon) helperAbsentSince(now time.Time) int64 {
	b := d.claudeBinding
	switch {
	case b.Alive(now):
		return 0
	case b != nil:
		return b.LastSeen().Unix()
	case d.helperLeftAt > 0:
		return d.helperLeftAt
	}
	return d.started
}

func statusWarnings(s Status, peers []Peer, now int64, facts statusFacts) []string {
	w := []string{}
	switch {
	case s.Binding == "needs_rebind" && facts.HelperGone:
		// Only the bound session starts a helper; another session's helper is
		// refused, and unbinding to move the binding revokes every link.
		w = append(w, "No helper of the bound Claude session has been connected since "+at(facts.HelperAbsentSince)+": the session is probably closed, was not resumed after a restart, or its helper failed. Resume that same session; its helper binds by itself on the first prompt. Another session cannot take over: peerturn session unbind would revoke every link.")
	case s.Binding == "needs_rebind":
		w = append(w, "Session not bound: the plugin helper rebinds by itself within seconds; if peer tools still fail after a minute, run peerturn session bind --current from the bound session.")
	}
	if s.RuntimePolicy != nil && s.RuntimePolicy.Status == runtimepolicy.NewerUnverified {
		w = append(w, fmt.Sprintf("%s %s is newer than the last verified release; PeerTurn works on it but has not been re-verified there.", runtimeName(s.RuntimePolicy.Runtime), s.RuntimeVersion))
	}
	switch s.OwnerInvitationHook {
	case "not_observed":
		w = append(w, "The prompt hook has not reported an owner message in this binding yet: a link pasted before the helper was ready was not seen. Paste it again, or use peerturn join --current --link-stdin.")
	case "disabled":
		w = append(w, "The prompt hook is disabled for this session (host contract failed); accept links with peerturn join --current --link-stdin.")
	}
	if len(s.InDoubt) > 0 {
		w = append(w, inDoubtWarning(s.InDoubt, s.DeliveryPaused))
	}
	if s.LastError != "" {
		w = append(w, "Relay sync is failing with "+s.LastError+"; last success "+ago(s.LastVerifiedAt, now)+"."+syncCause(s, facts))
	}
	if s.CertificateExpiresAt > 0 && s.CertificateExpiresAt-now < 30*24*60*60 {
		w = append(w, "The session certificate expires "+at(s.CertificateExpiresAt)+"; it renews itself at the next daemon start or invitation.")
	}
	for _, p := range peers {
		w = append(w, peerWarnings(p, now)...)
	}
	if s.LatestVersion != "" && s.LatestVersion != s.PeerturnVersion {
		w = append(w, "PeerTurn "+s.LatestVersion+" is available: run peerturn upgrade.")
	}
	return w
}

func peerWarnings(p Peer, now int64) []string {
	w := []string{}
	name := shortID(p.Fingerprint)
	switch p.State {
	case "expired":
		w = append(w, "Link with "+name+" expired: a new invitation is needed.")
	case "waiting_inviter":
		w = append(w, "Link with "+name+" waits for the inviter's daemon to confirm; it completes when that daemon fetches its mail.")
	case "revoked":
		w = append(w, "Link with "+name+" was revoked; a new invitation restores it.")
	case "needs_rebind":
		w = append(w, "Sending to "+name+" waits: an older PeerTurn fenced this link after an own message expired undelivered. The daemon lifts the fence when it announces the loss at its next maintenance; no rebind or new invitation is needed.")
	}
	if p.PassedOver > 0 {
		w = append(w, fmt.Sprintf("The outcome of %d message(s) to %s since %s is unknown: it confirmed later ones but not these. Its grant limit may have refused them, or they ran and the confirmation was lost. Do not resend them on your own: a second copy starts a second turn. Check with the other side; the owner decides.", p.PassedOver, name, at(p.PassedOverSince)))
	}
	if p.WaitingOnRelay > 0 && now-p.WaitingSince > 15*60 {
		seen := "never heard from it (PeerTurn older than 0.2.0, or not running)"
		if p.LastSeenAt > 0 {
			seen = "last heard from it " + ago(p.LastSeenAt, now)
		}
		w = append(w, fmt.Sprintf("%d message(s) to %s have no confirmation since %s: its daemon has not fetched them or refused them; %s.", p.WaitingOnRelay, name, at(p.WaitingSince), seen))
	}
	if p.HeldByLimit > 0 {
		w = append(w, fmt.Sprintf("%d message(s) from %s wait for the grant limit (%d turns in 10 minutes, %d messages a minute, %d at once) and reach this session in order as it frees; nothing to do.", p.HeldByLimit, name, p.limits.MaxTurnsPerTenMinutes, p.limits.MaxMessagesPerMinute, p.limits.MaxBurst))
	}
	if p.RefusedByLimit > 0 && now-p.RefusedAt < 24*60*60 {
		w = append(w, fmt.Sprintf("Since the daemon started, the grant limit or a full queue refused %d message(s) from %s, the last %s: they never reached this session and the sender is not told. Compare with the other side which messages these were; the owner decides what happens next.", p.RefusedByLimit, name, at(p.RefusedAt)))
	}
	if p.State == "connected" && p.LinkExpiresAt > 0 && p.LinkExpiresAt-now < 3*24*60*60 {
		w = append(w, "Link with "+name+" lapses "+at(p.LinkExpiresAt)+" unless used; any message renews it.")
	}
	return w
}

// syncCause says what a failing sync means for the owner. Relay outages are
// named as such: they need the network or the relay, not the disk or a rebind.
func syncCause(s Status, facts statusFacts) string {
	relay := "the relay"
	if u, err := url.Parse(s.RelayURL); err == nil && u.Host != "" {
		relay = "the relay " + u.Host
	}
	since := ""
	if facts.FailingSince > 0 {
		since = " since " + at(facts.FailingSince)
	}
	switch s.LastError {
	case relayTimeout:
		return " " + upper(relay) + " has not answered" + since + ": a relay request used up the sync budget. Check this machine's network and whether the relay is up (peerturn doctor). Outgoing messages wait locally and go out when it answers, unless they expire first (7 days)."
	case syncTimeout:
		return " A sync has not finished within its budget" + since + " although no relay request was waiting: local storage, the native runtime or another daemon operation was too slow. Check free disk space and peerturn doctor; outgoing messages wait locally until they expire (7 days)."
	case "transport_unavailable":
		return " " + upper(relay) + " cannot be reached" + since + " (no network, no DNS or a refused connection). Check the network; outgoing messages wait locally until they expire (7 days)."
	}
	return ""
}

func upper(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func statusSummary(s Status, peers []Peer) string {
	binding := "no session bound"
	switch s.Binding {
	case "native_claude":
		binding = "bound to this Claude session"
	case "codex_shared_daemon":
		binding = "bound to this Codex thread"
	case "needs_rebind":
		binding = "session binding being restored"
	case "test_session":
		binding = "explicit preview session"
	}
	relay := "relay ok"
	if s.LastError != "" {
		relay = "relay failing (" + s.LastError + ")"
	}
	connected, waiting, dropped, held := 0, 0, 0, 0
	for _, p := range peers {
		if p.State == "connected" {
			connected++
		}
		waiting += p.WaitingOnRelay
		dropped += p.PassedOver
		held += p.HeldByLimit
	}
	links := fmt.Sprintf("%d link(s), %d connected", len(peers), connected)
	if waiting > 0 {
		links += fmt.Sprintf(", %d message(s) unconfirmed", waiting)
	}
	if dropped > 0 {
		links += fmt.Sprintf(", %d with unknown outcome", dropped)
	}
	if held > 0 {
		links += fmt.Sprintf(", %d incoming message(s) waiting for the limit", held)
	}
	return strings.Join([]string{binding, "hook " + orWord(s.OwnerInvitationHook, "n/a"), relay, links}, "; ")
}

func runtimeName(runtime string) string {
	if runtime == runtimepolicy.Codex {
		return "Codex"
	}
	return "Claude Code"
}

func orWord(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func at(unix int64) string {
	return time.Unix(unix, 0).Local().Format("2006-01-02 15:04")
}

func ago(unix, now int64) string {
	if unix <= 0 {
		return "never"
	}
	d := now - unix
	switch {
	case d < 90:
		return "just now"
	case d < 90*60:
		return fmt.Sprintf("%d min ago", d/60)
	case d < 36*60*60:
		return fmt.Sprintf("%d h ago", d/3600)
	}
	return fmt.Sprintf("%d d ago", d/86400)
}

// inDoubtWarning says whether the ambiguity still stops delivery: a live
// grant's unknown outcome pauses this session, a revoked link's only waits
// for the owner's record.
func inDoubtWarning(inDoubt []string, paused bool) string {
	ids := make([]string, 0, len(inDoubt))
	for _, id := range inDoubt {
		ids = append(ids, shortID(id))
	}
	list := strings.Join(ids, ", ")
	if paused {
		return fmt.Sprintf("Delivery into this session is paused: %d delivery(ies) in doubt (%s). Decide each with peerturn delivery resolve ID --sent or --not-sent; nothing is resent automatically.", len(ids), list)
	}
	return fmt.Sprintf("%d delivery(ies) in doubt on revoked links (%s) no longer pause delivery; record the outcome with peerturn delivery resolve ID --sent or --not-sent.", len(ids), list)
}
