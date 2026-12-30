package pgwire

import (
	"context"
	"errors"
	"fmt"
)

// Subscribe registers the handler before issuing LISTEN so notifications
// delivered between CommandComplete and ReadyForQuery are not lost.
func (c *Conn) Subscribe(ctx context.Context, script string, notify func(int32, string, string)) error {
	c.notify = notify
	s, err := c.Simple(ctx, script)
	if err != nil {
		return err
	}
	if err := s.Drain(); err != nil {
		return err
	}
	if s.Tag() != "LISTEN" || c.TxStatus() != 'I' {
		return c.fail(errors.New("pgwire: missing LISTEN acknowledgement"))
	}
	return nil
}

// ReceiveNotifications drives an idle, dedicated session until a server
// error, disconnect or cancellation. A partial frame never crosses a
// reconnect. Cancelling an idle read needs no CancelRequest.
func (c *Conn) ReceiveNotifications(ctx context.Context) error {
	if !c.Ready() || c.notify == nil {
		return errors.New("pgwire: expected a subscribed session")
	}
	c.busy = true
	stop := context.AfterFunc(ctx, c.Abort)
	defer stop()
	for {
		typ, body, err := c.recv()
		if err != nil {
			return c.fail(err)
		}
		if handled, err := c.async(typ, body); err != nil {
			return c.fail(err)
		} else if handled {
			continue
		}
		if typ == 'E' {
			if se := parseServerError(body); se != nil {
				return c.fail(se)
			}
		}
		return c.fail(fmt.Errorf("pgwire: unexpected idle message %q", typ))
	}
}
