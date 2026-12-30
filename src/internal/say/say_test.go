package say

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestText(t *testing.T) {
	x := T("{1} of {0}, {1} again", 5, "{0}")
	if x.String() != "{0} of 5, {0} again" { // a value is never read as a place
		t.Error(x)
	}
	b, _ := json.Marshal(x)
	if string(b) != `{"f":"{1} of {0}, {1} again","a":[5,"{0}"]}` {
		t.Error(string(b))
	}
	if y := From(fmt.Errorf("file: %w", x)); y.F != x.F || len(y.A) != 2 {
		t.Error(y)
	}
	if y := From(errors.New("disk {0} on fire")); y.String() != "disk {0} on fire" || y.A != nil {
		t.Error(y)
	}
}
