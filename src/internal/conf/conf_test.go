package conf

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, text string) (*Config, error) {
	p := filepath.Join(t.TempDir(), "logd.conf")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

// The file of the package must say the same as the built-in values.
func TestShippedFile(t *testing.T) {
	b, err := os.ReadFile("../../pack/etc/logd.conf")
	if err != nil {
		t.Fatal(err)
	}
	pass := filepath.Join(t.TempDir(), "pass")
	os.WriteFile(pass, []byte("secret\n"), 0o600)
	c, err := load(t, strings.Replace(string(b), "/etc/logd/clickhouse.pass", pass, 1))
	if err != nil {
		t.Fatal(err)
	}
	d := Default()
	if c.ClickHouseUser != "logd" || c.ClickHousePass != "secret" {
		t.Error("user or password:", c.ClickHouseUser, c.ClickHousePass)
	}
	c.ClickHouseUser, c.ClickHousePass, c.Timezone, d.Timezone = d.ClickHouseUser, d.ClickHousePass, nil, nil
	if *c != *d {
		t.Errorf("\n%+v\n%+v", *c, *d)
	}
}

func TestValues(t *testing.T) {
	c, err := load(t, "listen_udp = off\nqueue_max = 500 MB # small\ndisk_min_free = 0\nmask_secrets=no\nmax_event = 1MB\n\n# end\n")
	if err != nil || c.ListenUDP != "" || c.QueueMax != 500<<20 || c.DiskMinFree != 0 || c.MaskSecrets || c.MaxEvent != 1<<20 {
		t.Fatal(c, err)
	}
	for text, want := range map[string]string{
		"port = 5":                          "unknown setting",
		"web :8443":                         `expected "name = value"`,
		"web = :1\nweb = :2":                "already set in line 1",
		"queue_max = big":                   "must be a size",
		"queue_max = 99999999TB":            "must be a size",
		"disk_min_free = 80%":               "between 0 and 50",
		"timezone = Tbilisi":                "unknown time zone",
		"timezone = Local":                  "like Asia/Tbilisi",
		"web_tls = file":                    "needs web_cert",
		"database = a; DROP":                "Latin letters",
		"clickhouse = localhost":            "is not an address",
		"data_dir = data":                   "full path",
		"listen_tcp = off\nlisten_udp=off":  "both off",
		"clickhouse_password_file = /no/no": "no such file",
		"mask_secrets = maybe":              "yes or no",
		"max_event = 1":                     "between 4KB and 16MB",
	} {
		if _, err := load(t, text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", text, err)
		}
	}
}
