package daemon

import (
	"context"
	"crypto/ecdh"

	"github.com/temirlankasen/peerturn/internal/codec"
	peercrypto "github.com/temirlankasen/peerturn/internal/crypto"
	"github.com/temirlankasen/peerturn/internal/envelope"
	"github.com/temirlankasen/peerturn/internal/fault"
	"github.com/temirlankasen/peerturn/internal/grant"
	"github.com/temirlankasen/peerturn/internal/identity"
	"github.com/temirlankasen/peerturn/internal/protocol"
)

type handshake struct {
	InviteID        string `json:"invite_id"`
	ClaimID         string `json:"claim_id"`
	ForwardGrant    string `json:"forward_grant,omitempty"`
	ReturnGrantHash string `json:"return_grant_hash"`
	Hello           bool   `json:"hello"`
	// NextSeq announces the sender's next data sequence on a relinked pair.
	// It is omitted on a first link, which older peers decode strictly.
	NextSeq uint64 `json:"next_seq,omitempty"`
	// Grant and Floor make a link update rather than a hello: a renewed grant
	// for the receiver's sends and the sender's highest lost sequence.
	Grant string `json:"grant,omitempty"`
	Floor uint64 `json:"floor,omitempty"`
	// Heartbeat and Version make a presence update; see presence.go.
	Heartbeat bool   `json:"heartbeat,omitempty"`
	Version   string `json:"version,omitempty"`
}

func invalidHandshake() error   { return fault.New(fault.InvalidInvite) }
func grantHash(s string) string { return grant.Hash(s) }

func (d *Daemon) handshakePacket(p *peerState, hello handshake) (protocol.EncryptedPacket, error) {
	return d.handshakePacketTTL(p, hello, messageTTL)
}

// handshakePacketTTL bounds how long the relay keeps the packet; a heartbeat
// to an absent peer must not pile up for a week.
func (d *Daemon) handshakePacketTTL(p *peerState, hello handshake, ttl int64) (protocol.EncryptedPacket, error) {
	return d.handshakePacketAt(p, hello, ttl, unixNow())
}

// handshakePacketAt lets the packet live from now. A caller that admitted
// something passes the clock read its checks used, so a pause between the
// check and the signature cannot stretch the packet's life.
func (d *Daemon) handshakePacketAt(p *peerState, hello handshake, ttl, now int64) (protocol.EncryptedPacket, error) {
	cert, err := identity.VerifyChain(p.Chain, identity.RootFingerprint(p.Chain.RootPublicKey), now)
	if err != nil {
		return protocol.EncryptedPacket{}, err
	}
	g, err := grant.Verify(p.Outgoing, cert, d.cert, 1, now)
	if err != nil {
		return protocol.EncryptedPacket{}, err
	}
	if next := d.state.Sequences[peerID(p.Chain)] + 1; hello.Hello && next > 1 {
		hello.NextSeq = next
	}
	body, err := codec.Canonical(hello)
	if err != nil {
		return protocol.EncryptedPacket{}, err
	}
	id := randomID()
	expiry := min(now+ttl, g.ExpiresAt)
	m := protocol.MessagePayload{MessageID: id, FromSession: d.cert.SessionID, FromSessionEpoch: d.cert.SessionEpoch, ToSession: cert.SessionID, ToSessionEpoch: cert.SessionEpoch, SenderSeq: 1, GrantID: g.GrantID, GrantEpoch: 1, GrantHash: grant.Hash(p.Outgoing), Kind: protocol.GrantUpdate, BodyUTF8: string(body), CreatedAt: now, ExpiresAt: expiry, ConversationID: randomID(), BudgetID: randomID()}
	h := protocol.RoutingHeader{WireVersion: 1, Suite: protocol.Suite, DstMailbox: routeMailbox(p.RoutingKey), RoutePermitID: routePermit(d.routingPublic()), MessageID: id, RecipientKeyEpoch: cert.KeyEpoch, ExpiresAt: expiry}
	key, err := ecdh.X25519().NewPublicKey(cert.EncryptionKey)
	if err != nil {
		return protocol.EncryptedPacket{}, err
	}
	return envelope.Seal(h, m, d.signingKey(), key)
}

