package ldap

import (
	"bufio"
	"errors"
	"io"
)

// LDAP uses a small part of BER: every value has a tag, a length and its bytes.

const (
	tagBool     = 0x01
	tagInt      = 0x02
	tagString   = 0x04
	tagEnum     = 0x0a
	tagSequence = 0x30
)

const maxMessage = 8 << 20 // bytes; no answer that logd asks for is as large

var errFormat = errors.New("this is not a correct LDAP message")

// tlv writes one value that consists of the given parts.
func tlv(tag byte, parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	b := make([]byte, 0, n+6)
	b = append(b, tag)
	switch {
	case n < 0x80:
		b = append(b, byte(n))
	case n < 0x100:
		b = append(b, 0x81, byte(n))
	case n < 0x10000:
		b = append(b, 0x82, byte(n>>8), byte(n))
	default:
		b = append(b, 0x84, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func text(tag byte, s string) []byte { return tlv(tag, []byte(s)) }

func number(tag byte, n int64) []byte {
	b := []byte{byte(n)}
	for v := n >> 8; v != 0 && v != -1 || v == 0 && b[0]&0x80 != 0 || v == -1 && b[0]&0x80 == 0; v >>= 8 {
		b = append([]byte{byte(v)}, b...)
	}
	return tlv(tag, b)
}

func boolean(v bool) []byte {
	if v {
		return []byte{tagBool, 1, 0xff}
	}
	return []byte{tagBool, 1, 0}
}

// value is one decoded value.
type value struct {
	tag  byte
	data []byte
}

// next takes the first value from b.
func next(b []byte) (v value, rest []byte, err error) {
	if len(b) < 2 || b[0]&0x1f == 0x1f {
		return v, nil, errFormat
	}
	v.tag = b[0]
	n, at := int(b[1]), 2
	if n >= 0x80 {
		k := n & 0x7f
		if k == 0 || k > 4 || len(b) < 2+k {
			return v, nil, errFormat
		}
		n = 0
		for _, c := range b[2 : 2+k] {
			n = n<<8 | int(c)
		}
		at += k
	}
	if n < 0 || n > maxMessage || len(b)-at < n {
		return v, nil, errFormat
	}
	v.data = b[at : at+n]
	return v, b[at+n:], nil
}

// all splits b into its values.
func all(b []byte) (list []value, err error) {
	for len(b) > 0 {
		var v value
		if v, b, err = next(b); err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	return list, nil
}

func (v value) number() (int64, error) {
	if len(v.data) == 0 || len(v.data) > 8 {
		return 0, errFormat
	}
	n := int64(int8(v.data[0]))
	for _, c := range v.data[1:] {
		n = n<<8 | int64(c)
	}
	return n, nil
}

// receive reads one whole message.
func receive(r *bufio.Reader) ([]byte, error) {
	head := make([]byte, 2, 6)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	if head[0] != tagSequence {
		return nil, errFormat
	}
	n := int(head[1])
	if n >= 0x80 {
		k := n & 0x7f
		if k == 0 || k > 4 {
			return nil, errFormat
		}
		l := make([]byte, k)
		if _, err := io.ReadFull(r, l); err != nil {
			return nil, err
		}
		n = 0
		for _, c := range l {
			n = n<<8 | int(c)
		}
	}
	if n < 0 || n > maxMessage {
		return nil, errFormat
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}
