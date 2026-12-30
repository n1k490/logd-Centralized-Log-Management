// Package say holds texts for people. They are English and keep their parts,
// so that the web interface can show them in another language (web/static/js/ka.js).
package say

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Text is one sentence. It can also be used as an error.
type Text struct {
	F string `json:"f"`           // {0}, {1} ... stand for the values
	A []any  `json:"a,omitempty"` // the values
}

// T makes a text. Every f needs a translation, a test in package web looks for them.
func T(f string, a ...any) Text { return Text{f, a} }

// From keeps an error that is a Text and turns every other one into a text without translation.
func From(err error) Text {
	var t Text
	if errors.As(err, &t) {
		return t
	}
	return Text{F: err.Error()}
}

// Or returns the text, or another one if it is empty.
func (t Text) Or(other Text) Text {
	if t.F == "" {
		return other
	}
	return t
}

// UnmarshalJSON keeps numbers as they are written: 1234567, not 1.234567e+06.
func (t *Text) UnmarshalJSON(b []byte) error {
	type plain Text
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode((*plain)(t))
}

func (t Text) String() string { return t.In(nil) }

// Words translates one text of the program.
type Words func(string) string

// In writes the text in another language. Values that are texts too are translated as well.
func (t Text) In(words Words) string {
	var pairs []string
	for i, v := range t.A {
		s := ""
		if x, ok := v.(Text); ok {
			s = x.In(words)
		} else if s = fmt.Sprint(v); len(s) > 4 && strings.Trim(s, "0123456789") == "" { // 12,345; in Georgian 12 345
			if _, text := v.(string); !text {
				for n := len(s) - 3; n > 0; n -= 3 {
					s = s[:n] + map[bool]string{true: ",", false: "\u00a0"}[words == nil] + s[n:]
				}
			}
		}
		pairs = append(pairs, "{"+strconv.Itoa(i)+"}", s)
	}
	f := t.F
	if words != nil {
		f = words(f)
	}
	return strings.NewReplacer(pairs...).Replace(f)
}

func (t Text) Error() string { return t.String() }
