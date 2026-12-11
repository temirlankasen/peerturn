package daemon

import (
	"context"

	"github.com/temirlankasen/peerturn/internal/adapters/codex"
	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/runtimepolicy"
	"github.com/temirlankasen/peerturn/internal/store"
)

// nativePassLimit bounds the messages one pass hands out or rejects, as the
// single page of a hundred rows did before heads were walked.
const nativePassLimit = 100

// nativePass is what one delivery pass has done so far.
type nativePass struct {
	moved   int
	checked bool
	outcome error
}

// deliverNative runs behind the same operation fence as revoke and persists intent
// before queue/add. Every uncertain result is terminal until explicit reconciliation.
// It offers the head of every channel, a page at a time, and walks again
// while a walk moves something on: a head that waits for its grant's
// windows holds up only its own channel, never another sender's mail.
func (d *Daemon) deliverNative(ctx context.Context) error {
	if d.state.Codex == nil {
		return nil
	}
	if err := d.checkNative(ctx, ""); err != nil {
		return err
	}
	var pass nativePass
	for {
		before := pass.moved
		if err := d.walkNativeHeads(ctx, &pass); err != nil {
			return err
		}
		// A failed submit ends the pass after its walk, as it ended the page.
		if pass.moved == before || pass.moved >= nativePassLimit || pass.outcome != nil {
			return pass.outcome
		}
	}
}

// walkNativeHeads offers each channel's head once, oldest first.
func (d *Daemon) walkNativeHeads(ctx context.Context, pass *nativePass) error {
	var after store.LiveCursor
	for pass.moved < nativePassLimit {
		items, next, err := d.db.NativeLiveHeads(ctx, after, 100)
		if err != nil || len(items) == 0 {
			return err
		}
		if !pass.checked {
			if err = d.checkNativeCoauthor(ctx); err != nil {
				return err
			}
			pass.checked = true
		}
		for _, item := range items {
			if pass.moved >= nativePassLimit {
				return nil
			}
			if err = d.deliverNativeHead(ctx, item, pass); err != nil {
				return err
			}
		}
		after = next
	}
	return nil
}

// deliverNativeHead hands one head to Codex when its windows allow, or
// rejects it when it cannot be framed. Either moves its channel on.
func (d *Daemon) deliverNativeHead(ctx context.Context, item store.NativeItem, pass *nativePass) error {
	m, id, peer, readErr := d.nativeMessage(ctx, item)
	if readErr != nil {
		pass.moved++
		return d.db.RejectNative(ctx, item.MessageID, safeCode(readErr), unixNow())
	}
	frame, frameErr := codex.Frame(m, item.Grant.Subject.IdentityID)
	if frameErr != nil {
		pass.moved++
		return d.db.RejectNative(ctx, item.MessageID, "invalid_frame", unixNow())
	}
	attempt, err := d.db.DeliveryIntent(ctx, item.MessageID, randomID(), unixNow())
	if err != nil || !attempt.Start {
		return err
	}
	pass.moved++
	if err = d.db.AuthorizeDelivery(ctx, item.MessageID, attempt.ID, unixNow()); err != nil {
		if terminalClaudeError(err) {
			return d.rejectClaudeItem(ctx, item.MessageID, err)
		}
		return err
	}
	binding, runtime := *d.state.Codex, d.native
	d.recordPeerInvites(id, m.BodyUTF8)
	result, submitErr := networkCall(ctx, d, func() (codex.QueueResult, error) { return runtime.Queue(ctx, binding, item.MessageID, frame) })
	r := protocol.ReceiptPayload{MessageID: item.MessageID, AttemptID: attempt.ID, At: unixNow(), Stage: "adapter_accepted", EvidenceKind: "codex_queue"}
	if submitErr != nil {
		r.Stage, r.ReasonCode = "in_doubt", safeCode(nativeError(submitErr))
	} else if len(result.ItemIDs) > 0 {
		r.NativeInputID = result.ItemIDs[0]
	}
	raw, err := codec.Canonical(result)
	if err != nil {
		return err
	}
	wire, reserveErr := d.reserveNativeReceipt(id, peer, r)
	var notifications []store.NativeNotification
	if reserveErr == nil {
		notifications = append(notifications, wire)
	} else if retryCustody(reserveErr) || d.persistenceFailed {
		return reserveErr
	}
	if err = d.db.DeliveryResult(ctx, attempt.ID, r, raw, notifications...); err != nil {
		if dropErr := d.dropNativeReservation(ctx); dropErr != nil {
			return dropErr
		}
		return err
	}
	if err = d.recoverReserved(ctx); err != nil {
		return err
	}
	if submitErr != nil && pass.outcome == nil {
		pass.outcome = nativeError(submitErr)
	}
	if runtimepolicy.ErrorCode(submitErr) == "runtime_contract_changed" {
		return nativeError(submitErr)
	}
	return nil
}
