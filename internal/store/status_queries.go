package store

import (
	"context"

	"github.com/temirlankasen/peerturn/internal/envelope"
	"github.com/temirlankasen/peerturn/internal/identity"
)

// UncertainDeliveryIDs names the deliveries whose native outcome is unknown,
// so status can tell the owner which message to settle instead of a bare
// in_doubt state.
func (s *Store) UncertainDeliveryIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.message_id FROM delivery_attempts a JOIN inbox i ON i.id=a.message_id WHERE a.state='in_doubt' AND i.route<>? ORDER BY a.created_at`, envelope.Responder)
	if err != nil {
		return nil, failure(StorageUnavailable)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			return
		}
	}()
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, failure(StorageUnavailable)
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		return nil, failure(StorageUnavailable)
	}
	return ids, nil
}

// Unconfirmed splits own data packets without a receiver confirmation by what
// later confirmations prove about them.
type Unconfirmed struct {
	// Waiting have nothing confirmed after them: the peer may not have fetched
	// them, may be holding them under its limit, or may have refused them.
	Waiting int
	// PassedOver reached the relay before a message the peer did confirm. The
	// relay keeps order, so the peer got to them and did not keep them, or its
	// confirmation was lost.
	PassedOver int
	// WaitingSince and PassedOverSince are when the oldest of each was created.
	WaitingSince, PassedOverSince int64
}

// OutboundUnconfirmed reports own data packets to recipient that no receiver
// has confirmed. Outbox insertion order is the order packets reach the relay.
func (s *Store) OutboundUnconfirmed(ctx context.Context, sender, recipient identity.Binding, now int64) (Unconfirmed, error) {
	var u Unconfirmed
	channel := channelKey(sender, recipient)
	err := s.db.QueryRowContext(ctx, `WITH confirmed AS (
 SELECT COALESCE(MAX(rowid),0) AS last FROM outbox WHERE channel=? AND lane='data' AND stage IN ('receiver_stored','offered','delivered','adapter_accepted','responder_started','model_input','responder_input','turn_completed','responder_completed','reply_redacted','reply','in_doubt','responder_failed')
), open AS (
 SELECT created_at, stage='relay_stored' AND rowid<(SELECT last FROM confirmed) AS passed FROM outbox WHERE channel=? AND lane='data' AND stage IN ('sender_stored','relay_stored') AND expires_at>?
)
SELECT COUNT(*)-COALESCE(SUM(passed),0), COALESCE(SUM(passed),0), COALESCE(MIN(CASE WHEN NOT passed THEN created_at END),0), COALESCE(MIN(CASE WHEN passed THEN created_at END),0) FROM open`, channel, channel, now).Scan(&u.Waiting, &u.PassedOver, &u.WaitingSince, &u.PassedOverSince)
	if err != nil {
		return Unconfirmed{}, failure(StorageUnavailable)
	}
	return u, nil
}

// HeldCount counts live messages from sender that wait for a window of the
// grant limit; no turn has started for them.
func (s *Store) HeldCount(ctx context.Context, sender, recipient identity.Binding, now int64) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox WHERE channel=? AND state='pending' AND route=? AND expires_at>?`, channelKey(sender, recipient), RouteHeld, now).Scan(&count); err != nil {
		return 0, failure(StorageUnavailable)
	}
	return count, nil
}
