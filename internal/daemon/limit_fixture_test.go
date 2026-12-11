package daemon

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/relayclient"
)

// limitNet links native senders to one native receiver through a real relay
// with the links already established, so a test spends its messages on the
// grant limits only.
type limitNet struct {
	t        *testing.T
	relay    *relayFixture
	receiver *Daemon
	turns    *nativeFixture
	senders  []*Daemon
	// now is the frozen clock, or zero for a net on the real one.
	now int64
	// receipts is each sender's ceiling for what the receiver sends back.
	receipts grant.Limits
}

// newLimitNet freezes the daemon clock, which moves when the test says so; such
// a test cannot run in parallel with others.
func newLimitNet(t *testing.T, senders int, limits grant.Limits) *limitNet {
	t.Helper()
	// An hour behind leaves room to move time forward while every packet still
	// expires inside the relay's seven days.
	n := &limitNet{t: t, now: time.Now().Unix() - 3600, receipts: grant.DefaultLimits()}
	atClock(t, n.now)
	return n.connect(senders, limits)
}

// newLiveLimitNet keeps the real clock and runs in parallel. Its limits must be
// windows no run can outlast; tests that let time pass use newLimitNet. The
// senders take every receipt, so their status shows the receiver's decisions.
func newLiveLimitNet(t *testing.T, senders int, limits grant.Limits) *limitNet {
	t.Helper()
	parallelDaemonTest(t)
	receipts := grant.DefaultLimits()
	receipts.MaxBurst, receipts.MaxMessagesPerMinute = 1000, 1000
	n := &limitNet{t: t, receipts: receipts}
	return n.connect(senders, limits)
}

func (n *limitNet) connect(senders int, limits grant.Limits) *limitNet {
	t := n.t
	t.Helper()
	admin := routingKey(t)
	n.relay = newRelayFixture(t, admin)
	open := func(index int) (*Daemon, *nativeFixture) {
		thread := fmt.Sprintf("019edaa1-%04d-7111-8111-111111111111", index)
		runtime := &nativeFixture{thread: thread}
		o := InitOptions{StateDir: stateDir(t), RelayURL: n.relay.server.URL, SessionLabel: thread, FilePermissions: true, CodexThreadID: thread, Native: runtime}
		if index == 0 {
			o.RoutingKey = admin
		}
		if _, err := Initialize(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		return n.open(o.StateDir, runtime), runtime
	}
	n.receiver, n.turns = open(0)
	n.enroll(n.receiver)
	for i := range senders {
		s, _ := open(i + 1)
		n.enroll(s)
		n.link(s, limits)
		n.senders = append(n.senders, s)
	}
	return n
}

func (n *limitNet) open(dir string, runtime *nativeFixture) *Daemon {
	n.t.Helper()
	d, err := Open(n.t.Context(), Options{StateDir: dir, HTTPClient: n.relay.server.Client(), Native: runtime})
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() {
		if err := d.Close(); err != nil {
			n.t.Error(err)
		}
	})
	return d
}

// restart reopens the receiver on the same state.
func (n *limitNet) restart() {
	n.t.Helper()
	dir := n.receiver.options.StateDir
	if err := n.receiver.Close(); err != nil {
		n.t.Fatal(err)
	}
	log := n.receiver.log
	n.receiver = n.open(dir, n.turns)
	n.receiver.log = log
}

// peerView is what d's owner reads about its first link once the unconfirmed
// messages are old enough to be warned about.
func (n *limitNet) peerView(d *Daemon) (Peer, string) {
	n.t.Helper()
	peers, err := d.peerList(n.t.Context())
	if err != nil || len(peers) == 0 {
		n.t.Fatalf("peers %+v %v", peers, err)
	}
	return peers[0], strings.Join(peerWarnings(peers[0], unixNow()+16*60), "\n")
}

// warnings joins what d's owner reads about every link.
func (n *limitNet) warnings(d *Daemon) string {
	n.t.Helper()
	peers, err := d.peerList(n.t.Context())
	if err != nil {
		n.t.Fatal(err)
	}
	var lines []string
	for _, p := range peers {
		lines = append(lines, peerWarnings(p, unixNow()+16*60)...)
	}
	return strings.Join(lines, "\n")
}

// retained counts the ciphertexts the relay itself still keeps for the
// receiver, from the start of its mailbox: an acknowledged slot has none.
func (n *limitNet) retained() int {
	n.t.Helper()
	count, after := 0, int64(0)
	for {
		page, err := n.receiver.relay.Fetch(n.t.Context(), n.receiver.mailbox(), relayclient.FetchOptions{After: after, Limit: 100})
		if err != nil {
			n.t.Fatal(err)
		}
		if len(page) == 0 {
			return count
		}
		for _, m := range page {
			if !m.Tombstone {
				count++
			}
		}
		after = page[len(page)-1].Seq
	}
}

