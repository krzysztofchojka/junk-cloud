// Package guard spowalnia zgadywanie haseł: po kilku błędach każda kolejna
// próba wymaga coraz dłuższej przerwy.
package guard

import (
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"junkcloud/internal/nodes"
)

// Rule: po Free błędach przerwa First, potem dwa razy dłuższa, najwyżej Max.
type Rule struct {
	Free       int
	First, Max time.Duration
}

var (
	// PerIP: jeden adres. Łapie też spam na wiele kont naraz.
	PerIP = Rule{5, 10 * time.Second, 15 * time.Minute}
	// PerAccount: konto atakowane z wielu adresów. Najwyżej minuta, bo tę
	// przerwę może wywołać obcy, a czeka na nią także właściciel.
	PerAccount = Rule{5, 5 * time.Second, time.Minute}
)

// Wait to odmowa z czasem do następnej próby.
type Wait time.Duration

func (w Wait) Seconds() int { return int(time.Duration(w)/time.Second) + 1 }
func (w Wait) Error() string {
	return fmt.Sprintf("Za dużo prób logowania, odczekaj %d s.", w.Seconds())
}

type entry struct {
	n           int
	until, last time.Time
}

type Guard struct {
	mu    sync.Mutex
	m     map[string]*entry
	known map[string]time.Time
	now   func() time.Time
}

func New() *Guard {
	return &Guard{m: map[string]*entry{}, known: map[string]time.Time{}, now: time.Now}
}

// Check zwraca Wait, gdy któryś z kluczy ma przerwę.
func (g *Guard) Check(keys ...string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	var d time.Duration
	for _, k := range keys {
		if e := g.m[k]; e != nil {
			d = max(d, e.until.Sub(g.now()))
		}
	}
	if d > 0 {
		return Wait(d)
	}
	return nil
}

// Fail zapisuje błąd. Zwraca true, gdy właśnie on zaczął serię przerw.
func (g *Guard) Fail(k string, r Rule) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if len(g.m) > 10000 { // tylko stare: zalew nazw nie może skasować cudzej blokady
		for x, e := range g.m {
			if now.Sub(e.last) > time.Hour {
				delete(g.m, x)
			}
		}
	}
	e := g.m[k]
	if e == nil {
		if len(g.m) > 200000 {
			return false
		}
		e = &entry{}
		g.m[k] = e
	}
	if now.Sub(e.last) > 24*time.Hour {
		e.n = 0
	}
	e.last = now
	if e.n++; e.n < r.Free {
		return false
	}
	e.until = now.Add(min(r.Max, r.First<<min(e.n-r.Free, 10)))
	return e.n == r.Free
}

// OK zeruje liczniki po udanym logowaniu.
func (g *Guard) OK(keys ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, k := range keys {
		delete(g.m, k)
	}
}

const knownFor = 30 * 24 * time.Hour

// Trust zapamiętuje, że to konto logowało się już z tego adresu.
func (g *Guard) Trust(user, ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.known) > 10000 {
		clear(g.known)
	}
	g.known[user+"\n"+ip] = g.now()
}

func (g *Guard) Trusted(user, ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	t, ok := g.known[user+"\n"+ip]
	return ok && g.now().Sub(t) < knownFor
}

// Zaufane reverse proxy na innych maszynach i ostatnie, któremu jeszcze nie
// ufamy: kreator proponuje je administratorowi.
var proxies, stranger atomic.Value

// TrustProxies ustawia adresy IP zaufanych proxy.
func TrustProxies(l []string) { proxies.Store(l) }

// Stranger zwraca adres z sieci prywatnej, który ostatnio przysłał X-Real-IP,
// a nie jest na liście zaufanych ("" = brak).
func Stranger() string {
	s, _ := stranger.Load().(string)
	if l, _ := proxies.Load().([]string); slices.Contains(l, s) {
		return ""
	}
	return s
}

// ClientIP: za reverse proxy na tym samym serwerze (albo z listy TrustProxies)
// prawdziwy adres jest w nagłówku. Od innych nadawców nagłówek jest pomijany.
func ClientIP(r *http.Request) string {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if x := net.ParseIP(r.Header.Get("X-Real-IP")); x != nil {
		l, _ := proxies.Load().([]string)
		switch s := nodes.Scope(ip); {
		case s == nodes.Local || slices.Contains(l, ip):
			return x.String()
		case s == nodes.Private:
			stranger.Store(ip)
		}
	}
	return ip
}

// Net to klucz adresu. W IPv6 jeden klient ma całą sieć /64, więc liczy się
// ona, a nie adres.
func Net(s string) string {
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	if ip := net.ParseIP(s); ip != nil {
		if s = ip.String(); ip.To4() == nil {
			s = ip.Mask(net.CIDRMask(64, 128)).String()
		}
	}
	return "ip/" + s
}
