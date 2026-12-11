package daemon

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/relayclient"
)

func replyTo(parent string) localipc.Request {
	return localipc.Request{Method: "reply", MessageID: parent, Body: "reply"}
}

// assertNoResendAdvice rejects the advice no warning may give: a message
// without a confirmation may have run, and a second copy starts a second turn.
func assertNoResendAdvice(t *testing.T, warnings string) {
	t.Helper()
	for _, banned := range []string{"send again what", "send them again", "Ask the sender to send"} {
		if strings.Contains(warnings, banned) {
			t.Errorf("warning advises resending (%q):\n%s", banned, warnings)
		}
	}
}

// takeDropping receives relay mail but consumes the slots drop selects without
// a receipt, as 0.2.2 does with a message over its limit.
func (n *limitNet) takeDropping(drop func(position int) bool) {
	n.t.Helper()
	b := n.receiver
	frontier, err := b.db.AckFrontier(n.t.Context(), b.mailbox())
	if err != nil {
		n.t.Fatal(err)
	}
	after, err := wireFrontier(frontier)
	if err != nil {
		n.t.Fatal(err)
	}
	messages, err := b.relay.Fetch(n.t.Context(), b.mailbox(), relayclient.FetchOptions{After: after, Limit: 100})
	if err != nil {
		n.t.Fatal(err)
	}
	for i, m := range messages {
		if m.Seq <= 0 || m.Seq > protocol.MaxSafeInteger {
			continue
		}
		if !drop(i) {
			err = b.receive(n.t.Context(), *m.Packet, uint64(m.Seq))
		} else {
			var raw []byte
			if raw, err = codec.Canonical(*m.Packet); err == nil {
				_, err = b.db.RejectMailbox(n.t.Context(), b.mailbox(), uint64(m.Seq), raw, fault.BudgetExceeded, unixNow())
			}
		}
		if err != nil {
			n.t.Fatal(err)
		}
	}
	if err = b.flush(n.t.Context()); err != nil {
		n.t.Fatal(err)
	}
}

// Against a receiver that drops, the sender must not read that its messages
// still wait to be fetched. Until something later is confirmed it cannot know;
// afterwards it knows they were passed over, not what became of them.
func TestSenderStatusDoesNotClaimDroppedMessagesStillWait(t *testing.T) {
	n := newLiveLimitNet(t, 1, grant.DefaultLimits())
	a := n.senders[0]
	n.burst(a, 5)
	n.takeDropping(func(i int) bool { return i >= 2 })
	n.sync(a)
	p, warnings := n.peerView(a)
	if p.WaitingOnRelay != 3 || p.PassedOver != 0 {
		t.Fatalf("before anything later: %+v", p)
	}
	if !strings.Contains(warnings, "3 message(s)") || !strings.Contains(warnings, "refused them") {
		t.Fatalf("the warning does not admit a refusal:\n%s", warnings)
	}
	n.say(a, "later")
	n.takeDropping(func(int) bool { return false })
	n.sync(a)
	p, warnings = n.peerView(a)
	if p.WaitingOnRelay != 0 || p.PassedOver != 3 || p.PassedOverSince == 0 {
		t.Fatalf("after a later confirmation: %+v", p)
	}
	for _, want := range []string{"outcome of 3 message(s)", "is unknown", "Do not resend them on your own", "the owner decides"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("passed over warning misses %q:\n%s", want, warnings)
		}
	}
	assertNoResendAdvice(t, warnings)
	if summary := statusSummary(Status{}, []Peer{p}); !strings.Contains(summary, "3 with unknown outcome") {
		t.Fatalf("summary hides them: %s", summary)
	}
}

// A receipt can be lost to the sender's own control budget after the message
// started a turn. The status must call that unknown, never dropped.
func TestLostReceiptAfterARealTurnIsReportedAsUnknown(t *testing.T) {
	n := newLimitNet(t, 1, grant.DefaultLimits())
	a, b := n.senders[0], n.receiver
	var log bytes.Buffer
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	ids := n.burst(a, 5)
	n.sync(b)
	n.advance(6)
	ran := n.say(a, "runs, receipts lost")
	n.sync(b, a)
	n.advance(60)
	n.say(a, "later")
	n.sync(b, a)
	if !slices.Contains(n.turnsOf(append(ids, ran)), ran) {
		t.Fatal("the message did not start a turn")
	}
	if receipt, err := a.db.Receipt(t.Context(), ran); err != nil || receipt.Stage != "relay_stored" {
		t.Fatalf("receipts were not lost: %s %v", receipt.Stage, err)
	}
	p, warnings := n.peerView(a)
	if p.PassedOver != 1 || !strings.Contains(warnings, "is unknown") || strings.Contains(warnings, "dropped") {
		t.Fatalf("%d passed over:\n%s", p.PassedOver, warnings)
	}
	assertNoResendAdvice(t, warnings)
	// A refused receipt is logged as that, not as a lost message.
	if !strings.Contains(log.String(), "receipt rejected") || strings.Contains(log.String(), "message rejected") {
		t.Fatalf("log: %s", log.String())
	}
}