func (n *limitNet) enroll(d *Daemon) {
	n.t.Helper()
	if _, err := n.receiver.relay.EnrollMailbox(n.t.Context(), relayclient.MailboxRequest{ID: d.mailbox(), ReadKey: publicKey(d.routingPublic())}); err != nil {
		n.t.Fatal(err)
	}
	d.state.Enrolled = true
}

// link installs both directions; limits are the receiver's ceiling for the
// sender.
func (n *limitNet) link(s *Daemon, limits grant.Limits) {
	n.t.Helper()
	r, t := n.receiver, n.t
	now := unixNow()
	inbound, err := grant.Issue(grant.Grant{Version: 1, GrantID: randomID(), Issuer: r.cert.Binding, Subject: s.cert.Binding, Scope: grant.Coauthor, GrantEpoch: 1, NotBefore: now, ExpiresAt: min(now+grant.DefaultLifetime, r.cert.ExpiresAt, s.cert.ExpiresAt), Limits: limits, ReplyRoute: &s.cert.Binding}, r.signingKey())
	if err != nil {
		t.Fatal(err)
	}
	outbound, err := grant.Issue(grant.Grant{Version: 1, GrantID: randomID(), Issuer: s.cert.Binding, Subject: r.cert.Binding, Scope: grant.Coauthor, GrantEpoch: 1, NotBefore: now, ExpiresAt: min(now+grant.DefaultLifetime, r.cert.ExpiresAt, s.cert.ExpiresAt), Limits: n.receipts, ReplyRoute: &r.cert.Binding}, s.signingKey())
	if err != nil {
		t.Fatal(err)
	}
	rp := &peerState{Chain: s.state.Chain, RoutingKey: s.routingPublic(), Incoming: inbound, Outgoing: outbound, HelloReceived: true, HelloSent: true}
	sp := &peerState{Chain: r.state.Chain, RoutingKey: r.routingPublic(), Incoming: outbound, Outgoing: inbound, HelloReceived: true, HelloSent: true}
	r.state.Peers[peerID(s.state.Chain)], s.state.Peers[peerID(r.state.Chain)] = rp, sp
	for _, side := range []struct {
		d *Daemon
		p *peerState
	}{{r, rp}, {s, sp}} {
		if err = side.d.installGrant(t.Context(), side.p.Incoming, side.d.state.Chain, side.p.Chain); err != nil {
			t.Fatal(err)
		}
		if err = side.d.installGrant(t.Context(), side.p.Outgoing, side.p.Chain, side.d.state.Chain); err != nil {
			t.Fatal(err)
		}
		if err = side.d.allowPeer(t.Context(), side.p); err != nil {
			t.Fatal(err)
		}
		if err = side.d.save(); err != nil {
			t.Fatal(err)
		}
	}
}

func (n *limitNet) advance(seconds int64) {
	n.t.Helper()
	if n.now == 0 {
		n.t.Fatal("a net on the real clock must not move it: it runs in parallel")
	}
	n.now += seconds
	clockFrozen.Store(n.now)
}

// say sends one coauthor message and returns its ID.
func (n *limitNet) say(s *Daemon, body string) string {
	n.t.Helper()
	result, err := s.send(n.t.Context(), localipc.Request{Method: "send", Peer: peerID(n.receiver.state.Chain), Kind: "coauthor", Body: body})
	if err != nil {
		n.t.Fatal(err)
	}
	receipt, ok := result.(protocol.ReceiptPayload)
	if !ok || receipt.Stage != "relay_stored" {
		n.t.Fatalf("send did not reach the relay: %+v", result)
	}
	return receipt.MessageID
}

func (n *limitNet) burst(s *Daemon, count int) []string {
	n.t.Helper()
	ids := make([]string, 0, count)
	for i := range count {
		ids = append(ids, n.say(s, fmt.Sprintf("message %d", i)))
	}
	return ids
}

func (n *limitNet) sync(daemons ...*Daemon) {
	n.t.Helper()
	for _, d := range daemons {
		if err := d.syncWithBudget(n.t.Context(), 30*time.Second); err != nil {
			n.t.Fatal(err)
		}
	}
}

// turnsOf returns which of ids started a turn in the receiving session, in the
// order the turns started.
func (n *limitNet) turnsOf(ids []string) []string {
	started := []string{}
	for _, id := range n.turns.ids {
		if slices.Contains(ids, id) {
			started = append(started, id)
		}
	}
	return started
}

// drain lets the receiver work while time passes, until want of ids started a
// turn or the minutes run out. A pass without progress means the turn window
// is spent, so time jumps to the next one: the relay admits only 256 signed
// requests per key in two real minutes.
func (n *limitNet) drain(ids []string, want int, minutes int64) {
	n.t.Helper()
	deadline, step := n.now+minutes*60, int64(30)
	for started := len(n.turnsOf(ids)); started < want && n.now < deadline; {
		n.advance(step)
		n.sync(n.receiver)
		step = 30
		if len(n.turnsOf(ids)) == started {
			step = 10 * 60
		}
		started = len(n.turnsOf(ids))
	}
}
