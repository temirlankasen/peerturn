package daemon

import (
	"github.com/temirlankasen/peerturn/internal/codec"
	"github.com/temirlankasen/peerturn/internal/localipc"
)

// Admitting an invitation or a join takes more room than its own record. The
// exchanges already open still have to write a claim, grants, a peer record and
// this side's packet, and a working link reserves every outgoing packet in the
// journal first. A refusal here changes nothing; a journal that no longer fits
// stops the daemon.
const (
	// journalHeadroom is kept for what established links write.
	journalHeadroom = 1 << 20
	// exchangeReserve is what one open exchange can still add.
	exchangeReserve = 32 << 10
)

func (d *Daemon) journalRoom() error {
	raw, err := codec.Canonical(d.state)
	if err != nil {
		return err
	}
	// The newcomer needs room for its record and for its later growth.
	open := 2
	for _, i := range d.state.Issued {
		if !i.Terminal && !i.Sent && i.Claim == nil {
			open++
		}
	}
	for _, j := range d.state.Joining {
		if !j.Terminal && !j.Complete {
			open++
		}
	}
	if len(raw)+open*exchangeReserve+journalHeadroom > journalLimit {
		return localipc.Explain("backpressure", "rejected", "The local journal has no room for another invitation or join. Existing links keep working; records of unanswered ones expire by themselves within a month.")
	}
	return nil
}
