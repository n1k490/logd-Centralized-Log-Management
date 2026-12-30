package watch

import (
	"logd/internal/fault"
	"logd/internal/store"
)

// QuietIn writes the exceptions as a condition for the database. Those with a text need none: their errors have no number.
func QuietIn(list []fault.Exception, groups *fault.Groups, ms int64) (out []store.Quiet) {
	for i := range list {
		x := &list[i]
		if x.Over(ms) || x.Kind == 0 && x.Text != "" {
			continue
		}
		q := store.Quiet{Host: x.Host, App: x.App}
		if x.Kind != 0 {
			for _, id := range groups.Family(x.Kind) {
				q.Faults = append(q.Faults, uint64(id))
			}
		}
		out = append(out, q)
	}
	return out
}
