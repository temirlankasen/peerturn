//go:build xversion

package daemon

import (
	"testing"
)

// xvScenarios are journal states that 0.2.2 writes around a lost receipt.
// build makes the state with 0.2.2; each check opens what the previous phase
// left, in the other version, and must reach a working link.
var xvScenarios = map[string]func(*testing.T, *xvStand){
	"answer_receipt_lost":    xvAnswerReceiptLost,
	"hello_receipt_lost":     xvHelloReceiptLost,
	"join_waits_past_expiry": xvJoinWaitsPastExpiry,
	"permit_receipt_lost":    xvPermitReceiptLost,
}

// The relay stored the joiner's answer and the inviter read it, but the
// joiner never got the receipt: it holds the hello, flags set, and no AckSent.
func xvAnswerReceiptLost(t *testing.T, s *xvStand) {
	if s.phase != "build" {
		s.exchange()
		return
	}
	facts := s.invite(600)
	s.must(s.sync(s.b), s.sync(s.a), s.sync(s.b))
	s.wire.lose("POST", s.a.mailbox()+"/messages", true)
	s.must(s.sync(s.b))
	s.wire.heal()
	s.must(s.sync(s.a))
	j := s.b.state.Joining[facts.Invite]
	if !j.Complete || j.AckSent || s.view(s.a, s.b) != "connected" {
		t.Fatalf("build: complete=%t ack sent=%t inviter=%s", j.Complete, j.AckSent, s.view(s.a, s.b))
	}
	s.save(facts)
}

// The relay stored the inviter's hello but the inviter never got the receipt;
// the joiner answered and 0.2.2 recorded only the answer. Every later post of
// that hello is lost too, so nothing but the answer can complete the link.
func xvHelloReceiptLost(t *testing.T, s *xvStand) {
	hello := s.b.mailbox() + "/messages"
	if s.phase != "build" {
		// Only the answer can complete the link here.
		s.wire.lose("POST", hello, true)
		s.must(s.sync(s.a))
		if s.view(s.a, s.b) != "connected" {
			t.Fatalf("%s: inviter=%s with the answer already taken", s.phase, s.view(s.a, s.b))
		}
		s.wire.heal()
		s.exchange()
		return
	}
	facts := s.invite(600)
	s.must(s.sync(s.b))
	s.wire.lose("POST", hello, true)
	s.must(s.sync(s.a), s.sync(s.b), s.sync(s.b), s.sync(s.a))
	entry, p := s.a.state.Issued[facts.Invite], s.a.state.Peers[peerID(s.b.state.Chain)]
	if entry.Sent || !p.HelloReceived || p.HelloSent {
		t.Fatalf("build: sent=%t hello received=%t hello sent=%t", entry.Sent, p.HelloReceived, p.HelloSent)
	}
	s.save(facts)
}

// The joiner's claim and permit are confirmed, the inviter's hello was lost
// before the relay: the join waits past its invitation. 0.2.2 waits forever,
// this tree passively; each keeps the waiting join the other wrote, and this
// tree finishes it when the hello finally comes. The inviter stays offline
// until then: 0.2.2 itself drops a sent invitation at its expiry and would
// refuse the answer, which main already fixed.
func xvJoinWaitsPastExpiry(t *testing.T, s *xvStand) {
	if s.phase == "build" {
		facts := s.invite(60)
		s.must(s.sync(s.b))
		s.wire.lose("POST", s.b.mailbox()+"/messages", false)
		s.must(s.sync(s.a))
		if j := s.b.state.Joining[facts.Invite]; !j.Claimed || !j.Enrolled || s.a.state.Issued[facts.Invite].Sent {
			t.Fatal("build: the join is not waiting for a lost hello")
		}
		s.save(facts)
		return
	}
	s.expired()
	if s.phase != "check3" {
		s.must(s.sync(s.b))
		if j := s.b.state.Joining[s.facts.Invite]; j == nil || j.Terminal || j.Complete {
			t.Fatalf("%s: a join that can still get its hello was ended", s.phase)
		}
		return
	}
	s.exchange()
}

// On a relink the relay applied the joiner's permit but its answer was lost,
// and the relay keeps losing it: 0.2.2 and main end that join at the
// invitation's expiry. The owner must then be able to link the same session
// again with a new invitation.
func xvPermitReceiptLost(t *testing.T, s *xvStand) {
	permits := s.b.mailbox() + "/permits/"
	if s.phase == "build" {
		s.invite(600)
		s.linked()
		facts := s.invite(60)
		s.wire.lose("PUT", permits+routePermit(s.a.routingPublic()), true)
		s.must(s.sync(s.b))
		if j := s.b.state.Joining[facts.Invite]; !j.Claimed || j.Enrolled {
			t.Fatal("build: the join holds no claim without its permit")
		}
		s.save(facts)
		return
	}
	s.expired()
	if s.phase == "check1" {
		s.wire.lose("PUT", permits+routePermit(s.a.routingPublic()), true)
		s.must(s.sync(s.b))
		if j := s.b.state.Joining[s.facts.Invite]; !j.Terminal || s.b.activeJoins() != 0 || !s.b.replaceable(peerID(s.a.state.Chain)) {
			t.Fatal("check1: the ended join still holds the peer")
		}
		s.wire.heal()
		s.invite(60)
	}
	s.exchange()
}
