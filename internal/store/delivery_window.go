package store

import (
	"context"
	"database/sql"

	"github.com/temirlankasen/peerturn/internal/envelope"
	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/identity"
)

// burstPeriod is the seconds one burst token takes to return, as at admission.
const burstPeriod int64 = 6

// liveWindow decides whether the session may take this live input now. Every
// temporal limit of the grant applies to what was already handed to a runtime,
// whenever it was admitted or charged: turns per ten minutes for the receiving
// session, coauthor and responder runs together, messages a minute and the
// burst for the sender's channel. Inside a
// channel input goes strictly in the sender's order, so a later message never
// overtakes an earlier one that still waits, held or not.
func liveWindow(ctx context.Context, tx *sql.Tx, g grant.Grant, id string, now int64) (bool, error) {
	var channel string
	var seq uint64
	if err := tx.QueryRowContext(ctx, `SELECT channel,sender_seq FROM inbox WHERE id=?`, id).Scan(&channel, &seq); err != nil {
		return false, lookupError(err)
	}
	var earlier int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox i JOIN grants g ON g.id=i.grant_id WHERE i.channel=? AND i.sender_seq<? AND i.state='pending' AND i.lane='data' AND i.route IN (?,?) AND i.expires_at>? AND g.revoked=0 AND g.expires_at>? AND i.epoch=g.epoch`, channel, seq, envelope.Live, RouteHeld, now, now).Scan(&earlier)
	if err != nil {
		return false, failure(StorageUnavailable)
	}
	if earlier > 0 {
		return false, nil
	}
	turns, err := sessionTurns(ctx, tx, g.Issuer, "", now)
	if err != nil {
		return false, err
	}
	if turns >= g.Limits.MaxTurnsPerTenMinutes {
		return false, nil
	}
	handed, err := channelHandoffs(ctx, tx, channel, now-600)
	if err != nil {
		return false, err
	}
	minute := uint64(0)
	for _, at := range handed {
		if at > now-60 {
			minute++
		}
	}
	if minute >= g.Limits.MaxMessagesPerMinute {
		return false, nil
	}
	return burstAllows(handed, g.Limits.MaxBurst, now), nil
}

// sessionTurns counts the automatic turns handed to a session in the last ten
// minutes: coauthor turns and responder runs together, each started with an
// attempt, whenever its input was admitted or charged. Both a live handoff
// and an ask reservation decide on this count. except leaves out the attempt
// of the turn being decided, which an ask writes before its reservation.
func sessionTurns(ctx context.Context, tx *sql.Tx, session identity.Binding, except string, now int64) (uint64, error) {
	var turns uint64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM delivery_attempts a JOIN inbox i ON i.id=a.message_id JOIN grants g ON g.id=i.grant_id WHERE g.issuer=? AND i.route IN (?,?) AND a.created_at>? AND a.id<>?`, bindingKey(session), envelope.Live, envelope.Responder, now-600, except).Scan(&turns); err != nil {
		return 0, failure(StorageUnavailable)
	}
	return turns, nil
}

// channelHandoffs lists when live input of a channel was handed to a runtime
// after since, oldest first.
func channelHandoffs(ctx context.Context, tx *sql.Tx, channel string, since int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.created_at FROM delivery_attempts a JOIN inbox i ON i.id=a.message_id WHERE i.channel=? AND i.route=? AND a.created_at>? ORDER BY a.created_at`, channel, envelope.Live, since)
	if err != nil {
		return nil, failure(StorageUnavailable)
	}
	var times []int64
	for rows.Next() {
		var at int64
		if err = rows.Scan(&at); err != nil {
			break
		}
		times = append(times, at)
	}
	iterErr, closeErr := rows.Err(), rows.Close()
	if err != nil || iterErr != nil || closeErr != nil {
		return nil, failure(StorageUnavailable)
	}
	return times, nil
}

// burstAllows replays the token bucket admission uses over the handoffs: it
// holds burst tokens, one returns every burstPeriod seconds, and each handoff
// spends one. The ten minutes replayed start full; no handoff rate the other
// limits allow leaves a debt older than that.
func burstAllows(handed []int64, burst uint64, now int64) bool {
	capacity := int64(min(burst, 1<<20)) * burstPeriod
	credit, last := capacity, now-600
	for _, at := range handed {
		credit = min(capacity, credit+at-last) - burstPeriod
		last = at
	}
	return min(capacity, credit+now-last) >= burstPeriod
}

// admitHeld admits a held message when a runtime takes it: through the same
// windows as any admission, the session's turn window shared with responder
// reservations among them, charged once, and ordinary live input from then on.
func admitHeld(ctx context.Context, tx *sql.Tx, g grant.Grant, id string, now int64) (bool, error) {
	var hop uint64
	if err := tx.QueryRowContext(ctx, `SELECT hop FROM inbox WHERE id=?`, id).Scan(&hop); err != nil {
		return false, lookupError(err)
	}
	b, err := budgetSnapshot(ctx, tx, g, now)
	if err == nil {
		err = envelope.CheckBudget(hop, envelope.Live, g.Limits, b, now)
	}
	if err == nil {
		err = chargeBudget(ctx, tx, g, now, true)
	}
	if err != nil {
		if fault.IsCode(err, fault.BudgetExceeded) {
			return false, nil
		}
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE inbox SET route=? WHERE id=? AND route=?`, envelope.Live, id, RouteHeld)
	return true, databaseError(err)
}

// heldAhead reports whether the channel has held input a runtime may still
// take.
func heldAhead(ctx context.Context, tx *sql.Tx, channel string, now int64) (bool, error) {
	var held int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox i JOIN grants g ON g.id=i.grant_id WHERE i.channel=? AND i.state='pending' AND i.lane='data' AND i.route=? AND i.expires_at>? AND g.revoked=0 AND g.expires_at>? AND i.epoch=g.epoch`, channel, RouteHeld, now, now).Scan(&held)
	if err != nil {
		return false, failure(StorageUnavailable)
	}
	return held > 0, nil
}
