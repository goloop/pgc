package pg

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goloop/pgc/internal/pgwire"
)

// Notification is a delivered NOTIFY or a gap in delivery. Reconnected
// signals a period of unknown loss. Dropped counts known local losses.
// Refresh durable state on either indication, even for an empty Channel.
type Notification struct {
	PID         int32  // Backend that sent the notification.
	Channel     string // Exact channel name, or empty for a gap alone.
	Payload     string // Payload supplied by the sending session.
	Reconnected bool   // Listening resumed after a connection loss.
	Dropped     uint64 // Notifications dropped locally before this event.
}

// ErrListenerClosed is returned by Receive after Close.
var ErrListenerClosed = errors.New("pg: listener closed")

const (
	notificationLimit = 64
	notificationBytes = 1 << 20
)

// Listener owns a dedicated connection outside the SQL pool. It restores
// its subscriptions after a disconnect. Always call Close when finished.
type Listener struct {
	cancel context.CancelFunc
	done   chan struct{}
	ready  chan struct{}

	mu                 sync.Mutex
	queue              [notificationLimit]Notification
	head, count, bytes int
}

// NewListener establishes all subscriptions before returning. Channel
// names are literal identifiers. Use a direct session for notifications.
func (c *Connector) NewListener(channels ...string) (*Listener, error) {
	return c.NewListenerContext(context.Background(), channels...)
}

// NewListenerContext is NewListener with a context that bounds the first
// connection and subscription. Once it returns, cancelling the context
// has no effect and only Close stops the listener.
func (c *Connector) NewListenerContext(ctx context.Context, channels ...string) (*Listener, error) {
	return c.newListener(ctx, channels)
}

// Listen uses a dedicated session and calls wake after first subscribing,
// after restoring a connection and when a notification arrives. It blocks
// until cancellation or an initial connection error. Keep wake short and
// poll durable state independently, since delivery can have gaps.
func (c *Connector) Listen(ctx context.Context, channel string, wake func()) error {
	if wake == nil {
		return errors.New("pg: missing wake callback")
	}
	l, err := c.newListener(ctx, []string{channel})
	if err != nil {
		return err
	}
	defer l.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wake()
		if _, err := l.Receive(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
}

func listenScript(channels []string) (string, error) {
	if len(channels) == 0 {
		return "", errors.New("pg: specify a channel")
	}
	seen := make(map[string]bool)
	var b strings.Builder
	for _, ch := range channels {
		if ch == "" || len(ch) > 63 || !utf8.ValidString(ch) || strings.IndexByte(ch, 0) >= 0 {
			return "", errors.New("pg: invalid notification channel")
		}
		if seen[ch] {
			continue
		}
		seen[ch] = true
		b.WriteString("LISTEN \"")
		b.WriteString(strings.ReplaceAll(ch, "\"", "\"\""))
		b.WriteString("\";")
	}
	return b.String(), nil
}

func (c *Connector) newListener(start context.Context, channels []string) (*Listener, error) {
	if c.cfg.ProxyMode {
		return nil, errors.New("pg: LISTEN requires a session connection")
	}
	script, err := listenScript(channels)
	if err != nil {
		return nil, err
	}
	l := &Listener{done: make(chan struct{}), ready: make(chan struct{}, 1)}
	wire, err := l.subscribe(start, c, script, false)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(start))
	l.cancel = cancel
	go l.run(ctx, c, script, wire)
	return l, nil
}

func (l *Listener) subscribe(ctx context.Context, c *Connector, script string, reconnect bool) (*pgwire.Conn, error) {
	wire, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	timeout := c.cfg.ConnectTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// A notification can arrive before ReadyForQuery. Place the gap in
	// front of the first such event, or signal it immediately on success.
	resumed := func() {
		if reconnect {
			l.enqueue(Notification{Reconnected: true})
			reconnect = false
		}
	}
	err = wire.Subscribe(ctx, script, func(pid int32, ch, payload string) {
		resumed()
		l.enqueue(Notification{PID: pid, Channel: ch, Payload: payload})
	})
	if err != nil {
		_ = wire.Close()
		return nil, err
	}
	resumed()
	return wire, nil
}

func (l *Listener) run(ctx context.Context, c *Connector, script string, wire *pgwire.Conn) {
	defer close(l.done)
	for {
		_ = wire.ReceiveNotifications(ctx)
		_ = wire.Close()
		for backoff := 50 * time.Millisecond; ; backoff = min(backoff*2, 5*time.Second) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			var err error
			wire, err = l.subscribe(ctx, c, script, true)
			if err == nil {
				break
			}
		}
	}
}

func (l *Listener) signal() {
	select {
	case l.ready <- struct{}{}:
	default:
	}
}

func (l *Listener) pop() Notification {
	n := l.queue[l.head]
	l.queue[l.head] = Notification{}
	l.head = (l.head + 1) % notificationLimit
	l.count--
	l.bytes -= len(n.Channel) + len(n.Payload)
	return n
}

// On overflow keep the newest events and carry gap information forward.
// The reader never waits for application code to make space.
func (l *Listener) enqueue(n Notification) {
	l.mu.Lock()
	defer l.mu.Unlock()
	size := len(n.Channel) + len(n.Payload)
	if size > notificationBytes {
		n = Notification{Dropped: 1}
		size = 0
	}
	for l.count == notificationLimit || l.bytes+size > notificationBytes {
		old := l.pop()
		next := &n
		if l.count != 0 {
			next = &l.queue[l.head]
		}
		next.Reconnected = next.Reconnected || old.Reconnected
		next.Dropped += old.Dropped
		if old.Channel != "" {
			next.Dropped++
		}
	}
	l.queue[(l.head+l.count)%notificationLimit] = n
	l.count++
	l.bytes += size
	l.signal()
}

// Receive waits for the next event. Cancelling ctx stops only this wait.
// The listener keeps receiving and reconnecting until Close.
func (l *Listener) Receive(ctx context.Context) (Notification, error) {
	for {
		if err := ctx.Err(); err != nil {
			return Notification{}, err
		}
		select {
		case <-l.done:
			return Notification{}, ErrListenerClosed
		default:
		}
		l.mu.Lock()
		if l.count > 0 {
			n := l.pop()
			if l.count > 0 {
				l.signal()
			}
			l.mu.Unlock()
			return n, nil
		}
		l.mu.Unlock()
		select {
		case <-l.done:
			return Notification{}, ErrListenerClosed
		case <-ctx.Done():
			return Notification{}, ctx.Err()
		case <-l.ready:
		}
	}
}

// Close stops reconnects, closes the active session and unblocks Receive.
// It is safe to call repeatedly or concurrently with Receive.
func (l *Listener) Close() error {
	l.cancel()
	<-l.done
	return nil
}
