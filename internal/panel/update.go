package panel

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
)

// Aktualizacje serwerów i skarbców. Uruchamia je tylko administrator, a każdy
// odbiorca i tak przyjmie wyłącznie nowsze wydanie z ważnym podpisem.

type updateJob struct {
	To    string `json:"to"`
	State string `json:"state"` // sending, sent, error
	Error string `json:"error,omitempty"`
	At    int64  `json:"at"`
}

type updatesOut struct {
	update.Info
	Jobs map[string]updateJob `json:"jobs"`
}

func (p *Panel) updates() updatesOut {
	i := p.Releases.Known()
	p.mu.Lock()
	defer p.mu.Unlock()
	return updatesOut{i, maps.Clone(p.jobs)}
}

// target szuka komputera po ID wśród serwerów i skarbców.
func (p *Panel) target(id string) (name string, b cluster.Build, err error) {
	var n store.Node
	if p.S.Get(store.KNode, id, &n) == nil {
		if n.Revoked {
			return "", b, store.ErrNotFound
		}
		if id == p.S.Node {
			return n.Name, p.C.Build(), nil
		}
		return n.Name, p.C.Status()[id].Build, nil
	}
	var g store.Guest
	if err := p.S.Get(store.KGuest, id, &g); err != nil || g.Revoked {
		return "", b, store.ErrNotFound
	}
	return g.Name, p.C.GuestStatus()[id].Build, nil
}

func (p *Panel) updateRoutes() {
	if p.Releases == nil {
		return
	}
	p.jobs = map[string]updateJob{}
	handle(p, "POST /api/update/check", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Force bool }) (any, error) {
		return p.Releases.Check(r.Context(), in.Force), nil
	})
	handle(p, "POST /api/update/start", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		name, b, err := p.target(in.ID)
		if err != nil {
			return nil, err
		}
		to := p.Releases.Known().Latest
		switch {
		case b.Version == "":
			return nil, bad(name + " jest teraz niedostępny.")
		case b.Platform == "":
			return nil, bad(name + " przyjmuje aktualizacje tylko ręcznie.")
		case !update.Newer(to, b.Version):
			return nil, bad(name + " ma już najnowszą wersję.")
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if j := p.jobs[in.ID]; j.State == "sending" {
			return nil, bad("Paczka jest już w drodze.")
		}
		p.jobs[in.ID] = updateJob{To: to, State: "sending", At: time.Now().UnixMilli()}
		p.S.Event("warn", "aktualizacja", "%s aktualizuje %s: %s → %s", u.Name, name, b.Version, to)
		// W tle: Cloudflare nie czeka na odpowiedź dłużej niż 100 sekund.
		go p.sendUpdate(in.ID, name, to, b.Platform)
		return nil, nil
	})
}

func (p *Panel) sendUpdate(id, name, to, platform string) {
	c, f := context.WithTimeout(context.Background(), 15*time.Minute)
	defer f()
	_, b, err := p.Releases.Bundle(c, platform)
	if err == nil {
		if id == p.S.Node {
			err = p.Up.Accept(bytes.NewReader(b))
		} else {
			err = p.C.SendUpdate(c, id, b)
		}
	}
	j := updateJob{To: to, State: "sent", At: time.Now().UnixMilli()}
	if err != nil {
		if errors.Is(err, provider.ErrOffline) {
			err = errors.New("stracił połączenie")
		}
		j.State, j.Error = "error", err.Error()
		p.S.Event("error", "aktualizacja", "%s: %v", name, err)
	}
	p.mu.Lock()
	p.jobs[id] = j
	p.mu.Unlock()
}
