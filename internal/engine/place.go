package engine

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"junkcloud/internal/crypt"
)

// Pula to kilka dysków w jednej pozycji mirrora. Sumuje miejsce, ale nie tnie
// plików: wszystkie kawałki pliku idą na jeden dysk, więc awaria dysku zabiera
// tylko pliki z niego. Plik dzieli się dopiero, gdy wybrany dysk się zapełni
// albo przestanie odpowiadać w trakcie zapisu.

// homes pamięta dysk wybrany dla pliku w trakcie zapisu.
type homes struct {
	mu sync.Mutex
	m  map[string]home
}

type home struct {
	prov string
	at   time.Time
}

func homeKey(file string, slot []string) string { return file + "/" + strings.Join(slot, ",") }

func (h *homes) get(file string, slot []string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.m[homeKey(file, slot)].prov
}

func (h *homes) set(file string, slot []string, prov string) {
	if len(slot) < 2 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.m) > 20000 { // wpisy starsze niż doba (najdłuższy multipart) są zbędne
		for k, x := range h.m {
			if time.Since(x.at) > 24*time.Hour {
				delete(h.m, k)
			}
		}
	}
	h.m[homeKey(file, slot)] = home{prov, time.Now()}
}

// findHome ustala dysk pliku na podstawie kopii, które już na nim są.
func (e *Engine) findHome(vid string, slot []string) {
	var id string
	e.S.DB.QueryRow(`SELECT p.provider FROM chunks c JOIN places p ON p.chunk=c.chunk WHERE c.vid=? AND p.provider IN (`+marks(len(slot))+`)
		GROUP BY p.provider ORDER BY SUM(p.size) DESC LIMIT 1`, append([]any{vid}, anys(slot)...)...).Scan(&id)
	if id != "" {
		e.homes.set(vid, slot, id)
	}
}

const unlimited = math.MaxInt64

const slowUp = 1 << 20 // B/s; szybszy dysk nigdy nie jest „zamulony”

// room to wolne miejsce na nasze dane, z limitu użytkownika i z pomiaru dysku.
func (e *Engine) room(p *prov) int64 {
	n := int64(unlimited)
	if p.P.MaxBytes > 0 {
		e.mu.RLock()
		n = p.P.MaxBytes - p.used
		e.mu.RUnlock()
	}
	if u := p.Health().Usage; u.Limit > 0 {
		n = min(n, u.Limit-u.Used)
	}
	return max(0, n)
}

// writable zwraca dyski pozycji, na które można teraz pisać. Pierwszy jest
// dysk, na którym leży już ten plik. Pozostałe losuje stała funkcja nazwy
// pliku, proporcjonalnie do wolnego miejsca, żeby zapełniały się równo.
func (e *Engine) writable(b *Bucket, file string, slot []string, size int64) []*prov {
	var used map[string]int64
	u := e.friend(b.Owner)
	if u != nil {
		var err error
		if used, err = e.FriendUse(u); err != nil {
			return nil
		}
	}
	type cand struct {
		p     *prov
		room  int64
		score float64
	}
	var cs []cand
	var top int64 = 1
	for _, id := range slot {
		p := e.prov(id)
		if p == nil || p.P.State != "" || !p.Online() || e.overMonth(p, false) {
			continue
		}
		r := e.room(p)
		if u != nil {
			r = min(r, left(u, id, used))
		}
		if r < size {
			continue
		}
		if r != unlimited {
			top = max(top, r)
		}
		cs = append(cs, cand{p: p, room: r})
	}
	if len(cs) > 1 {
		mine := e.homes.get(file, slot)
		for i := range cs {
			c := &cs[i]
			// Dysk bez limitu liczy się jak największy ze znanych.
			w := float64(min(c.room, top))
			h := (float64(rank(file, c.p.ID)>>11) + 0.5) / (1 << 53)
			c.score = -w / math.Log(h)
			if c.p.ID == mine {
				c.score = math.Inf(1)
			}
		}
		var fast int64
		for _, c := range cs {
			fast = max(fast, c.p.UpSpeed())
		}
		for i := range cs {
			c := &cs[i]
			// Zamulony dysk dostaje nowe pliki dopiero, gdy na szybszych brak
			// miejsca. Pomiar starzeje się po 10 minutach i dysk próbuje znowu.
			if s := c.p.UpSpeed(); s > 0 && s < slowUp && s < fast/4 && c.p.ID != mine {
				c.score -= 1e30
			}
		}
		sort.SliceStable(cs, func(i, j int) bool { return cs[i].score > cs[j].score })
	}
	o := make([]*prov, len(cs))
	for i, c := range cs {
		o[i] = c.p
	}
	return o
}

type sizeKey struct{}

// WithSize podaje rozmiar pliku znany przed zapisem, żeby w puli wybrać dysk,
// na którym zmieści się w całości.
func WithSize(ctx context.Context, n int64) context.Context {
	return context.WithValue(ctx, sizeKey{}, n)
}

func (e *Engine) reserveHome(ctx context.Context, b *Bucket, file string) {
	n, _ := ctx.Value(sizeKey{}).(int64)
	if n <= 0 {
		return
	}
	n += crypt.Overhead * (n/crypt.Frame + n/b.ChunkSize + 2)
	for _, slot := range b.Mirror {
		if len(slot) > 1 && e.homes.get(file, slot) == "" {
			if w := e.writable(b, file, slot, n); len(w) > 0 {
				e.homes.set(file, slot, w[0].ID)
			}
		}
	}
}
