// Package notify tells people about alerts: by e-mail, in Telegram, in Zabbix, and with a script of their own.
package notify

import (
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"logd/internal/say"
)

// Settings say where messages go.
type Settings struct {
	Lang     string   `json:"lang"` // of the messages: en or ka
	Base     string   `json:"base"` // address of the web interface, for the links
	Mail     Mail     `json:"mail"`
	Telegram Telegram `json:"telegram"`
	Zabbix   Zabbix   `json:"zabbix"`
	Script   Script   `json:"script"`
}

type Mail struct {
	On       bool     `json:"on"`
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Security string   `json:"security"` // starttls, tls or none
	Trust    bool     `json:"trust"`    // any certificate is good, for servers with their own
	User     string   `json:"user"`
	Pass     string   `json:"pass,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`
}

type Telegram struct {
	On    bool     `json:"on"`
	Token string   `json:"token,omitempty"`
	Chats []string `json:"chats"`
	Proxy string   `json:"proxy"` // http://..., socks5://...; empty: none
}

type Zabbix struct {
	On     bool   `json:"on"`
	Server string `json:"server"` // address of the server or proxy, with the port if it is not 10051
	Host   string `json:"host"`   // name of the host in Zabbix that has the template
}

func Default() Settings {
	return Settings{Lang: "en", Mail: Mail{Port: 25, Security: "starttls", To: []string{}}, Telegram: Telegram{Chats: []string{}}, Zabbix: Zabbix{Host: "logd"}, Script: Script{Args: []string{"{subject}", "{message}"}}}
}

// Any tells whether messages go anywhere.
func (s *Settings) Any() bool { return s.Mail.On || s.Telegram.On || s.Zabbix.On || s.Script.On }

// Clone returns a copy that shares nothing.
func (s Settings) Clone() Settings {
	s.Mail.To, s.Telegram.Chats, s.Script.Args = slices.Clone(s.Mail.To), slices.Clone(s.Telegram.Chats), slices.Clone(s.Script.Args)
	return s
}

// Keep fills in the secrets that the page does not know. It sends an empty one if nobody has written a new one. The old one is only
// used for the same server, so that nobody can send it to another one.
func (s *Settings) Keep(old Settings) {
	if s.Mail.Pass == "" && s.Mail.Host == old.Mail.Host && s.Mail.User == old.Mail.User && s.Mail.User != "" {
		s.Mail.Pass = old.Mail.Pass
	}
	if s.Telegram.Token == "" && (s.Telegram.Proxy == old.Telegram.Proxy || s.Telegram.Proxy == "") {
		s.Telegram.Token = old.Telegram.Token
	}
}

var (
	token = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,}$`)
	chat  = regexp.MustCompile(`^(-?[0-9]+|@[A-Za-z0-9_]{4,})$`)
)

// Check finds mistakes before settings are saved or tried.
func (s *Settings) Check() error {
	if s.Lang != "en" && s.Lang != "ka" {
		return say.T("The language must be en or ka")
	}
	if s.Base != "" {
		if u, err := url.Parse(s.Base); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
			return say.T("The address of this page must look like https://10.0.0.5:8443")
		}
	}
	for _, f := range []func() error{s.Mail.check, s.Telegram.check, s.Zabbix.check, s.Script.check} {
		if err := f(); err != nil {
			return err
		}
	}
	return nil
}

func (m *Mail) check() error {
	if m.Security != "starttls" && m.Security != "tls" && m.Security != "none" {
		return say.T("The security must be starttls, tls or none")
	}
	if m.Port < 1 || m.Port > 65535 {
		return say.T("The port must be between 1 and 65535")
	}
	if !m.On {
		return nil
	}
	if m.Host == "" || strings.ContainsAny(m.Host, " /:@\r\n") {
		return say.T("Write the name or the address of the mail server")
	}
	if a, err := mail.ParseAddress(m.From); err != nil || strings.ContainsAny(m.From, "\r\n") || !strings.Contains(a.Address, "@") {
		return say.T("The sender must be an e-mail address")
	}
	if len(m.To) == 0 {
		return say.T("Write at least one e-mail address that gets the messages")
	}
	for _, t := range m.To {
		if a, err := mail.ParseAddress(t); err != nil || a.Address != t {
			return say.T("{0} is not an e-mail address", t)
		}
	}
	return nil
}

func (t *Telegram) check() error {
	if t.Proxy != "" {
		if u, err := url.Parse(t.Proxy); err != nil || u.Host == "" || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme) {
			return say.T("The proxy must look like http://10.0.0.1:3128 or socks5://10.0.0.1:1080")
		}
	}
	if !t.On {
		return nil
	}
	if !token.MatchString(t.Token) {
		return say.T("The token of the bot looks like 123456789:AAE…, BotFather gives it")
	}
	if len(t.Chats) == 0 {
		return say.T("Choose at least one chat")
	}
	for _, c := range t.Chats {
		if !chat.MatchString(c) {
			return say.T("{0} is not the number of a chat", c)
		}
	}
	return nil
}

func (z *Zabbix) check() error {
	if !z.On {
		return nil
	}
	if _, err := z.address(); err != nil {
		return err
	}
	if z.Host == "" || len(z.Host) > 128 || strings.ContainsAny(z.Host, "\r\n\t") {
		return say.T("Write the name of the host in Zabbix")
	}
	return nil
}

func (z *Zabbix) address() (string, error) {
	host, port, err := net.SplitHostPort(z.Server)
	if err != nil {
		host, port = strings.Trim(z.Server, "[]"), "10051"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || host == "" || strings.ContainsAny(host, " /@,") || strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return "", say.T("Write the address of the Zabbix server, like 10.0.0.7 or 10.0.0.7:10051")
	}
	return net.JoinHostPort(host, port), nil
}

func (m *Mail) address() string { return net.JoinHostPort(m.Host, fmt.Sprint(m.Port)) }
