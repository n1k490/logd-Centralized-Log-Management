package ldap

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNumbers(t *testing.T) {
	for _, n := range []int64{0, 1, 3, 127, 128, 255, 256, 32767, 32768, 65535, 1 << 24, 1<<31 - 1, 1 << 40, -1, -128, -129, -70000} {
		b := number(tagInt, n)
		v, rest, err := next(b)
		if err != nil || len(rest) != 0 {
			t.Fatal(n, b, err)
		}
		if m, err := v.number(); err != nil || m != n {
			t.Errorf("%d became %d (% x)", n, m, b)
		}
	}
	for want, n := range map[string]int64{"\x02\x01\x00": 0, "\x02\x01\x7f": 127, "\x02\x02\x00\x80": 128, "\x02\x02\x01\x00": 256, "\x02\x01\x80": -128, "\x02\x01\xff": -1} {
		if b := number(tagInt, n); string(b) != want {
			t.Errorf("%d: % x", n, b)
		}
	}
	for _, n := range []int{0, 1, 127, 128, 255, 256, 65535, 65536, 300000} {
		v, rest, err := next(append(tlv(tagString, make([]byte, n)), 7))
		if err != nil || len(v.data) != n || len(rest) != 1 {
			t.Error(n, len(v.data), err)
		}
	}
}

// long is like tlv, but with lengths of four bytes everywhere, as Active Directory writes them.
func long(tag byte, parts ...[]byte) []byte {
	b := bytes.Join(parts, nil)
	n := len(b)
	return append([]byte{tag, 0x84, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, b...)
}

// fake is a server that answers every request with the next prepared messages. {id} is the number of the request.
func fake(t *testing.T, answers ...[][]byte) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b := make([]byte, 65536)
		for i, list := range answers {
			if _, err := c.Read(b); err != nil {
				return
			}
			var all []byte
			for _, op := range list {
				all = append(all, long(tagSequence, long(tagInt, []byte{byte(i + 1)}), op)...)
			}
			for len(all) > 0 { // in small pieces
				n := min(7, len(all))
				c.Write(all[:n])
				all = all[n:]
			}
		}
		c.Read(b)
	}()
	return l.Addr().String()
}

func dial(ctx context.Context, addr, security string, conf *tls.Config) (*Conn, error) {
	n, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	return Open(ctx, n, security, conf)
}

func done(tag byte, code byte, words string, more ...[]byte) []byte {
	return long(tag, append([][]byte{long(tagEnum, []byte{code}), long(tagString), long(tagString, []byte(words))}, more...)...)
}

func TestLikeActiveDirectory(t *testing.T) {
	e := long(0x64, long(tagString, []byte("CN=Nika,DC=corp")), long(tagSequence, long(tagSequence, long(tagString, []byte("TokenGroups")), long(0x31, long(tagString, []byte{1, 2}), long(tagString, []byte{3}))), long(tagSequence, long(tagString, []byte("cn")), long(0x31))))
	addr := fake(t, [][]byte{done(0x61, 49, "80090308: LdapErr: DSID-0C09042A, comment: AcceptSecurityContext error, data 52e, v4563\x00")}, [][]byte{done(0x61, 0, "")}, [][]byte{done(0x78, 0, "", long(0x8b, []byte(`u:CORP\nika`)))}, [][]byte{e, long(0x73, long(tagString, []byte("ldap://x"))), e, e, done(0x65, 4, "")}, [][]byte{done(0x65, 32, "")})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := dial(ctx, addr, None, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var x *Error
	if err := c.Bind("nika", ""); !errors.As(err, &x) || x.Code != InvalidCredentials {
		t.Error("an empty password must never reach the server:", err)
	}
	if err := c.Bind("nika@corp.ge", "wrong"); !errors.As(err, &x) || x.Code != 49 || !strings.HasSuffix(x.Text, "data 52e, v4563") {
		t.Errorf("%q", err)
	}
	if err := c.Bind("nika@corp.ge", "right"); err != nil {
		t.Error(err)
	}
	if who, err := c.WhoAmI(); err != nil || who != `u:CORP\nika` {
		t.Error(who, err)
	}
	l, err := c.Search("", Base, Has("objectClass"), 2, "tokenGroups", "cn")
	if err != nil || len(l) != 2 || l[0].DN != "CN=Nika,DC=corp" || !reflect.DeepEqual(l[0].Values["tokenGroups"], [][]byte{{1, 2}, {3}}) || l[0].Text("cn") != "" {
		t.Error(l, err)
	}
	if _, err := c.Search("DC=x", Tree, Has("objectClass"), 2, "cn"); !errors.As(err, &x) || x.Code != 32 {
		t.Error(err)
	}
	if _, err := c.WhoAmI(); err == nil || !strings.Contains(err.Error(), "closed the connection") {
		t.Error(err)
	}
}

func TestSlowServer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, how := range []string{None, TLS, StartTLS} { // it takes the connection and says nothing
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		at := time.Now()
		c, err := dial(ctx, l.Addr().String(), how, &tls.Config{ServerName: "x"})
		if err == nil {
			err = c.Bind("a", "b")
			c.Close()
		}
		cancel()
		if err == nil || time.Since(at) > 2*time.Second {
			t.Error(how, err, time.Since(at))
		}
	}
}