// Bootstrap is a separate typed control restricted to a locally approved pending
// invitation. It cannot become message admission, model input, or arbitrary grants.
// now is one clock read for every check that admits the packet; an answer
// created here lives from that same read.
func (d *Daemon) acceptHandshake(ctx context.Context, p *peerState, packet protocol.EncryptedPacket, seq uint64, verified *protocol.MessagePayload, now int64) (bool, error) {
	aad, err := packet.Header.Canonical()
	if err != nil {
		return false, err
	}
	compact, err := peercrypto.Open(d.key, packet.Enc, aad, packet.Ciphertext)
	if err != nil {
		return false, err
	}
	cert, err := identity.VerifyChain(p.Chain, identity.RootFingerprint(p.Chain.RootPublicKey), now)
	if err != nil {
		return false, err
	}
	raw, err := peercrypto.Verify(string(compact), identity.RootFingerprint(cert.SigningKey), peercrypto.MessageType, cert.SigningKey)
	if err != nil {
		return false, err
	}
	var signed envelope.SignedMessage
	if err = codec.Decode(raw, protocol.MaxPlaintext, &signed); err != nil {
		return false, err
	}
	m := signed.Message
	*verified = m
	if m.Kind != protocol.GrantUpdate {
		return false, nil
	}
	if signed.Header != packet.Header || m.Validate() != nil || packet.Header.DstMailbox != d.mailbox() || packet.Header.RoutePermitID != routePermit(p.RoutingKey) || m.MessageID != packet.Header.MessageID || m.ExpiresAt != packet.Header.ExpiresAt || m.FromSession != cert.SessionID || m.FromSessionEpoch != cert.SessionEpoch || m.ToSession != d.cert.SessionID || m.ToSessionEpoch != d.cert.SessionEpoch || packet.Header.RecipientKeyEpoch != d.cert.KeyEpoch || m.CreatedAt > now || m.ExpiresAt <= now {
		return true, invalidHandshake()
	}
	incoming := p.incomingFor(m.GrantHash)
	g, err := grant.Verify(incoming, d.cert, cert, 1, now)
	if err != nil {
		return true, err
	}
	if m.GrantID != g.GrantID || m.GrantHash != grant.Hash(incoming) || m.GrantEpoch != 1 || m.CreatedAt < g.NotBefore || m.ExpiresAt > g.ExpiresAt {
		return true, invalidHandshake()
	}
	var hello handshake
	if err = codec.Decode([]byte(m.BodyUTF8), 32<<10, &hello); err != nil {
		return true, invalidHandshake()
	}
	wire, err := codec.Canonical(packet)
	if err != nil {
		return true, err
	}
	if !hello.Hello {
		if !p.connected() {
			return true, invalidHandshake()
		}
		if err = d.acceptLinkUpdate(ctx, p, cert, hello); err != nil {
			return true, err
		}
		if err = d.markSeen(p); err != nil {
			return true, err
		}
		_, err = d.db.CommitTransport(ctx, d.mailbox(), seq, wire, unixNow())
		d.signal()
		return true, err
	}
	if j := d.state.Joining[hello.InviteID]; j != nil {
		if j.Terminal || peerID(j.Descriptor.Inviter) != peerID(p.Chain) || hello.ClaimID != j.Claim.ClaimID || hello.ReturnGrantHash != grant.Hash(j.Claim.ReturnGrant) || hello.ForwardGrant == "" {
			return true, invalidHandshake()
		}
		forward, verifyErr := grant.Verify(hello.ForwardGrant, cert, d.cert, 1, now)
		if verifyErr != nil {
			return true, verifyErr
		}
		if forward.Scope != grant.Coauthor {
			return true, invalidHandshake()
		}
		if j.Complete && (j.ResponseID != m.MessageID || j.ResponseDigest != peercrypto.Digest(wire)) {
			return true, invalidHandshake()
		}
		if !j.Complete {
			p.Outgoing = hello.ForwardGrant
			if err = d.installGrant(ctx, p.Outgoing, p.Chain, d.state.Chain); err != nil {
				return true, err
			}
			if err = d.db.RaiseReplayFloor(ctx, cert.Binding, d.cert.Binding, hello.NextSeq-min(hello.NextSeq, 1)); err != nil {
				return true, err
			}
			ack, ackErr := d.handshakePacketAt(p, handshake{InviteID: hello.InviteID, ClaimID: hello.ClaimID, ReturnGrantHash: grant.Hash(j.Claim.ReturnGrant), Hello: true}, messageTTL, now)
			if ackErr != nil {
				return true, ackErr
			}
			j.Complete = true
			j.ResponseID = m.MessageID
			j.ResponseDigest = peercrypto.Digest(wire)
			j.Ack = &ack
			p.HelloReceived = true
			p.HelloSent = true
			if err = d.save(); err != nil {
				return true, err
			}
			d.logger().Info("link established", "peer", shortID(peerID(p.Chain)), "role", "joiner")
		}
	} else if i := d.state.Issued[hello.InviteID]; i != nil && i.Claim != nil {
		if i.Terminal || replaced(p, i) || peerID(i.Claim.Claimant) != peerID(p.Chain) || hello.ClaimID != i.Claim.ClaimID || hello.ReturnGrantHash != grant.Hash(i.Claim.ReturnGrant) || hello.ForwardGrant != "" {
			return true, invalidHandshake()
		}
		if err = d.db.RaiseReplayFloor(ctx, cert.Binding, d.cert.Binding, hello.NextSeq-min(hello.NextSeq, 1)); err != nil {
			return true, err
		}
		// The claimant can answer only a hello it holds, so a valid answer also
		// proves the hello was delivered, even if the relay's receipt was lost.
		p.HelloReceived, p.HelloSent, i.Sent = true, true, true
		if err = d.save(); err != nil {
			return true, err
		}
		d.logger().Info("link established", "peer", shortID(peerID(p.Chain)), "role", "inviter")
	} else {
		return true, invalidHandshake()
	}
	// The hello's NextSeq may have lifted the floor under a data packet that
	// overtook it: send flushes at once, the acknowledgement waits for a sync.
	if err = d.recheckParked(ctx, p); err != nil {
		return true, err
	}
	if err = d.markSeen(p); err != nil {
		return true, err
	}
	_, err = d.db.CommitTransport(ctx, d.mailbox(), seq, wire, unixNow())
	d.signal()
	return true, err
}
