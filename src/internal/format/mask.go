package format

import "bytes"

// Words after which a value must not be stored. The key may be longer: user_password, "accessToken".
var secretKeys = []string{"password", "passwd", "passphrase", "pwd", "secret", "token", "apikey", "api_key", "api-key", "accesskey", "access_key", "privatekey", "private_key", "authorization"}

const hidden = "***"

// Mask replaces passwords and tokens with ***. It returns nil if there is nothing to hide.
// It looks at every "=" and ":" and at the word in front of it: password=x, "token": "x", Authorization: Bearer x.
func Mask(b []byte) []byte {
	var out []byte
	done := 0 // everything before this offset is already in out
	for i := 0; i < len(b); i++ {
		if b[i] != '=' && b[i] != ':' {
			continue
		}
		key := keyBefore(b, i)
		if key == nil || !secret(key) {
			continue
		}
		from, to := valueAfter(b, i+1)
		if to <= from || skip(b[from:to]) {
			continue
		}
		if out == nil {
			out = make([]byte, 0, len(b))
		}
		out = append(append(out, b[done:from]...), hidden...)
		done, i = to, to-1
	}
	if out == nil {
		return nil
	}
	return append(out, b[done:]...)
}

func keyBefore(b []byte, i int) []byte {
	for i > 0 && b[i-1] == ' ' {
		i--
	}
	if i > 0 && (b[i-1] == '"' || b[i-1] == '\'') {
		i--
		if i > 0 && b[i-1] == '\\' { // JSON inside JSON
			i--
		}
	}
	j := i
	for j > 0 && i-j < 40 && wordByte(b[j-1]) {
		j--
	}
	if i-j < 3 {
		return nil
	}
	return b[j:i]
}

func wordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func secret(key []byte) bool {
	switch key[len(key)-1] | 0x20 { // the last letters of the words above
	case 'd', 'e', 't', 'n', 'y':
	default:
		return false
	}
	for _, s := range secretKeys {
		if len(key) >= len(s) && bytes.EqualFold(key[len(key)-len(s):], []byte(s)) {
			return true
		}
	}
	return false
}

func valueAfter(b []byte, i int) (from, to int) {
	for i < len(b) && b[i] == ' ' {
		i++
	}
	if i >= len(b) {
		return i, i
	}
	esc := 0
	if b[i] == '\\' && i+1 < len(b) && b[i+1] == '"' {
		esc = 1
	}
	if q := b[i+esc]; q == '"' || q == '\'' {
		from = i + esc + 1
		for to = from; to < len(b) && b[to] != '\n'; to++ {
			if esc == 1 && b[to] == '\\' && to+1 < len(b) && b[to+1] == q {
				return from, to
			}
			if esc == 0 {
				if b[to] == '\\' {
					to++
				} else if b[to] == q {
					return from, to
				}
			}
		}
		return from, min(to, len(b))
	}
	from = i
	for to = from; to < len(b) && !bytes.ContainsRune([]byte(" \t\r\n,;&)]}\"'<>|"), rune(b[to])); to++ {
	}
	for _, scheme := range []string{"Bearer", "Basic", "Digest", "Negotiate"} { // the secret is the next word
		if bytes.EqualFold(b[from:to], []byte(scheme)) {
			return valueAfter(b, to)
		}
	}
	return from, to
}

func skip(v []byte) bool {
	switch string(v) {
	case "null", "nil", "None", "true", "false", "undefined", hidden:
		return true
	}
	return bytes.Trim(v, "*{}()[]?") == nil || len(bytes.Trim(v, "*{}()[]?")) == 0
}
