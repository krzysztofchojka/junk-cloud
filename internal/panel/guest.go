package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/crypt"
	"junkcloud/internal/guard"
	"junkcloud/internal/store"
	"junkcloud/internal/vault"
)

// ---- panel gościa: działa na komputerze znajomego, bez bazy sieci ----

const guestFor = 30 * 24 * time.Hour

type guestPanel struct {
	v     *vault.Vault
	g     *guard.Guard
	argon chan struct{}
	mu    sync.Mutex
	sess  map[string]time.Time // skrót ciasteczka → koniec; restart wylogowuje
}

// Guest zwraca panel skarbca.
func Guest(v *vault.Vault) http.Handler {
	p := &guestPanel{v: v, g: guard.New(), argon: make(chan struct{}, 1), sess: map[string]time.Time{}}
	m := http.NewServeMux()
	type req = map[string]any
	do := func(pat string, open bool, f func(w http.ResponseWriter, r *http.Request, in json.RawMessage) (any, error)) {
		m.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			out, err := func() (any, error) {
				if !open && !p.in(r) {
					return nil, httpErr{401, "Zaloguj się."}
				}
				var in json.RawMessage
				if r.Method != http.MethodGet {
					if r.Header.Get("X-JC") != "1" {
						return nil, httpErr{403, "Brak nagłówka panelu."}
					}
					if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
						return nil, bad("Nieprawidłowe dane.")
					}
				}
				return f(w, r, in)
			}()
			if err != nil {
				code := 400
				var h httpErr
				var wait guard.Wait
				if errors.As(err, &h) {
					code = h.code
				} else if errors.As(err, &wait) {
					code = 429
					w.Header().Set("Retry-After", strconv.Itoa(wait.Seconds()))
				}
				w.WriteHeader(code)
				out = map[string]string{"error": err.Error()}
			} else if out == nil {
				out = req{"ok": true}
			}
			json.NewEncoder(w).Encode(out)
		})
	}
	do("GET /api/ready", true, func(http.ResponseWriter, *http.Request, json.RawMessage) (any, error) {
		return req{"ready": true, "guest": true}, nil
	})
	do("POST /api/login", true, func(w http.ResponseWriter, r *http.Request, b json.RawMessage) (any, error) {
		var in struct{ Pass string }
		json.Unmarshal(b, &in)
		return nil, p.login(w, r, in.Pass)
	})
	do("POST /api/logout", false, func(w http.ResponseWriter, r *http.Request, _ json.RawMessage) (any, error) {
		p.mu.Lock()
		clear(p.sess)
		p.mu.Unlock()
		return nil, nil
	})
	do("GET /api/vault", false, func(http.ResponseWriter, *http.Request, json.RawMessage) (any, error) { return v.View(), nil })
	do("POST /api/vault/set", false, func(_ http.ResponseWriter, _ *http.Request, b json.RawMessage) (any, error) {
		var in struct {
			Rate   int64
			Paused bool
		}
		if json.Unmarshal(b, &in) != nil {
			return nil, bad("Nieprawidłowe dane.")
		}
		return nil, v.Configure(in.Rate, in.Paused)
	})
	do("POST /api/vault/quota", false, func(_ http.ResponseWriter, _ *http.Request, b json.RawMessage) (any, error) {
		var in struct {
			ID    string
			Quota int64
		}
		if json.Unmarshal(b, &in) != nil {
			return nil, bad("Nieprawidłowe dane.")
		}
		return nil, v.SetQuota(in.ID, in.Quota)
	})
	do("POST /api/vault/disk", false, func(_ http.ResponseWriter, r *http.Request, b json.RawMessage) (any, error) {
		var in struct {
			Name, Path string
			Quota      int64
		}
		if json.Unmarshal(b, &in) != nil {
			return nil, bad("Nieprawidłowe dane.")
		}
		c, f := context.WithTimeout(r.Context(), 40*time.Second)
		defer f()
		return nil, v.AddDisk(c, in.Name, in.Path, in.Quota)
	})
	do("POST /api/vault/disk/leave", false, func(_ http.ResponseWriter, r *http.Request, b json.RawMessage) (any, error) {
		var in struct {
			ID string
			On bool
		}
		if json.Unmarshal(b, &in) != nil {
			return nil, bad("Nieprawidłowe dane.")
		}
		c, f := context.WithTimeout(r.Context(), 40*time.Second)
		defer f()
		gone, err := v.LeaveDisk(c, in.ID, in.On)
		return req{"gone": gone}, err
	})
	do("POST /api/vault/leave", false, func(_ http.ResponseWriter, _ *http.Request, b json.RawMessage) (any, error) {
		var in struct{ On bool }
		if json.Unmarshal(b, &in) != nil {
			return nil, bad("Nieprawidłowe dane.")
		}
		return nil, v.Leave(in.On)
	})
	do("POST /api/vault/manual", false, func(_ http.ResponseWriter, _ *http.Request, b json.RawMessage) (any, error) {
		var in struct{ On bool }
		if json.Unmarshal(b, &in) != nil {
			return nil, bad("Nieprawidłowe dane.")
		}
		return nil, v.SetManual(in.On)
	})
	do("POST /api/vault/token", false, func(_ http.ResponseWriter, r *http.Request, b json.RawMessage) (any, error) {
		var in struct{ Token string }
		json.Unmarshal(b, &in)
		c, f := context.WithTimeout(r.Context(), 40*time.Second)
		defer f()
		return nil, v.Rejoin(c, in.Token)
	})
	do("POST /api/vault/pass", false, func(w http.ResponseWriter, r *http.Request, b json.RawMessage) (any, error) {
		var in struct{ Old, New string }
		json.Unmarshal(b, &in)
		if err := p.check(r, in.Old); err != nil {
			return nil, err
		}
		u := store.User{Name: "gość"}
		if err := SetPassword(&u, in.New); err != nil {
			return nil, err
		}
		if err := v.SetUser(u); err != nil {
			return nil, err
		}
		return nil, p.login(w, r, in.New)
	})
	files, _ := pages(nil)
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		n := path.Base(r.URL.Path)
		if r.URL.Path == "/" {
			n = "guest.html"
		}
		if _, ok := files[n]; !ok || path.Ext(n) == ".html" && n != "guest.html" {
			http.NotFound(w, r)
			return
		}
		ServeAsset(w, r, n)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp(""))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		m.ServeHTTP(w, r)
	})
}

