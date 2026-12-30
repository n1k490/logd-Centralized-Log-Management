// Package conf reads the configuration file: "name = value" lines, # starts a comment.
package conf

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenTCP string // syslog over TCP, empty: off
	ListenUDP string // syslog over UDP, empty: off

	Web     string // address of the web interface
	WebTLS  string // auto: own certificate, off: plain HTTP, file: WebCert and WebKey
	WebCert string
	WebKey  string

	DataDir    string // queue, users, settings
	ScriptsDir string // scripts that may get the alerts; only root should be able to write there

	ClickHouse     string
	ClickHouseUser string
	ClickHousePass string
	Database       string
	ArchiveStorage string // ClickHouse storage policy for the archive, empty: the same disk

	Timezone *time.Location

	QueueMax    int64 // bytes of not yet stored logs kept on disk
	MaskSecrets bool
	DiskMinFree int // percent; below it the oldest logs are deleted early, 0: never
	MaxEvent    int // bytes of one event together with its stack trace
}

func Default() *Config {
	tz, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		tz = time.FixedZone("Asia/Tbilisi", 4*3600)
	}
	return &Config{
		ListenTCP: ":514", ListenUDP: ":514", Web: ":8443", WebTLS: "auto", DataDir: "/var/lib/logd", ScriptsDir: "/etc/logd/scripts",
		ClickHouse: "http://127.0.0.1:8123", ClickHouseUser: "default", Database: "logd", Timezone: tz,
		QueueMax: 20 << 30, MaskSecrets: true, DiskMinFree: 5, MaxEvent: 512 << 10,
	}
}

func Load(path string) (*Config, error) {
	c := Default()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	seen := map[string]int{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: expected \"name = value\", got %q", path, n, line)
		}
		name = strings.TrimSpace(name)
		if i := strings.Index(value, " #"); i >= 0 {
			value = value[:i]
		}
		value = strings.TrimSpace(value)
		if first, dup := seen[name]; dup {
			return nil, fmt.Errorf("%s:%d: %s is already set in line %d", path, n, name, first)
		}
		seen[name] = n
		if err := c.set(name, value); err != nil {
			return nil, fmt.Errorf("%s:%d: %s: %w", path, n, name, err)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return c, c.check()
}

func (c *Config) set(name, v string) (err error) {
	switch name {
	case "listen_tcp":
		c.ListenTCP = off(v)
	case "listen_udp":
		c.ListenUDP = off(v)
	case "web":
		c.Web = v
	case "web_tls":
		if v != "auto" && v != "off" && v != "file" {
			return fmt.Errorf("must be auto, off or file, got %q", v)
		}
		c.WebTLS = v
	case "web_cert":
		c.WebCert = v
	case "web_key":
		c.WebKey = v
	case "data_dir":
		c.DataDir = v
	case "scripts_dir":
		c.ScriptsDir = v
	case "clickhouse":
		c.ClickHouse = strings.TrimRight(v, "/")
	case "clickhouse_user":
		c.ClickHouseUser = v
	case "clickhouse_password_file":
		b, e := os.ReadFile(v)
		if e != nil {
			return e
		}
		c.ClickHousePass = strings.TrimSpace(string(b))
	case "database":
		c.Database = v
	case "archive_storage":
		c.ArchiveStorage = v
	case "timezone":
		if c.Timezone, err = time.LoadLocation(v); v == "Local" {
			err = errors.New("write the name of the time zone, like Asia/Tbilisi") // the database needs it too
		}
	case "queue_max":
		c.QueueMax, err = size(v)
	case "mask_secrets":
		c.MaskSecrets, err = yesNo(v)
	case "disk_min_free":
		c.DiskMinFree, err = strconv.Atoi(strings.TrimSpace(strings.TrimSuffix(v, "%")))
		if err == nil && (c.DiskMinFree < 0 || c.DiskMinFree > 50) {
			err = fmt.Errorf("must be between 0 and 50")
		}
	case "max_event":
		var n int64
		n, err = size(v)
		if err == nil && (n < 4<<10 || n > 16<<20) {
			err = fmt.Errorf("must be between 4KB and 16MB")
		}
		c.MaxEvent = int(n)
	default:
		return fmt.Errorf("unknown setting; known ones: %s", strings.Join(names, ", "))
	}
	return err
}

var names = func() []string {
	n := strings.Fields("listen_tcp listen_udp web web_tls web_cert web_key data_dir scripts_dir clickhouse clickhouse_user clickhouse_password_file database archive_storage timezone queue_max mask_secrets disk_min_free max_event")
	sort.Strings(n)
	return n
}()

func (c *Config) check() error {
	if c.WebTLS == "file" && (c.WebCert == "" || c.WebKey == "") {
		return fmt.Errorf("web_tls = file needs web_cert and web_key")
	}
	if u, err := url.Parse(c.ClickHouse); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("clickhouse: %q is not an address like http://127.0.0.1:8123", c.ClickHouse)
	}
	for _, s := range []string{c.Database, c.ArchiveStorage} {
		for _, r := range s {
			if !(r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
				return fmt.Errorf("database and archive_storage may only have Latin letters, digits and _: %q", s)
			}
		}
	}
	if c.Database == "" {
		return fmt.Errorf("database must not be empty")
	}
	if !filepath.IsAbs(c.DataDir) {
		return fmt.Errorf("data_dir must be a full path, got %q", c.DataDir)
	}
	if !filepath.IsAbs(c.ScriptsDir) {
		return fmt.Errorf("scripts_dir must be a full path, got %q", c.ScriptsDir)
	}
	if c.ListenTCP == "" && c.ListenUDP == "" {
		return fmt.Errorf("listen_tcp and listen_udp are both off, nothing could be received")
	}
	return nil
}

func off(v string) string {
	if v == "off" {
		return ""
	}
	return v
}

func yesNo(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "yes", "on", "true", "1":
		return true, nil
	case "no", "off", "false", "0":
		return false, nil
	}
	return false, fmt.Errorf("must be yes or no, got %q", v)
}

func size(v string) (int64, error) {
	s := strings.ToUpper(strings.ReplaceAll(v, " ", ""))
	mul := int64(1)
	for _, u := range []struct {
		n string
		m int64
	}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}} {
		if strings.HasSuffix(s, u.n) {
			s, mul = strings.TrimSuffix(s, u.n), u.m
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/mul {
		return 0, fmt.Errorf("must be a size like 20GB, got %q", v)
	}
	return n * mul, nil
}
