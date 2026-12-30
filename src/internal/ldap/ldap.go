// Package ldap is a small LDAP client. It knows what a login with Active Directory needs: TLS, a name with a password, and a search.
package ldap

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"
)

// Codes of answers that matter here.
const (
	StrongerAuth       = 8
	Confidential       = 13
	InvalidCredentials = 49
)

// Error is an answer that is not a success.
type Error struct {
	Code int
	Text string // what the server says about it
}

func (e *Error) Error() string {
	name := map[int]string{1: "operations error", 2: "protocol error", 3: "time limit exceeded", 4: "size limit exceeded", 8: "a stronger authentication is required", 10: "referral", 13: "confidentiality is required", 32: "no such object", 34: "wrong name",
		48: "inappropriate authentication", 49: "wrong name or password", 50: "not allowed", 51: "the server is busy", 52: "the server is not available", 53: "the server does not want to do this"}[e.Code]
	if name == "" {
		name = "error"
	}
	if e.Text == "" {
		return fmt.Sprintf("LDAP: %s (%d)", name, e.Code)
	}
	return fmt.Sprintf("LDAP: %s (%d): %s", name, e.Code, e.Text)
}

// ErrNoTLS is the answer of a server that does not want to begin the encryption. Usually it has no certificate.
var ErrNoTLS = errors.New("the server does not begin the encryption")

// Conn is one connection. It must not be used at the same time by several goroutines.
type Conn struct {
	OnClose func() // is called at the end

	c    net.Conn
	r    *bufio.Reader
	id   int64
	stop func() bool
}

// How a connection is encrypted.
const (
	TLS      = "tls"      // from the beginning
	StartTLS = "starttls" // after the first message
	None     = "none"
)

// Open begins to talk over a connection. The connection ends with ctx, and also if there is an error here.
func Open(ctx context.Context, n net.Conn, security string, conf *tls.Config) (*Conn, error) {
	if t, ok := ctx.Deadline(); ok {
		n.SetDeadline(t)
	}
	c := &Conn{c: n, r: bufio.NewReader(n)}
	c.stop = context.AfterFunc(ctx, func() { n.Close() })
	switch security {
	case None:
		return c, nil
	case StartTLS:
		_, err := c.extended("1.3.6.1.4.1.1466.20037")
		var e *Error
		if errors.As(err, &e) {
			err = ErrNoTLS
		} else if err == nil && c.r.Buffered() > 0 { // something was sent before the encryption began
			err = errFormat
		}
		if err != nil {
			c.stop()
			n.Close()
			return nil, err
		}
	}
	t := tls.Client(n, conf)
	if err := t.HandshakeContext(ctx); err != nil {
		c.stop()
		n.Close()
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
			err = ErrNoTLS
		}
		return nil, err
	}
	c.c, c.r = t, bufio.NewReader(t)
	return c, nil
}

// State tells about the encryption.
func (c *Conn) State() (tls.ConnectionState, bool) {
	if t, ok := c.c.(*tls.Conn); ok {
		return t.ConnectionState(), true
	}
	return tls.ConnectionState{}, false
}

func (c *Conn) Close() {
	c.stop()
	c.c.SetWriteDeadline(time.Now().Add(time.Second))
	c.c.Write(tlv(tagSequence, number(tagInt, c.id+1), []byte{0x42, 0})) // the polite end
	c.c.Close()
	if c.OnClose != nil {
		c.OnClose()
	}
}

func (c *Conn) send(op []byte) error {
	c.id++
	_, err := c.c.Write(tlv(tagSequence, number(tagInt, c.id), op))
	return err
}

// answer reads the next message for the last request.
func (c *Conn) answer() (value, error) {
	for {
		b, err := receive(c.r)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = errors.New("the server has closed the connection")
		}
		if err != nil {
			return value{}, err
		}
		id, rest, err := next(b)
		if err != nil {
			return value{}, err
		}
		op, _, err := next(rest)
		if err != nil {
			return value{}, err
		}
		switch n, err := id.number(); {
		case err != nil || id.tag != tagInt:
			return value{}, errFormat
		case n == c.id:
			return op, nil
		case n == 0: // the server says that it ends the connection
			if err := result(op.data); err != nil {
				return value{}, err
			}
			return value{}, errFormat
		}
	}
}

// result reads the part that all answers have: code, name, text.
func result(b []byte) error {
	l, err := all(b)
	if err != nil {
		return err
	}
	if len(l) < 3 || l[0].tag != tagEnum {
		return errFormat
	}
	n, err := l[0].number()
	if err != nil {
		return err
	}
	if n != 0 {
		return &Error{int(n), string(trimZero(l[2].data))}
	}
	return nil
}

