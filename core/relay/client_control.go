package relay

import (
	"context"
	"time"
)

const rotateSize = 56

// RotateInvite invalidates the previous join capability and returns the host's
// updated session. Existing room members retain their own resume credentials.
func (c *Client) RotateInvite(ctx context.Context) (Session, error) {
	c.op.Lock()
	defer c.op.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer cancel()
	defer stop()

	c.mu.Lock()
	if err := c.statusLocked(); err != nil {
		c.mu.Unlock()
		return Session{}, err
	}
	if !c.stats.Connected {
		c.mu.Unlock()
		return Session{}, CodeOffline
	}
	if c.state.PeerID != c.state.HostPeerID {
		c.mu.Unlock()
		return Session{}, CodeUnauthorized
	}
	now := time.Now()
	if c.rotateID == (requestID{}) || !now.Before(c.rotateUntil) {
		c.rotateID = requestID(randomID())
		c.rotateUntil = now.Add(requestTTL)
	}
	id := c.rotateID
	responses := make(chan Packet, 1)
	c.rotateReply = responses
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.rotateReply = nil
		c.mu.Unlock()
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return Session{}, ctx.Err()
		case <-timer.C:
			c.mu.Lock()
			err := c.sendLocked(RotateInvite, ControlChannel, 0, id[:])
			c.mu.Unlock()
			if err != nil {
				return Session{}, err
			}
			timer.Reset(250 * time.Millisecond)
		case p := <-responses:
			if p.Kind == Error {
				return Session{}, ErrorCode(p.Payload[16])
			}
			key := Credential(p.Payload[16:48])
			expiry := int64(be.Uint64(p.Payload[48:]))
			if key == (Credential{}) || expiry == 0 {
				return Session{}, ErrWire
			}
			c.mu.Lock()
			c.state.JoinCapability, c.state.InviteExpiresAt = key, expiry
			c.rotateID = requestID{}
			state := c.state
			c.mu.Unlock()
			return state, nil
		}
	}
}

// Leave tells the relay to remove this member. A host leaving closes the room.
// The UDP notification is best effort. Local resources are always released.
func (c *Client) Leave() error {
	return c.leave(Leave)
}

func (c *Client) EndRoom() error {
	c.mu.Lock()
	allowed := c.state.PeerID != 0 && c.state.PeerID == c.state.HostPeerID
	c.mu.Unlock()
	if !allowed {
		return CodeUnauthorized
	}
	return c.leave(CloseRoom)
}

func (c *Client) leave(kind Kind) error {
	c.mu.Lock()
	err := c.sendLocked(kind, ControlChannel, 0, nil)
	c.mu.Unlock()
	c.Close()
	return err
}

// Close releases the local client. The relay retains the member during the
// configured idle and resume periods, allowing a later ResumeSession.
func (c *Client) Close() {
	c.cancel()
	c.mu.Lock()
	if c.socket != nil {
		c.socket.Close()
	}
	c.stats.Connected = false
	c.mu.Unlock()
	c.op.Lock()
	if c.pending != nil {
		c.pending.socket.Close()
		c.pending = nil
	}
	c.op.Unlock()
	c.wg.Wait()
}
