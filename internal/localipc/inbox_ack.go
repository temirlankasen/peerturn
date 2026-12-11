package localipc

import (
	"encoding/json"
	"fmt"

	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

// HeldNotice explains routing "held" in words for the CLI and MCP output, so an
// agent does not take a held message for one that runs. The page keeps the
// shape every client since 0.2.2 decodes; only this text is added beside it.
func HeldNotice(raw json.RawMessage) string {
	var page struct {
		Messages []struct {
			Routing string `json:"routing"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &page) != nil {
		return ""
	}
	held := 0
	for _, message := range page.Messages {
		if message.Routing == "held" {
			held++
		}
	}
	if held == 0 {
		return ""
	}
	return fmt.Sprintf(`%d message(s) above have routing "held": they wait for the grant limit and no turn has started for them; reading them starts nothing. Each starts one in its sender's order when the limit allows.`, held)
}

// InformDeliveryIDs validates one bounded inbox page before a caller can confirm
// that its no-wake messages were written to the selected CLI or MCP output.
func InformDeliveryIDs(raw json.RawMessage) ([]string, error) {
	var page struct {
		Messages []struct {
			MessageID string `json:"message_id"`
			Peer      string `json:"peer"`
			BodyUTF8  string `json:"body_utf8"`
			Routing   string `json:"routing"`
			State     string `json:"state"`
			Stage     string `json:"stage"`
		} `json:"messages"`
		NextCursor string `json:"next_cursor,omitempty"`
	}
	if codec.Decode(raw, MaxFrame, &page) != nil || page.Messages == nil || len(page.Messages) > 24 || (page.NextCursor != "" && !protocol.ValidID(page.NextCursor)) {
		return nil, NewError("invalid_response", "pending")
	}
	ids := make([]string, 0, len(page.Messages))
	seen := make(map[string]bool, len(page.Messages))
	for _, message := range page.Messages {
		if !protocol.ValidID(message.MessageID) || message.Routing == "" || len(message.Routing) > 64 || seen[message.MessageID] {
			return nil, NewError("invalid_response", "pending")
		}
		seen[message.MessageID] = true
		// This is the durable inbox no-wake lane, including stored replies. The
		// daemon rechecks the route and current authority before changing state.
		if message.Routing == "inbox_no_wake" {
			ids = append(ids, message.MessageID)
		}
	}
	return ids, nil
}
