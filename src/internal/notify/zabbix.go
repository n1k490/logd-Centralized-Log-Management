package notify

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"time"

	"logd/internal/say"
)

// value is one value for an item of the template (pack/zabbix).
type value struct {
	Host  string `json:"host"`
	Key   string `json:"key"`
	Value string `json:"value"`
	Clock int64  `json:"clock"`
	NS    int    `json:"ns,omitempty"`
}

var processed = regexp.MustCompile(`processed: (\d+); failed: (\d+); total: (\d+)`)

// send speaks the protocol of zabbix_sender.
func (z *Zabbix) send(ctx context.Context, values []value) error {
	addr, err := z.address()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	d := net.Dialer{Timeout: 10 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	b, err := json.Marshal(map[string]any{"request": "sender data", "data": values, "clock": time.Now().Unix()})
	if err != nil {
		return err
	}
	head := append([]byte("ZBXD\x01"), make([]byte, 8)...)
	binary.LittleEndian.PutUint64(head[5:], uint64(len(b)))
	if _, err := c.Write(append(head, b...)); err != nil {
		return ended(ctx, err)
	}
	head = head[:13]
	if _, err := io.ReadFull(c, head); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return say.T("Zabbix has closed the connection without an answer")
		}
		return ended(ctx, err)
	}
	size := binary.LittleEndian.Uint32(head[5:])
	if string(head[:4]) != "ZBXD" || head[4] != 1 || size > 1<<20 {
		return say.T("This is not a Zabbix server")
	}
	b = make([]byte, size)
	if _, err := io.ReadFull(c, b); err != nil {
		return ended(ctx, err)
	}
	var a struct{ Response, Info string }
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	if a.Response != "success" {
		return fmt.Errorf("Zabbix: %s %s", a.Response, a.Info)
	}
	if m := processed.FindStringSubmatch(a.Info); m != nil && m[2] != "0" {
		return say.T("Zabbix did not take {0} of {1} values. Is there a host with the name {2}, and does it have the template?", m[2], m[3], z.Host)
	}
	return nil
}

// oneLine cuts a text for a value.
func oneLine(s string, most int) string {
	s = strings.TrimSpace(clean(s))
	if r := []rune(s); len(r) > most {
		s = string(r[:most-1]) + "…"
	}
	return s
}