// Whatever a server sends: no crash, and no endless reading.
func FuzzMessage(f *testing.F) {
	f.Add(done(0x65, 0, "x"))
	f.Add(long(0x64, long(tagString, []byte("a")), long(tagSequence, long(tagSequence, long(tagString, []byte("cn")), long(0x31, long(tagString, []byte("b")))))))
	f.Add([]byte{0x30, 0x84, 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		result(b)
		entry(b, map[string]string{"cn": "cn"})
		if l, err := all(b); err == nil {
			for _, v := range l {
				v.number()
			}
		}
	})
}

// The same for a whole conversation.
func FuzzTalk(f *testing.F) {
	msg := func(id byte, op []byte) []byte { return long(tagSequence, long(tagInt, []byte{id}), op) }
	f.Add(append(msg(1, done(0x61, 0, "")), append(msg(2, done(0x78, 0, "", long(0x8b, []byte("u:A\\b")))), msg(3, done(0x65, 0, ""))...)...))
	f.Add(msg(0, done(0x78, 52, "bye")))
	f.Fuzz(func(t *testing.T, b []byte) {
		a, z := net.Pipe()
		go func() { io.Copy(io.Discard, z) }()
		go func() { z.Write(b); z.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c, err := Open(ctx, a, None, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.Bind("a", "b")
		c.WhoAmI()
		c.Search("", Base, Has("objectClass"), 3, "cn")
		c.Close()
		if ctx.Err() != nil {
			t.Fatal("it does not end")
		}
	})
}

// A real domain controller: LOGD_TEST_AD=dc1.corp.example.ge LOGD_TEST_AD_CA=ca.pem
func TestReal(t *testing.T) {
	host := os.Getenv("LOGD_TEST_AD")
	if host == "" {
		t.Skip("LOGD_TEST_AD is not set")
	}
	ca, err := os.ReadFile(os.Getenv("LOGD_TEST_AD_CA"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	for _, how := range []struct{ security, port string }{{TLS, "636"}, {StartTLS, "389"}, {None, "389"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, err := dial(ctx, net.JoinHostPort(host, how.port), how.security, &tls.Config{ServerName: host, RootCAs: pool})
		if err != nil {
			t.Fatal(how, err)
		}
		err = c.Bind("nika@corp.example.ge", "Nika-Pass-1")
		if how.security == None {
			var x *Error
			if !errors.As(err, &x) || x.Code != StrongerAuth {
				t.Error("without TLS:", err)
			}
		} else if err != nil {
			t.Error(how, err)
		} else {
			who, err := c.WhoAmI()
			root, err2 := c.Search("", Base, Has("objectClass"), 1, "defaultNamingContext", "tokenGroups")
			if err != nil || err2 != nil || who != `u:CORP\nika` || len(root) != 1 || len(root[0].Values["tokenGroups"]) < 5 {
				t.Error(who, err, err2, root)
			}
			l, err := c.Search(root[0].Text("defaultNamingContext"), Tree, And(Is("objectClass", "group"), Or(Is("sAMAccountName", "logd-admins"), Is("sAMAccountName", "ლოგები"), Is("sAMAccountName", "*)(objectClass=*"))), 10, "sAMAccountName", "objectSid")
			if err != nil || len(l) != 2 {
				t.Error(l, err)
			}
			if err := c.Bind("nika@corp.example.ge", "wrong"); err == nil || !strings.Contains(err.Error(), "data 52e") {
				t.Error(err)
			}
		}
		c.Close()
		cancel()
	}
}
