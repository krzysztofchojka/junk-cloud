package alert

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWatch(t *testing.T) {
	w, now := newWatch(), time.Now()
	var got []string
	var fail error
	step := func(after time.Duration, cur map[string]string, leader bool) {
		now = now.Add(after)
		w.step(now, cur, leader, func(s string) error {
			if fail == nil {
				got = append(got, s)
			}
			return fail
		})
	}
	bad, ok := map[string]string{"node/a": "Serwer a"}, map[string]string{}
	step(0, bad, true)
	step(time.Minute, ok, true) // mrugnięcie
	if len(got) != 0 {
		t.Fatal("krótka przerwa wysłała wiadomość", got)
	}
	step(0, bad, true)
	fail = errors.New("x")
	step(hold, bad, true)
	fail = nil
	step(time.Minute, bad, true) // ponowienie po błędzie
	step(time.Minute, bad, true) // bez powtórek
	if len(got) != 1 || !strings.HasPrefix(got[0], "🔴") {
		t.Fatal(got)
	}
	step(time.Minute, ok, false) // lider wrócił, ale początek zgłosiliśmy my
	step(time.Minute, ok, false)
	if len(got) != 2 || !strings.HasPrefix(got[1], "🟢") {
		t.Fatal(got)
	}
	// Gdy zgłasza inny node, milczymy w obu momentach.
	step(0, bad, false)
	step(hold, bad, false)
	step(time.Minute, ok, false)
	if len(got) != 2 {
		t.Fatal(got)
	}
}
