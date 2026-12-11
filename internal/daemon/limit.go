package daemon

import (
	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/store"
)

// limitRefusal counts messages from one peer that a grant limit or a full
// queue consumed since this daemon started; the log keeps each of them. Live
// input over a window is held, not refused, so these are other routes over a
// window, the hop limit and full queues.
type limitRefusal struct {
	count int
	at    int64
}

// refusalLines names the refusals the sender is never told about; this side
// keeps them visible.
var refusalLines = map[fault.Code]string{
	fault.BudgetExceeded: "message rejected: budget",
	store.Backpressure:   "message rejected: queue full",
}

func (d *Daemon) noteRefusal(id string, c store.Custody) (string, bool) {
	line, ok := refusalLines[c.Reason]
	if !ok || c.Stage != store.StageRejected {
		return "message rejected", false
	}
	if d.limitRefusals == nil {
		d.limitRefusals = map[string]limitRefusal{}
	}
	d.limitRefusals[id] = limitRefusal{count: d.limitRefusals[id].count + 1, at: unixNow()}
	return line, true
}

// noteCustody logs what actually happened to a data packet and reports whether
// it was taken into custody, which is use of the link.
func (d *Daemon) noteCustody(id string, m protocol.MessagePayload, c store.Custody) bool {
	used := c.Stage != store.StageRejected && c.Stage != "expired"
	if c.Duplicate {
		return used
	}
	attrs := []any{"peer", shortID(id), "message", m.MessageID, "kind", m.Kind, "seq", m.SenderSeq}
	switch c.Stage {
	case store.StageHeld:
		d.logger().Info("message held: budget", attrs...)
	case string(fault.SequenceGap):
		d.logger().Info("message parked", attrs...)
	case "expired":
		d.logger().Info("message expired", attrs...)
	case store.StageRejected:
		line, _ := d.noteRefusal(id, c)
		d.logger().Warn(line, append(attrs, "code", c.Reason)...)
	default:
		d.logger().Info("message admitted", attrs...)
	}
	return used
}
