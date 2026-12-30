package fault

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"logd/internal/event"
)

// How well are the groups those that people have found? LOGHUB is a copy of github.com/logpai/loghub.
func TestLoghub(t *testing.T) {
	dir := os.Getenv("LOGHUB")
	if dir == "" {
		t.Skip("LOGHUB is not set")
	}
	files, _ := filepath.Glob(dir + "/*/*_structured.csv")
	sum := 0.0
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := csv.NewReader(f).ReadAll()
		f.Close()
		if err != nil {
			t.Fatal(name, err)
		}
		content, id := -1, -1
		for i, c := range rows[0] {
			switch c {
			case "Content":
				content = i
			case "EventId":
				id = i
			}
		}
		g := New()
		got := make([]ID, len(rows)-1)
		for i, r := range rows[1:] {
			got[i] = g.Of(&event.Event{App: "x", Level: event.Error, Msg: r[content]})
		}
		truth, mine := map[string][]int{}, map[ID][]int{}
		for i, r := range rows[1:] {
			if f := g.Get(got[i]); f != nil {
				got[i] = f.ID
			}
			truth[r[id]] = append(truth[r[id]], i)
			mine[got[i]] = append(mine[got[i]], i)
		}
		right, pairs, tp, all := 0, 0, 0, 0
		for _, l := range truth {
			all += len(l) * (len(l) - 1) / 2
			if m := mine[got[l[0]]]; len(m) == len(l) {
				same := true
				for _, i := range l {
					same = same && got[i] == got[l[0]]
				}
				if same {
					right += len(l)
				}
			}
		}
		both := map[string]int{}
		for i, r := range rows[1:] {
			both[r[id]+"/"+got[i].String()]++
		}
		for _, n := range both {
			tp += n * (n - 1) / 2
		}
		for _, l := range mine {
			pairs += len(l) * (len(l) - 1) / 2
		}
		ga := float64(right) / float64(len(got))
		sum += ga
		t.Logf("%-12s right %.3f   precision %.3f  recall %.3f   groups %4d, really %4d", filepath.Base(filepath.Dir(name)), ga, float64(tp)/float64(max(1, pairs)), float64(tp)/float64(max(1, all)), len(mine), len(truth))
		if os.Getenv("SHOW") == filepath.Base(filepath.Dir(name)) {
			for eid, l := range truth {
				ids := map[ID]int{}
				for _, i := range l {
					ids[got[i]]++
				}
				if len(ids) > 1 || len(mine[got[l[0]]]) != len(l) {
					fmt.Printf("%s %d: %s\n", eid, len(l), rows[l[0]+1][len(rows[0])-1])
					k := 0
					for x, n := range ids {
						if k++; k < 6 {
							fmt.Printf("      %d of %d: %s\n", n, len(mine[x]), g.Get(x).Title())
						}
					}
				}
			}
		}
	}
	t.Logf("mean %.3f", sum/float64(len(files)))
}
