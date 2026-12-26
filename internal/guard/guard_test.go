package guard

import (
	"fmt"
	"testing"
	"time"
)

func TestDelays(t *testing.T) {
	g, now := New(), time.Now()
	g.now = func() time.Time { return now }
	for i := range 4 {
		if g.Fail("a", PerIP) || g.Check("a") != nil {
			t.Fatal("za wcześnie", i)
		}
	}
	for i, want := range []time.Duration{10, 20, 40, 80, 160, 320, 640, 900, 900} {
		if g.Fail("a", PerIP) != (i == 0) {
			t.Fatal("początek serii", i)
		}
		if w := g.Check("b", "a"); w != Wait(want*time.Second) {
			t.Fatal(i, w)
		}
		now = now.Add(want * time.Second)
		if g.Check("a") != nil {
			t.Fatal("przerwa nie minęła", i)
		}
	}
	for range 1000 {
		g.Fail("u", PerAccount)
	}
	if g.Check("u") != Wait(time.Minute) {
		t.Fatal(g.Check("u"))
	}
	for i := range 10001 {
		g.Fail(fmt.Sprint("x", i), PerIP)
	}
	if g.Check("u") == nil {
		t.Fatal("zalew nazw skasował blokadę")
	}
	g.OK("u")
	if g.Check("u") != nil {
		t.Fatal("udane logowanie nie zeruje")
	}
	if Net("[2001:db8::1]:5") != Net("2001:db8::ffff") || Net("1.2.3.4:5") != Net("::ffff:1.2.3.4") || Net("1.2.3.4") == Net("1.2.3.5") {
		t.Fatal("klucze adresów")
	}
}