func (p *guestPanel) in(r *http.Request) bool {
	c, err := r.Cookie("jc_skarbiec")
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.sess[hash(c.Value)])
}

func (p *guestPanel) check(r *http.Request, pass string) error {
	k := ipKey(r)
	if err := p.g.Check(k); err != nil {
		return err
	}
	u := p.v.User()
	p.argon <- struct{}{}
	ok := len(u.Hash) > 0 && passOK(&u, pass)
	<-p.argon
	if !ok {
		p.g.Fail(k, guard.PerIP)
		return httpErr{403, "Złe hasło."}
	}
	p.g.OK(k)
	return nil
}

// login zaczyna sesję i kończy pozostałe: panel ma jednego użytkownika.
func (p *guestPanel) login(w http.ResponseWriter, r *http.Request, pass string) error {
	if err := p.check(r, pass); err != nil {
		return err
	}
	id := crypt.ID() + crypt.ID()
	p.mu.Lock()
	for k, t := range p.sess {
		if time.Now().After(t) {
			delete(p.sess, k)
		}
	}
	if r.URL.Path != "/api/login" { // zmiana hasła
		clear(p.sess)
	}
	p.sess[hash(id)] = time.Now().Add(guestFor)
	p.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "jc_skarbiec", Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(guestFor.Seconds()),
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
	return nil
}

// ---- skarbce widziane przez właściciela sieci ----

type guestOut struct {
	store.Guest
	Cert   string             `json:"cert,omitempty"` // zawsze puste
	Status cluster.PeerStatus `json:"status"`
}

func (p *Panel) guests() []guestOut {
	o := []guestOut{}
	gs, _ := store.All[store.Guest](p.S, store.KGuest)
	st := p.C.GuestStatus()
	for _, g := range gs {
		o = append(o, guestOut{Guest: g, Status: st[g.ID]})
	}
	return o
}

func (p *Panel) guestRoutes() {
	handle(p, "POST /api/guest/invite", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Name, ID string }) (any, error) {
		return p.inviteGuest(u, in.Name, in.ID)
	})
	handle(p, "POST /api/guest/revoke", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		var g store.Guest
		if err := p.S.Get(store.KGuest, in.ID, &g); err != nil {
			return nil, err
		}
		g.Revoked = true
		p.S.Event("warn", "skarbiec", "%s odłączył(a) skarbiec %s", u.Name, g.Name)
		return nil, p.S.Put(store.Write{Kind: store.KGuest, Key: g.ID, Doc: g})
	})
}

// inviteGuest: znajomy dostaje tylko publiczne adresy, chyba że sieć działa
// wyłącznie przez VPN lub LAN.
func (p *Panel) inviteGuest(u *store.User, name, id string) (any, error) {
	if id != "" {
		var g store.Guest
		if err := p.S.Get(store.KGuest, id, &g); err != nil {
			return nil, err
		}
		name = g.Name
	} else {
		if name = strings.TrimSpace(name); name == "" || len([]rune(name)) > 40 {
			return nil, bad("Podaj nazwę dysku, najwyżej 40 znaków.")
		}
		ps, err := store.All[store.Provider](p.S, store.KProvider)
		if err != nil {
			return nil, err
		}
		for _, x := range ps {
			if x.Name == name {
				return nil, bad("Taka nazwa dysku już istnieje.")
			}
		}
	}
	var pub []string
	all := p.inviteAddrs()
	for _, a := range all {
		if strings.HasPrefix(a, "https://") {
			pub = append(pub, a)
		}
	}
	if len(pub) == 0 {
		pub = all
	}
	if len(pub) == 0 {
		return nil, bad(noDoor)
	}
	t, err := p.C.InviteGuest(strings.Join(pub, ","), name, id)
	if err != nil {
		return nil, err
	}
	p.S.Event("warn", "skarbiec", "%s zaprosił(a) skarbiec %s", u.Name, name)
	return map[string]any{"token": t, "public": strings.HasPrefix(pub[0], "https://")}, nil
}

// guestRules pilnuje, żeby u znajomego leżały tylko szyfrowane, dodatkowe kopie.
// Własny skarbiec właściciela bucketu to dla niego zwykły dysk.
func guestRules(b store.Bucket, ps map[string]store.Provider, owner *store.User) error {
	own, any := false, false
	for _, s := range b.Mirror {
		mine := true
		for _, id := range s {
			if g, _ := owner.Grant(id); ps[id].Type == cluster.GuestType && !g.Own {
				any, mine = true, false
			}
		}
		own = own || mine
	}
	switch {
	case !any:
		return nil
	case !b.Encrypt:
		return bad("Skarbiec znajomego przyjmuje tylko szyfrowane buckety, a ten nie jest szyfrowany.")
	case !own:
		return bad("Skarbiec znajomego może być tylko dodatkową kopią. Dodaj co najmniej jedną kopię wyłącznie na własnych dyskach.")
	}
	return nil
}
