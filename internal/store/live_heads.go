package store

import (
	"context"

	"github.com/temirlankasen/peerturn/internal/envelope"
	"github.com/temirlankasen/peerturn/internal/fault"
)

// LiveCursor is where a walk over channel heads stopped; the zero value
// starts at the oldest head.
type LiveCursor struct {
	CreatedAt int64
	Channel   string
}

// liveHeads selects the input each channel would hand to a runtime next:
// its earliest pending live or held message, the one DeliveryIntent's order
// rule lets go first. Later input of a channel never enters a page, so a
// sender whose head waits for its grant's windows cannot fill the page and
// hide another sender's mail. Heads come oldest first, so under the shared
// turn window the longest wait goes first, and the cursor continues past
// the last head of a page, so a walk reaches every channel.
const liveHeads = ` FROM inbox i JOIN grants g ON g.id=i.grant_id WHERE i.state='pending' AND i.lane='data' AND i.route IN (?,?) AND i.expires_at>? AND g.revoked=0 AND g.expires_at>? AND i.epoch=g.epoch AND NOT EXISTS (SELECT 1 FROM inbox e JOIN grants eg ON eg.id=e.grant_id WHERE e.channel=i.channel AND e.sender_seq<i.sender_seq AND e.state='pending' AND e.lane='data' AND e.route IN (?,?) AND e.expires_at>? AND eg.revoked=0 AND eg.expires_at>? AND e.epoch=eg.epoch) AND (i.created_at>? OR i.created_at=? AND i.channel>?) ORDER BY i.created_at,i.channel LIMIT ?`

func (s *Store) liveHeadArgs(after LiveCursor, limit int) ([]any, error) {
	if limit < 1 || limit > 100 {
		return nil, failure(fault.InvalidEncoding)
	}
	now := s.clock().Unix()
	return []any{envelope.Live, RouteHeld, now, now, envelope.Live, RouteHeld, now, now, after.CreatedAt, after.CreatedAt, after.Channel, limit}, nil
}

// LiveHeads is a page of channel heads for a runtime that reads bodies, and
// the cursor after its last head.
func (s *Store) LiveHeads(ctx context.Context, after LiveCursor, limit int) ([]InboxEntry, LiveCursor, error) {
	args, err := s.liveHeadArgs(after, limit)
	if err != nil {
		return nil, after, err
	}
	next := after
	items, err := s.pendingEntries(ctx, &next, `SELECT i.id,i.grant_id,i.body,i.route,i.state,i.conversation_id,i.parent_id,i.budget_id,i.hop,i.created_at,i.channel`+liveHeads, args...)
	return items, next, err
}

// NativeLiveHeads is a page of channel heads for a runtime that frames the
// signed packet, and the cursor after its last head.
func (s *Store) NativeLiveHeads(ctx context.Context, after LiveCursor, limit int) ([]NativeItem, LiveCursor, error) {
	args, err := s.liveHeadArgs(after, limit)
	if err != nil {
		return nil, after, err
	}
	next := after
	items, err := s.nativeItems(ctx, &next, `SELECT i.id,i.grant_id,i.route,i.packet,g.signed,g.hash,i.created_at,i.channel`+liveHeads, args...)
	return items, next, err
}
