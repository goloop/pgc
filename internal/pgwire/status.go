package pgwire

import (
	"errors"
	"strings"
)

// async handles messages that do not consume a response slot.
func (c *Conn) async(typ byte, body []byte) (bool, error) {
	r := readBuf{b: body}
	switch typ {
	case 'S':
		k, v := r.cstring(), r.cstring()
		if err := r.end(); err != nil {
			return true, err
		}
		if k == "" {
			return true, errors.New("pgwire: empty parameter name")
		}
		if c.params == nil {
			c.params = make(map[string]string)
		}
		old, exists := c.params[k]
		if !exists {
			c.paramBytes += len(k)
		}
		c.paramBytes += len(v) - len(old)
		if c.paramBytes > 1<<20 || (!exists && len(c.params) >= 1024) {
			return true, errors.New("pgwire: parameter status limit exceeded")
		}
		c.params[k] = v
		if c.opts.RequireUTF8 && k == "client_encoding" && !strings.EqualFold(v, "UTF8") {
			return true, errors.New("pgwire: the driver requires UTF8 client encoding")
		}
	case 'N':
		notice := parseServerError(body)
		if notice == nil {
			return true, errors.New("pgwire: malformed NoticeResponse")
		}
		if c.opts.OnNotice != nil {
			c.opts.OnNotice(notice)
		}
	case 'A':
		// Notifications can be interleaved with ordinary query replies.
		pid, channel, payload := r.int32(), r.cstring(), r.cstring()
		if err := r.end(); err != nil {
			return true, err
		}
		if c.notify != nil {
			c.notify(pid, channel, payload)
		}
	default:
		return false, nil
	}
	return true, nil
}
