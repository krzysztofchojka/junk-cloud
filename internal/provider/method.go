package provider

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// MethodStat opisuje jedną metodę dostępu dla jednej operacji.
type MethodStat struct {
	Op    string `json:"op"`
	Name  string `json:"name"`
	Bps   int64  `json:"bps"`
	Fails int    `json:"fails"`
	Down  bool   `json:"down"`
	Err   string `json:"err,omitempty"`
}

type method struct {
	name  string
	bps   int64
	fails int
	until time.Time
	err   string
}

// chooser wybiera metodę: kolejność startowa, a po pomiarach zmiana tylko
// przy wyraźnej (2x) przewadze. Co 50 operacji próbuje drugiej metody.
type chooser struct {
	op  string
	mu  sync.Mutex
	ms  []*method
	n   int
	pin string
}

func newChooser(op, pin string, names ...string) *chooser {
	c := &chooser{op: op, pin: pin}
	for _, n := range names {
		c.ms = append(c.ms, &method{name: n})
	}
	return c
}

func (c *chooser) order(probe bool) []*method {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	out := append([]*method(nil), c.ms...)
	now := time.Now()
	best := out[0]
	for _, m := range out[1:] {
		if best.bps > 0 && m.bps > 2*best.bps {
			best = m
		}
	}
	rank := func(m *method) int {
		switch {
		case now.Before(m.until):
			return 3
		case m.name == c.pin:
			return 0
		case m == best:
			return 1
		}
		return 2
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	if probe && c.pin == "" && c.n%50 == 0 && len(out) > 1 && now.After(out[1].until) {
		out[0], out[1] = out[1], out[0]
	}
	return out
}

// run próbuje metod po kolei. ErrNotExist kończy próby od razu.
func (c *chooser) run(ctx context.Context, size int64, f func(name string) error) error {
	var last error
	for _, m := range c.order(size > 1<<20) {
		t := time.Now()
		err := f(m.name)
		if ctx.Err() != nil {
			if context.Cause(ctx) == errStall { // następnym razem spróbuj inaczej
				c.mu.Lock()
				m.fails, m.err = m.fails+1, errStall.Error()
				m.until = time.Now().Add(2 * time.Minute)
				c.mu.Unlock()
			}
			return errors.Join(ctx.Err(), err)
		}
		c.mu.Lock()
		if err == nil || errors.Is(err, ErrNotExist) {
			m.fails, m.err = 0, ""
			if s := time.Since(t).Seconds(); err == nil && size > 1<<20 && s > 0 {
				m.bps = ewma(m.bps, int64(float64(size)/s))
			}
		} else {
			m.fails++
			m.err = err.Error()
			if m.fails >= 3 {
				m.until = time.Now().Add(min(10*time.Minute, time.Duration(m.fails)*20*time.Second))
			}
		}
		c.mu.Unlock()
		if err == nil || errors.Is(err, ErrNotExist) {
			return err
		}
		last = err
	}
	return last
}

func (c *chooser) stats() []MethodStat {
	c.mu.Lock()
	defer c.mu.Unlock()
	var o []MethodStat
	for _, m := range c.ms {
		o = append(o, MethodStat{c.op, m.name, m.bps, m.fails, time.Now().Before(m.until), m.err})
	}
	return o
}
