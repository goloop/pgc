package pgwire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var errCopyDirection = errors.New("pgwire: COPY direction does not match the stream")

// Copy runs exactly one COPY statement on an unnamed portal. Supply a
// source for FROM STDIN or a destination for TO STDOUT, never both.
func (c *Conn) Copy(ctx context.Context, sql string, src io.Reader, dst io.Writer) (int64, error) {
	sql = strings.TrimSpace(sql)
	if (src == nil) == (dst == nil) || len(sql) < 5 || !strings.EqualFold(sql[:4], "COPY") ||
		!strings.ContainsRune(" \t\r\n\f\v(", rune(sql[4])) {
		return 0, errors.New("pgwire: expected COPY and one stream")
	}
	parse, err := parseMessage("", sql)
	if err != nil {
		return 0, err
	}
	x, err := c.begin(ctx)
	if err != nil {
		return 0, err
	}
	bind, _ := bindMessage(nil)
	if err := c.send('P', parse); err != nil {
		return 0, x.fail(err)
	}
	if err := c.send('B', bind); err != nil {
		return 0, x.fail(err)
	}
	x.executing, x.syncPending = true, true
	if err := c.send('E', executeAll); err != nil {
		return 0, x.fail(err)
	}
	if err := c.sendFlush('H', nil); err != nil {
		return 0, x.fail(err)
	}
	if err := x.expect('1'); err != nil {
		return 0, err
	}
	if err := x.expect('2'); err != nil {
		return 0, err
	}
	typ, body, err := x.read()
	if err != nil {
		return 0, err
	}
	if typ != 'G' && typ != 'H' || !copyDescription(body) {
		return 0, x.fail(errors.New("pgwire: expected COPY FROM STDIN or TO STDOUT"))
	}
	if typ == 'G' {
		return x.copyIn(src)
	}
	if err := x.sync(); err != nil {
		return 0, x.fail(err)
	}
	return x.copyOut(dst)
}

func copyDescription(body []byte) bool {
	if len(body) < 3 || body[0] > 1 {
		return false
	}
	r := readBuf{b: body[1:]}
	n := int(r.int16())
	if n < 0 || len(r.b) != 2*n {
		return false
	}
	for range n {
		if format := r.int16(); format != 0 && format != 1 {
			return false
		}
	}
	return r.end() == nil
}

// PostgreSQL can reject an input row before the source reaches EOF.
// Concurrently read notices and the first terminal frame so a large input
// never fills both sides of the socket. Only the caller touches the source,
// and the receive goroutine is joined before the exchange is finished.
func (x *exchange) copyIn(src io.Reader) (int64, error) {
	var typ byte
	var body []byte
	var readErr error
	done := make(chan struct{})
	go func() {
		typ, body, readErr = x.receive()
		if readErr != nil {
			x.c.Abort()
		}
		close(done)
	}()
	srcErr, writeErr := x.upload(src, done)
	if writeErr != nil {
		x.c.Abort()
	}
	<-done
	if writeErr != nil {
		if typ == 'E' {
			if se := parseServerError(body); se != nil {
				writeErr = errors.Join(se, writeErr)
			}
		}
		return 0, x.fail(errors.Join(srcErr, writeErr))
	}
	typ, body, err := x.response(typ, body, readErr)
	if err != nil {
		return 0, errors.Join(srcErr, err)
	}
	if x.syncPending || srcErr != nil {
		return 0, x.fail(errors.Join(srcErr, errors.New("pgwire: unexpected COPY input completion")))
	}
	return x.copyResult(typ, body)
}

func (x *exchange) upload(src io.Reader, done <-chan struct{}) (inputErr, wireErr error) {
	buf := make([]byte, 32<<10)
	if src == nil {
		inputErr = errCopyDirection
	}
	empty := 0
	for inputErr == nil {
		select {
		case <-done:
			return nil, nil
		case <-x.ctx.Done():
			inputErr = x.ctx.Err()
			continue
		default:
		}
		n, err := src.Read(buf)
		if n < 0 || n > len(buf) {
			inputErr = errors.New("pgwire: invalid COPY read count")
			break
		}
		if n > 0 {
			empty = 0
			if sendErr := x.c.sendFlush('d', buf[:n]); sendErr != nil {
				return nil, sendErr
			}
		} else if err == nil {
			empty++
			if empty >= 100 {
				inputErr = io.ErrNoProgress
				break
			}
		}
		if err == io.EOF {
			break
		}
		inputErr = err
	}
	if inputErr == nil {
		inputErr = x.ctx.Err()
	}
	if inputErr == nil {
		wireErr = x.c.send('c', nil)
	} else {
		// Keep local file paths and other source error details off the wire.
		wireErr = x.c.send('f', []byte("client stopped COPY input\x00"))
	}
	if wireErr == nil {
		wireErr = x.sync()
	}
	return inputErr, wireErr
}

func (x *exchange) copyOut(dst io.Writer) (int64, error) {
	var dstErr error
	if dst == nil {
		dstErr = errCopyDirection
	}
	for {
		if dstErr != nil {
			if err := x.boundDrain(); err != nil {
				return 0, x.fail(errors.Join(dstErr, err))
			}
		}
		typ, body, err := x.read()
		if err != nil {
			return 0, errors.Join(dstErr, err)
		}
		switch typ {
		case 'd':
			if dstErr == nil {
				dstErr = x.ctx.Err()
			}
			if dstErr == nil {
				n, err := dst.Write(body)
				if err == nil && n != len(body) {
					err = io.ErrShortWrite
				}
				dstErr = err
			}
		case 'c':
			if len(body) != 0 {
				return 0, x.fail(errors.Join(dstErr, errors.New("pgwire: malformed CopyDone")))
			}
			typ, body, err = x.read()
			if err != nil {
				return 0, errors.Join(dstErr, err)
			}
			n, err := x.copyResult(typ, body)
			if dstErr != nil {
				return 0, errors.Join(dstErr, err)
			}
			return n, err
		default:
			return 0, x.fail(errors.Join(dstErr, fmt.Errorf("pgwire: unexpected COPY response %q", typ)))
		}
	}
}

func (x *exchange) copyResult(typ byte, body []byte) (int64, error) {
	r := readBuf{b: body}
	count, ok := strings.CutPrefix(r.cstring(), "COPY ")
	n, err := strconv.ParseInt(count, 10, 64)
	if typ != 'C' || r.end() != nil || !ok || err != nil || n < 0 {
		return 0, x.fail(errors.New("pgwire: invalid COPY result"))
	}
	typ, body, err = x.read()
	if err != nil {
		return 0, err
	}
	if typ != 'Z' {
		return 0, x.fail(errors.New("pgwire: expected ReadyForQuery after COPY"))
	}
	if err := x.ready(body); err != nil {
		return 0, err
	}
	return n, nil
}
