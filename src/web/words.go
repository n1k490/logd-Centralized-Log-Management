package web

import (
	"io/fs"
	"regexp"
	"sync"

	"logd/internal/say"
)

// The Georgian texts of the browser (static/js/ka.js) also serve for the messages that the server sends.
var kaTexts = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	b, _ := fs.ReadFile(static, "static/js/ka.js")
	line, sign := regexp.MustCompile(`(?m)^  '((?:[^'\\]|\\.)*)': '((?:[^'\\]|\\.)*)',$`), regexp.MustCompile(`\\(.)`)
	for _, m := range line.FindAllSubmatch(b, -1) {
		out[sign.ReplaceAllString(string(m[1]), "$1")] = sign.ReplaceAllString(string(m[2]), "$1")
	}
	return out
})

// Words returns the translation into a language, nil for English.
func Words(lang string) say.Words {
	if lang != "ka" {
		return nil
	}
	return func(s string) string {
		if t := kaTexts()[s]; t != "" {
			return t
		}
		return s
	}
}
