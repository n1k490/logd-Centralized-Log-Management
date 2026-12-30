package filter

import (
	"regexp/syntax"
	"slices"
	"unicode"
)

// A regular expression can only be tested against every line, one by one. But most expressions have fixed parts:
// "took \d+ ms" cannot match without "took ". The word index of the database finds these quickly, so only few lines are left to test.

const (
	maxTexts = 12 // alternatives in one list
	maxClass = 3  // characters of a class like [ab] that are worth trying one by one
	maxLong  = 200
)

// anchored tells whether the expression asks for the start of the line.
func anchored(re *syntax.Regexp) bool {
	return re.Op == syntax.OpBeginText || re.Op == syntax.OpBeginLine || slices.ContainsFunc(re.Sub, anchored)
}

// needs returns lists of texts. Every match contains at least one text of every list.
func needs(re *syntax.Regexp) (out [][]string) {
	keep := func(set []string) {
		if len(set) > 0 && !slices.Contains(set, "") {
			out = append(out, set)
		}
	}
	switch re.Op {
	case syntax.OpCapture, syntax.OpPlus:
		return needs(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min > 0 {
			return needs(re.Sub[0])
		}
	case syntax.OpConcat:
		run := []string{""} // what the parts that stand next to each other can be together
		for _, sub := range re.Sub {
			if set := texts(sub); set != nil {
				if both := join(run, set); both != nil {
					run = both
				} else { // too many combinations
					keep(run)
					run = set
				}
				continue
			}
			keep(run)
			run = []string{""}
			out = append(out, needs(sub)...)
		}
		keep(run)
	case syntax.OpAlternate:
		if set := texts(re); set != nil {
			keep(set)
			break
		}
		var all []string
		for _, sub := range re.Sub { // one list of every alternative, the one with the longest texts
			lists := needs(sub)
			if len(lists) == 0 {
				return nil
			}
			best := slices.MaxFunc(lists, func(a, b []string) int { return shortest(a) - shortest(b) })
			if all = union(all, best); all == nil {
				return nil
			}
		}
		keep(all)
	default:
		keep(texts(re))
	}
	return out
}

func shortest(set []string) int {
	n := maxLong
	for _, s := range set {
		n = min(n, len(s))
	}
	return n
}

// texts lists everything that the expression can match, or nil if that is too much.
func texts(re *syntax.Regexp) []string {
	switch re.Op {
	case syntax.OpEmptyMatch, syntax.OpWordBoundary, syntax.OpNoWordBoundary, syntax.OpEndLine, syntax.OpEndText:
		return []string{""}
	case syntax.OpLiteral:
		b := make([]rune, len(re.Rune))
		for i, r := range re.Rune {
			if r > unicode.MaxASCII && unicode.SimpleFold(r) != r {
				return nil // the word index knows only Latin letters in both cases
			}
			b[i] = r
		}
		return []string{Lower(string(b))}
	case syntax.OpCharClass:
		var out []string
		for i := 0; i < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				if r > unicode.MaxASCII && r != 'ſ' && r != 'K' { // the other forms of s and k, nobody writes them
					return nil
				}
				if r <= unicode.MaxASCII {
					if s := Lower(string(r)); !slices.Contains(out, s) {
						out = append(out, s)
					}
				}
				if len(out) > maxClass {
					return nil
				}
			}
		}
		return out
	case syntax.OpCapture:
		return texts(re.Sub[0])
	case syntax.OpQuest:
		return union([]string{""}, texts(re.Sub[0]))
	case syntax.OpRepeat:
		if re.Min != re.Max {
			return nil
		}
		out := []string{""}
		for range re.Min {
			if out = join(out, texts(re.Sub[0])); out == nil {
				return nil
			}
		}
		return out
	case syntax.OpConcat:
		out := []string{""}
		for _, sub := range re.Sub {
			if out = join(out, texts(sub)); out == nil {
				return nil
			}
		}
		return out
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			if out = union(out, texts(sub)); out == nil {
				return nil
			}
		}
		return out
	}
	return nil
}

// join puts every text of b behind every text of a.
func join(a, b []string) (out []string) {
	if len(a)*len(b) > maxTexts {
		return nil
	}
	for _, x := range a {
		for _, y := range b {
			if len(x)+len(y) > maxLong {
				return nil
			}
			out = append(out, x+y)
		}
	}
	return out
}

func union(a, b []string) []string {
	if b == nil || len(a)+len(b) > maxTexts {
		return nil
	}
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
