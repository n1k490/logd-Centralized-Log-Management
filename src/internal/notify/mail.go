package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strings"
	"time"

	"logd/internal/say"
)

const patience = time.Minute // for one message

// send returns the errors of the recipients who do not get the mail.
func (m *Mail) send(ctx context.Context, subject, body string, to []string) map[string]error {
	refused := map[string]error{}
	if err := m.mail(ctx, subject, body, to, refused); err != nil {
		return forAll(to, err)
	}
	return refused
}

func (m *Mail) mail(ctx context.Context, subject, body string, to []string, refused map[string]error) error {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	d := net.Dialer{Timeout: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", m.address())
	if err != nil {
		return err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	safe := &tls.Config{ServerName: m.Host, InsecureSkipVerify: m.Trust, MinVersion: tls.VersionTLS12}
	if m.Security == "tls" {
		t := tls.Client(conn, safe)
		if err := t.HandshakeContext(ctx); err != nil {
			return certificate(err)
		}
		conn = t
	}
	c, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		return ended(ctx, err)
	}
	defer c.Close()
	name, _ := os.Hostname()
	if name == "" || strings.ContainsAny(name, " \r\n") {
		name = "localhost"
	}
	if err := c.Hello(name); err != nil {
		return ended(ctx, err)
	}
	if m.Security == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return say.T("The mail server does not know STARTTLS")
		}
		if err := c.StartTLS(safe); err != nil {
			return certificate(ended(ctx, err))
		}
	}
	if m.User != "" {
		ok, how := c.Extension("AUTH")
		if !ok {
			return say.T("The mail server does not accept a user and a password here")
		}
		if err := c.Auth(&login{m.User, m.Pass, strings.Contains(" "+how+" ", " PLAIN ")}); err != nil {
			return ended(ctx, err)
		}
	}
	from, err := mail.ParseAddress(m.From)
	if err != nil {
		return err
	}
	if err := c.Mail(from.Address); err != nil {
		return ended(ctx, err)
	}
	for _, t := range to {
		if err := c.Rcpt(t); err != nil {
			var answer *textproto.Error
			if !errors.As(err, &answer) {
				return ended(ctx, err)
			}
			if refused[t] = fmt.Errorf("%s: %w", t, err); answer.Code >= 500 {
				refused[t] = final{refused[t]}
			}
		}
	}
	if len(refused) == len(to) { // everyone keeps the own error
		return nil
	}
	w, err := c.Data()
	if err != nil {
		return ended(ctx, err)
	}
	if _, err := w.Write(m.message(from, subject, body, time.Now())); err != nil {
		return ended(ctx, err)
	}
	if err := w.Close(); err != nil {
		return ended(ctx, err)
	}
	c.Quit()
	return nil
}

func (m *Mail) message(from *mail.Address, subject, body string, now time.Time) []byte {
	id := make([]byte, 12)
	rand.Read(id)
	_, domain, _ := strings.Cut(from.Address, "@")
	var b bytes.Buffer
	for _, h := range [][2]string{
		{"From", from.String()}, {"To", strings.Join(m.To, ", ")}, {"Subject", mime.BEncoding.Encode("utf-8", strings.ToValidUTF8(clean(subject), "?"))}, {"Date", now.Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + "@" + domain + ">"}, {"Auto-Submitted", "auto-generated"}, {"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"}, {"Content-Transfer-Encoding", "base64"},
	} {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	text := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(body, "\n", "\r\n")))
	for len(text) > 76 {
		b.WriteString(text[:76] + "\r\n")
		text = text[76:]
	}
	b.WriteString(text + "\r\n")
	return b.Bytes()
}

// clean makes one line of a text.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// login knows PLAIN and LOGIN, the second one for Exchange. Unlike the one of the standard library it also works without TLS,
// because many servers in a local network have none; the person has chosen that.
type login struct {
	user, pass string
	plain      bool
}

func (l *login) Start(*smtp.ServerInfo) (string, []byte, error) {
	if l.plain {
		return "PLAIN", []byte("\x00" + l.user + "\x00" + l.pass), nil
	}
	return "LOGIN", nil, nil
}

func (l *login) Next(from []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch q := strings.ToLower(string(from)); {
	case l.plain:
	case strings.Contains(q, "user"):
		return []byte(l.user), nil
	case strings.Contains(q, "pass"):
		return []byte(l.pass), nil
	}
	return nil, fmt.Errorf("the mail server asks something unknown: %q", from)
}

func certificate(err error) error {
	var c *tls.CertificateVerificationError
	if errors.As(err, &c) {
		return say.T("The certificate of the mail server is not trusted: {0}", c.Err.Error())
	}
	return err
}

func ended(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return say.T("There was no answer in time")
	}
	return err
}
