package vault

import (
	"context"
	"errors"
	"maps"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/store"
)

// View to wszystko, co pokazuje panel gościa. Nic więcej ten komputer nie wie.
type View struct {
	Name     string              `json:"name"`
	Path     string              `json:"path"`
	Version  string              `json:"version"`
	Used     int64               `json:"used"`
	Quota    int64               `json:"quota"`
	Free     int64               `json:"free"`
	Files    int64               `json:"files"`
	Ready    bool                `json:"ready"`
	Paused   bool                `json:"paused"`
	Leaving  bool                `json:"leaving"`
	RateBps  int64               `json:"rate_bps"`
	Error    string              `json:"error"`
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

func (v *Vault) View() View {
	links := v.guest.Links() // przed v.mu: Links pyta o ustawienia
	v.mu.Lock()
	d := v.disk
	v.mu.Unlock()
	c, f := context.WithTimeout(context.Background(), 5*time.Second)
	defer f()
	u, err := d.Ping(c)
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	o := View{Name: v.set.Name, Path: v.set.Path, Version: v.Version, Used: v.used, Quota: v.set.Quota, Free: u.Limit - u.Used, Files: v.files,
		Ready: v.counted, Paused: v.set.Paused, Leaving: v.set.Leaving, RateBps: v.set.RateBps, Error: v.lastErr,
		Since: v.st.Since, Started: v.started.UnixMilli(), In: v.st.In, Out: v.st.Out, Writes: v.st.Writes, Reads: v.st.Reads,
		InSpeed: v.speed[0].rate(now), OutSpeed: v.speed[1].rate(now), Days: maps.Clone(v.st.Days), Links: links, Manual: v.set.Manual}
	if err != nil {
		o.Error = err.Error()
	}
	if !v.last.IsZero() {
		o.Last = v.last.UnixMilli()
	}
	return o
}

// Configure zmienia to, o czym decyduje właściciel dysku.
func (v *Vault) Configure(quota, bps int64, paused bool) error {
	if quota < MinQuota {
		return errors.New("limit miejsca: co najmniej 1 GB")
	}
	if bps != 0 && bps < 64<<10 {
		return errors.New("limit prędkości: co najmniej 0,1 MB/s albo puste pole")
	}
	return v.change(func(s *Settings) { s.Quota, s.RateBps, s.Paused = quota, bps, paused })
}

// Leave zapowiada odejście albo je odwołuje; sieć dowie się w kilka sekund.
func (v *Vault) Leave(on bool) error { return v.change(func(s *Settings) { s.Leaving = on }) }

func (v *Vault) User() store.User { return v.settings().User }

func (v *Vault) SetUser(u store.User) error { return v.change(func(s *Settings) { s.User = u }) }

// SetManual wyłącza albo włącza aktualizacje robione przez właściciela sieci.
func (v *Vault) SetManual(on bool) error { return v.change(func(s *Settings) { s.Manual = on }) }
