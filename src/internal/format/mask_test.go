package format

import (
	"testing"
)

func masked(s string) string {
	if m := Mask([]byte(s)); m != nil {
		return string(m)
	}
	return s
}

func TestMask(t *testing.T) {
	for in, want := range map[string]string{
		`login user=nika password=Abc!123 ip=10.1.1.1`: `login user=nika password=*** ip=10.1.1.1`,
		`{"user":"nika","password":"a\"b c","n":1}`:    `{"user":"nika","password":"***","n":1}`,
		`{"accessToken" : "xyz", "ttl": 5}`:            `{"accessToken" : "***", "ttl": 5}`,
		`GET /cb?token=abc.def&x=1 HTTP/1.1`:           `GET /cb?token=***&x=1 HTTP/1.1`,
		`Authorization: Bearer eyJhbGci.x-y_z next`:    `Authorization: Bearer *** next`,
		`Authorization: Basic bmlrYTp4, Accept: */*`:   `Authorization: Basic ***, Accept: */*`,
		`db.password = s3cr3t`:                         `db.password = ***`,
		`PWD=x; Secret='a b'`:                          `PWD=***; Secret='***'`,
		`body="{\"password\":\"a1\",\"b\":2}"`:         `body="{\"password\":\"***\",\"b\":2}"`,
		`password=`:                                    `password=`,
		`password=null token=***`:                      `password=null token=***`,
		`Unexpected token: } at line 3`:                `Unexpected token: } at line 3`,
		`session token refreshed ttl=1800`:             `session token refreshed ttl=1800`,
		`time=12:30:45 id=5`:                           `time=12:30:45 id=5`,
		`პაროლი password=ქართული დანარჩენი`: `პაროლი password=*** დანარჩენი`,
		`password="never closed`: `password="***`,
		`password=\`:             `password=***`,
		``:                       ``,
	} {
		if got := masked(in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
	plain := []byte("2026-12-28 21:50:12,123 INFO [x] (t) nothing: here a=b")
	if got := Mask(plain); got != nil {
		t.Error("made a copy for nothing")
	}
}

func FuzzMask(f *testing.F) {
	f.Add(`password="a\`)
	f.Add(`token: Bearer`)
	f.Fuzz(func(t *testing.T, s string) {
		out := masked(s)
		if again := masked(out); again != out {
			t.Fatalf("not stable: %q -> %q -> %q", s, out, again)
		}
	})
}

func BenchmarkMask(b *testing.B) {
	line := []byte("2026-12-28 21:50:12,123 INFO  [org.jboss.as.ejb3.Payment] (default task-12) request accepted requestId=8b9b1d64-6828-8d78 user=nika ttl=1800 url=/api/x?a=1&b=2")
	b.SetBytes(int64(len(line)))
	for range b.N {
		Mask(line)
	}
}