func trimZero(b []byte) []byte { // Active Directory ends its texts with a zero
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

// Bind logs in with a name and a password.
func (c *Conn) Bind(name, password string) error {
	if password == "" || name == "" { // that would be an anonymous login, and the server would call it a success
		return &Error{InvalidCredentials, ""}
	}
	if err := c.send(tlv(0x60, number(tagInt, 3), text(tagString, name), text(0x80, password))); err != nil {
		return err
	}
	op, err := c.answer()
	if err != nil {
		return err
	}
	if op.tag != 0x61 {
		return errFormat
	}
	return result(op.data)
}

// extended sends a request that has only a number, and returns the value of the answer.
func (c *Conn) extended(oid string) (string, error) {
	if err := c.send(tlv(0x77, text(0x80, oid))); err != nil {
		return "", err
	}
	op, err := c.answer()
	if err != nil {
		return "", err
	}
	if op.tag != 0x78 {
		return "", errFormat
	}
	if err := result(op.data); err != nil {
		return "", err
	}
	l, _ := all(op.data)
	for _, v := range l[3:] {
		if v.tag == 0x8b {
			return string(v.data), nil
		}
	}
	return "", nil
}

// WhoAmI asks the server who has logged in. Active Directory answers "u:DOMAIN\name".
func (c *Conn) WhoAmI() (string, error) { return c.extended("1.3.6.1.4.1.4203.1.11.3") }

// Where a search looks.
const (
	Base = 0 // only this entry
	Tree = 2 // this entry and everything below it
)

// Filter is a condition of a search. The values are sent as they are, so nothing in them has a special meaning.
type Filter []byte

func Is(attribute, value string) Filter {
	return tlv(0xa3, text(tagString, attribute), text(tagString, value))
}
func Has(attribute string) Filter { return text(0x87, attribute) }
func And(l ...Filter) Filter      { return tlv(0xa0, join(l)...) }
func Or(l ...Filter) Filter       { return tlv(0xa1, join(l)...) }

func join(l []Filter) [][]byte {
	out := make([][]byte, len(l))
	for i, f := range l {
		out[i] = f
	}
	return out
}

// Entry is something in the directory.
type Entry struct {
	DN     string
	Values map[string][][]byte // the names as they were asked for
}

// Text returns the first value of an attribute.
func (e *Entry) Text(attribute string) string {
	if l := e.Values[attribute]; len(l) > 0 {
		return string(l[0])
	}
	return ""
}

// Search returns the entries that fit, at most limit. If there are more, the rest is left out.
func (c *Conn) Search(base string, scope int, f Filter, limit int, attributes ...string) ([]Entry, error) {
	names := make([][]byte, len(attributes))
	asked := map[string]string{}
	for i, a := range attributes {
		names[i] = text(tagString, a)
		asked[lower(a)] = a
	}
	if err := c.send(tlv(0x63, text(tagString, base), number(tagEnum, int64(scope)), number(tagEnum, 0), number(tagInt, int64(limit)), number(tagInt, 15), boolean(false), f, tlv(tagSequence, names...))); err != nil {
		return nil, err
	}
	var out []Entry
	for {
		op, err := c.answer()
		if err != nil {
			return nil, err
		}
		switch op.tag {
		case 0x64:
			e, err := entry(op.data, asked)
			if err != nil {
				return nil, err
			}
			if len(out) < limit {
				out = append(out, e)
			}
		case 0x73: // another server knows more, that does not matter
		case 0x65:
			err := result(op.data)
			var e *Error
			if errors.As(err, &e) && e.Code == 4 && len(out) >= limit { // more than the limit
				err = nil
			}
			return out, err
		default:
			return nil, errFormat
		}
	}
}

func entry(b []byte, asked map[string]string) (Entry, error) {
	e := Entry{Values: map[string][][]byte{}}
	l, err := all(b)
	if err != nil || len(l) < 2 {
		return e, errFormat
	}
	e.DN = string(l[0].data)
	list, err := all(l[1].data)
	if err != nil {
		return e, err
	}
	for _, a := range list {
		p, err := all(a.data)
		if err != nil || len(p) < 2 {
			return e, errFormat
		}
		vals, err := all(p[1].data)
		if err != nil {
			return e, err
		}
		name := string(p[0].data)
		if x, ok := asked[lower(name)]; ok {
			name = x
		}
		for _, v := range vals {
			e.Values[name] = append(e.Values[name], v.data)
		}
	}
	return e, nil
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}
