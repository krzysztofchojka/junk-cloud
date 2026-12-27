package vault

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

// View to wszystko, co pokazuje panel gościa. Nic więcej ten komputer nie wie.
type View struct {
	Name     string              `json:"name"`
	Disks    []DiskView          `json:"disks"`
	Version  string              `json:"version"`
	Used     int64               `json:"used"` // razem na wszystkich dyskach
	Quota    int64               `json:"quota"`
	Files    int64               `json:"files"`
	Ready    bool                `json:"ready"`
	Paused   bool                `json:"paused"`
	Leaving  bool                `json:"leaving"`
	RateBps  int64               `json:"rate_bps"`
	Since    int64               `json:"since"`
	Started  int64               `json:"started"`
	Last     int64               `json:"last"`
	In       int64               `json:"in"`
	Out      int64               `json:"out"`
	Writes   int64               `json:"writes"`
	Reads    int64               `json:"reads"`
	InSpeed  int64               `json:"in_speed"`
	OutSpeed int64               `json:"out_speed"`
	Days     map[string]Day      `json:"days"`
	Links    []cluster.GuestLink `json:"links"`
	Manual   bool                `json:"manual"`
}

type DiskView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Used    int64  `json:"used"`
	Quota   int64  `json:"quota"`
	Free    int64  `json:"free"`
	Files   int64  `json:"files"`
	Ready   bool   `json:"ready"`
	Main    bool   `json:"main"`
	Leaving bool   `json:"leaving"`
	Error   string `json:"error"`
}

// look pyta dysk o wolne miejsce. Zawieszony dysk USB nie zatrzyma panelu.
func (v *Vault) look(x *drive) (provider.Usage, error) {
	type res struct {
		u   provider.Usage
		err error
	}
	late := errors.New("dysk nie odpowiada")
	v.mu.Lock()
	if since := time.Since(x.asked); !x.asked.IsZero() {
		defer v.mu.Unlock()
		if since > 3*time.Second {
			return x.usage, late
		}
		return x.usage, nil // pyta już druga karta przeglądarki
	}
	x.asked = time.Now()
	v.mu.Unlock()
	c := make(chan res, 1)
	go func() {
		u, err := x.disk.Ping(context.Background())
		v.mu.Lock()
		x.asked, x.usage = time.Time{}, u
		v.mu.Unlock()
		c <- res{u, err}
	}()
	select {
	case r := <-c:
		return r.u, r.err
	case <-time.After(3 * time.Second):
		return provider.Usage{}, late
	}
}

func (v *Vault) View() View {
	links := v.guest.Links() // przed v.mu: Links pyta o ustawienia
	v.mu.Lock()
	l := slices.Clone(v.drives)
	v.mu.Unlock()
	us, errs := make([]provider.Usage, len(l)), make([]error, len(l))
	var wg sync.WaitGroup
	for i, x := range l {
		wg.Go(func() { us[i], errs[i] = v.look(x) })
	}
	wg.Wait()
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	o := View{Name: v.set.Name, Version: v.Version, Ready: true, Paused: v.set.Paused, Leaving: v.set.Leaving, RateBps: v.set.RateBps,
		Since: v.st.Since, Started: v.started.UnixMilli(), In: v.st.In, Out: v.st.Out, Writes: v.st.Writes, Reads: v.st.Reads,
		InSpeed: v.speed[0].rate(now), OutSpeed: v.speed[1].rate(now), Days: maps.Clone(v.st.Days), Links: links, Manual: v.set.Manual}
	for i, x := range l {
		d, ok := v.set.disk(x.id)
		if !ok { // właśnie dodawany albo wycofany
			continue
		}
		w := DiskView{ID: x.id, Name: d.Name, Path: d.Path, Used: x.used, Quota: d.Quota, Free: us[i].Limit - us[i].Used, Files: x.files,
			Ready: x.counted, Main: x.id == v.set.Provider, Leaving: d.Leaving, Error: x.lastErr}
		if errs[i] != nil {
			w.Error = errs[i].Error()
		}
		o.Disks = append(o.Disks, w)
		o.Used, o.Quota, o.Files, o.Ready = o.Used+w.Used, o.Quota+w.Quota, o.Files+w.Files, o.Ready && w.Ready
	}
	if !v.last.IsZero() {
		o.Last = v.last.UnixMilli()
	}
	return o
}

// Configure zmienia to, o czym decyduje właściciel dysku.
func (v *Vault) Configure(bps int64, paused bool) error {
	if bps != 0 && bps < 64<<10 {
		return errors.New("limit prędkości: co najmniej 0,1 MB/s albo puste pole")
	}
	return v.change(func(s *Settings) { s.RateBps, s.Paused = bps, paused })
}

// Leave zapowiada odejście albo je odwołuje; sieć dowie się w kilka sekund.
func (v *Vault) Leave(on bool) error {
	return v.change(func(s *Settings) {
		s.Leaving = on
		for i := range s.More { // sieć zmienia wtedy stan wszystkich dysków naraz
			s.More[i].Leaving = false
		}
	})
}

func (v *Vault) User() store.User { return v.settings().User }

func (v *Vault) SetUser(u store.User) error { return v.change(func(s *Settings) { s.User = u }) }

// SetManual wyłącza albo włącza aktualizacje robione przez właściciela sieci.
func (v *Vault) SetManual(on bool) error { return v.change(func(s *Settings) { s.Manual = on }) }
