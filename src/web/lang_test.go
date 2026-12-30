package web

import (
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	quoted   = `'((?:[^'\\]|\\.)*)'`
	entry    = regexp.MustCompile(`(?m)^  ` + quoted + `: ` + quoted + `,$`)
	georgian = regexp.MustCompile(`[ა-ჿ]`)
	places   = regexp.MustCompile(`\{\d\}`)
)

func dictionary(t *testing.T) map[string]string {
	b, err := os.ReadFile("static/js/ka.js")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range entry.FindAllStringSubmatch(string(b), -1) {
		if _, twice := out[m[1]]; twice {
			t.Errorf("twice in the dictionary: %q", m[1])
		}
		out[m[1]] = m[2]
	}
	if n := strings.Count(string(b), "\n  '"); n != len(out) || n < 150 {
		t.Errorf("%d of %d entries could be read", len(out), n)
	}
	return out
}

// used finds every text that a person can see: in the scripts, in the page and in the answers of the server.
func used(t *testing.T) map[string]string {
	out := map[string]string{}
	collect := func(root, ext string, find func(path, text string) []string) {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ext) || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, "ka.js") {
				return err
			}
			b, err := os.ReadFile(p)
			for _, s := range find(p, string(b)) {
				out[s] = p
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	all := func(re *regexp.Regexp, text string, group int) (list []string) {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			list = append(list, m[group])
		}
		return list
	}
	single := regexp.MustCompile(`\bt\(` + quoted)
	counted := regexp.MustCompile(`\btn\([^']+, ` + quoted + `, ` + quoted + `\)`)
	collect("static/js", ".js", func(p, text string) []string {
		if a, b := strings.Count(text, "tn("), len(counted.FindAllString(text, -1)); a != b && !strings.HasSuffix(p, "util.js") {
			t.Errorf("%s: %d calls of tn, %d understood", p, a, b)
		}
		return append(all(single, text, 1), all(counted, text, 2)...)
	})
	server := regexp.MustCompile(`say\.T\("((?:[^"\\]|\\.)*)"`)
	for _, dir := range []string{".", "../internal"} {
		collect(dir, ".go", func(p, text string) []string { return all(server, text, 1) })
	}
	between := regexp.MustCompile(`>([^<>]*[A-Za-zა-ჿ][^<>]*)<`)
	attribute := regexp.MustCompile(` (?:title|placeholder|aria-label)="([^"]*)"`)
	collect("static", ".html", func(p, text string) []string {
		text = text[strings.Index(text, "<body>"):]
		list := append(all(between, text, 1), all(attribute, text, 1)...)
		for i := range list {
			list[i] = html.UnescapeString(list[i])
		}
		return list
	})
	for _, name := range []string{"logd"} { // the same in every language
		delete(out, name)
	}
	return out
}

// Every text must have a Georgian translation with the same values, and nothing may be left over.
func TestTranslation(t *testing.T) {
	ka, have := dictionary(t), used(t)
	if len(have) < 150 {
		t.Fatalf("only %d texts were found", len(have))
	}
	for s, where := range have {
		if _, ok := ka[s]; !ok {
			t.Errorf("no Georgian text for %q (%s)", s, where)
		}
	}
	same := []string{"Regex", "Facility", "Thread", "Active Directory", "Other"} // technical words stay as they are, and Other is a group like Linux and Windows
	for en, k := range ka {
		if have[en] == "" {
			t.Errorf("nobody uses %q", en)
		}
		a, b := places.FindAllString(en, -1), places.FindAllString(k, -1)
		slices.Sort(a)
		slices.Sort(b)
		if !slices.Equal(a, b) {
			t.Errorf("different values: %q, %q", en, k)
		}
		if !georgian.MatchString(k) && !slices.Contains(same, en) {
			t.Errorf("not translated: %q, %q", en, k)
		}
		if georgian.MatchString(en) {
			t.Errorf("Georgian on the English side: %q", en)
		}
	}
}

// English is the default, so Georgian may only be in the dictionary and on the button that leads to it.
func TestEnglishIsDefault(t *testing.T) {
	for _, root := range []string{"static", ".", "../internal", "../main.go", "../term.go"} {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, "ka.js") || strings.HasSuffix(p, ".woff2") {
				return err
			}
			b, err := os.ReadFile(p)
			for i, l := range strings.Split(string(b), "\n") {
				if georgian.MatchString(l) && !strings.Contains(l, "'ქართული' : 'English'") {
					t.Errorf("%s:%d: %s", p, i+1, strings.TrimSpace(l))
				}
			}
			return err
		})
	}
}
