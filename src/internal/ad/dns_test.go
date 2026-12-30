package ad

import (
	"context"
	"encoding/binary"
	"net"
	"slices"
	"strings"
	"testing"
)

// dns answers questions about domain controllers as the DNS server of a domain does.
func dns(t *testing.T, srv map[string][]string) {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return net.Dial("udp", c.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = old; c.Close() })
	name := func(s string) (b []byte) {
		for _, p := range strings.Split(s, ".") {
			b = append(append(b, byte(len(p))), p...)
		}
		return append(b, 0)
	}
	go func() {
		b := make([]byte, 1500)
		for {
			_, from, err := c.ReadFrom(b)
			if err != nil {
				return
			}
			at, parts := 12, []string{}
			for b[at] != 0 {
				parts = append(parts, string(b[at+1:at+1+int(b[at])]))
				at += 1 + int(b[at])
			}
			kind, list := binary.BigEndian.Uint16(b[at+1:]), srv[strings.ToLower(strings.Join(parts, "."))]

			out := append([]byte{b[0], b[1], 0x85, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, b[12:at+5]...)
			if len(list) == 0 {
				out[3] |= 3 // no such name
			} else if kind == 33 {
				out[7] = byte(len(list))
				for i, host := range list {
					target := name(host)
					out = append(out, 0xc0, 12, 0, 33, 0, 1, 0, 0, 2, 88, 0, byte(6+len(target)), 0, byte(i*10), 0, 100, 0x01, 0x85)
					out = append(out, target...)
				}
			}
			c.WriteTo(out, from)
		}
	}()
}

func TestDNS(t *testing.T) {
	dns(t, map[string][]string{"_ldap._tcp.dc._msdcs.corp.example.ge": {"dc1.corp.example.ge", "dc2.corp.example.ge"}})
	l, err := lookup(context.Background(), "corp.example.ge")
	if err != nil || !slices.Equal(l, []string{"dc1.corp.example.ge", "dc2.corp.example.ge"}) {
		t.Error(l, err)
	}
	if l, err := lookup(context.Background(), "other.example.ge"); err == nil {
		t.Error(l)
	}
	s := Default()
	s.Domain = "other.example.ge"
	if _, err := new(Client).servers(context.Background(), &s); err == nil || err.Error() != "DNS does not know the domain controllers of other.example.ge. Write their names in the settings." {
		t.Error(err)
	}
}
