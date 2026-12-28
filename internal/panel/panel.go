// Package panel to panel webowy i jego API.
package panel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"junkcloud/internal/alert"
	"junkcloud/internal/cluster"
	"junkcloud/internal/config"
	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/guard"
	"junkcloud/internal/nodes"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
)

//go:embed web
var web embed.FS

type Panel struct {
	S   *store.Store
	E   *engine.Engine
	C   *cluster.Cluster
	Cfg *config.Config
	Key []byte

	Front    Front          // nil w testach
	Up       *update.Target // ten serwer jako odbiorca nowej wersji
	Releases *update.Store  // magazyn wydań

	dnsBase  string
	mu       sync.Mutex
	accounts sync.Mutex // zmiany kont, patrz edit
	guard    *guard.Guard
	usedStep map[string]int64
	pending  map[string][]byte
	argon    chan struct{}
	mux      *http.ServeMux
	jobs     map[string]updateJob // ID komputera → trwająca albo ostatnia aktualizacja
	passkeys map[string]ceremony
	Files    map[string][]byte // dokumentacja i klient JS do pobrania
	Rescue   string            // opis odzyskiwania, tylko dla administratorów
	API      *s3api.Server     // API dla klientów pod /-/, także na adresie panelu
}

type httpErr struct {
	code int
	msg  string
}

func (e httpErr) Error() string { return e.msg }

func bad(m string) error { return httpErr{400, m} }

// Znajomy stoi najniżej: wchodzi tylko tam, gdzie wpisano wprost store.Friend,
// a te operacje same sprawdzają, czy bucket lub klucz jest jego.
var levels = map[string]int{store.Friend: 1, "viewer": 2, "operator": 3, "admin": 4}

// handle rejestruje operację API z wymaganą rolą ("" = bez logowania).
func handle[T any](p *Panel, pat, role string, f func(w http.ResponseWriter, r *http.Request, u *store.User, in T) (any, error)) {
	p.mux.HandleFunc(pat, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		out, err := func() (any, error) {
			// Treść najpierw: kto przeciąga jej wysyłanie, nie może działać na
			// uprawnieniach sprzed zablokowania konta.
			var in T
			if r.Method != http.MethodGet {
				// Nagłówek, którego obca strona nie wyśle bez zgody CORS.
				if r.Header.Get("X-JC") != "1" {
					return nil, httpErr{403, "Brak nagłówka panelu."}
				}
				if role != "" && p.who(r) == nil {
					return nil, httpErr{401, "Zaloguj się."}
				}
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
					return nil, bad("Nieprawidłowe dane: " + err.Error())
				}
			}
			var u *store.User
			if role != "" {
				if u = p.who(r); u == nil {
					return nil, httpErr{401, "Zaloguj się."}
				}
				if levels[u.Role] < levels[role] {
					return nil, httpErr{403, "Twoja rola na to nie pozwala."}
				}
			}
			return f(w, r, u, in)
		}()
		if err != nil {
			code := 400
			var h httpErr
			var wait guard.Wait
			if errors.As(err, &wait) {
				w.Header().Set("Retry-After", strconv.Itoa(wait.Seconds()))
				w.WriteHeader(429)
				json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "wait": wait.Seconds()})
				return
			}
			if errors.As(err, &h) {
				code = h.code
			} else if errors.Is(err, store.ErrNotFound) {
				code = 404
			}
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		if b, ok := out.([]byte); ok {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(b)
			return
		}
		if out == nil {
			out = map[string]bool{"ok": true}
		}
		json.NewEncoder(w).Encode(out)
	})
}

type none struct{}

func (p *Panel) Init() http.Handler {
	p.guard = guard.New()
	p.usedStep, p.pending = map[string]int64{}, map[string][]byte{}
	p.passkeys = map[string]ceremony{}
	p.argon = make(chan struct{}, 2)
	p.mux = http.NewServeMux()
	p.routes()
	p.wizardRoutes()
	p.guestRoutes()
	p.updateRoutes()
	p.linkRoutes()
	p.static()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp(""))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if p.cors(w, r) {
			return
		}
		p.mux.ServeHTTP(w, r)
	})
}

// cors wpuszcza zapytania z ciasteczkiem tylko ze wspólnej strony panelu.
// Zwraca true, gdy to było samo pytanie przeglądarki o zgodę.
func (p *Panel) cors(w http.ResponseWriter, r *http.Request) bool {
	site := p.Cfg.Panel.Site
	if site == "" {
		return false
	}
	h := w.Header()
	h.Add("Vary", "Origin")
	if r.Header.Get("Origin") != site || !strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	h.Set("Access-Control-Allow-Origin", site)
	h.Set("Access-Control-Allow-Credentials", "true")
	if r.Method != http.MethodOptions {
		return false
	}
	h.Set("Access-Control-Allow-Methods", "GET, POST")
	h.Set("Access-Control-Allow-Headers", "X-JC, Content-Type")
	h.Set("Access-Control-Max-Age", "7200")
	w.WriteHeader(204)
	return true
}

// pages przygotowuje pliki strony. Skrypty i style mają w adresie skrót treści
// ("?v=V" w plikach), bo Cloudflare każe przeglądarce trzymać je godzinami
// i po aktualizacji zostawałby stary panel.
// seed trafia do site.js: lista serwerów dla strony na Cloudflare.
func pages(seed []byte) (map[string][]byte, string) {
	sub, _ := fs.Sub(web, "web")
	files := map[string][]byte{}
	sum := sha256.New()
	fs.WalkDir(sub, ".", func(n string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files[n], _ = fs.ReadFile(sub, n)
			if n == "site.js" && seed != nil {
				files[n] = append(append([]byte("export const seed="), seed...), ";\n"...)
			}
			sum.Write([]byte(n))
			sum.Write(files[n])
		}
		return err
	})
	v := hex.EncodeToString(sum.Sum(nil))[:12]
	for n, b := range files {
		if e := path.Ext(n); e == ".html" || e == ".js" {
			files[n] = bytes.ReplaceAll(b, []byte("?v=V"), []byte("?v="+v))
		}
	}
	return files, v
}

// static wystawia stronę z tego serwera: panel w sieci prywatnej i zapasowy,
// gdy wspólna strona nie działa. Ścieżki w plikach są względne, bo panel bywa
// pod "/" i pod "/-/panel/".
func (p *Panel) static() {
	files, v := pages(nil)
	serve := func(pat, n string) {
		b := files[n]
		p.mux.HandleFunc("GET "+pat, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("ETag", `"`+v+`"`)
			http.ServeContent(w, r, n, time.Time{}, bytes.NewReader(b))
		})
	}
	for n := range files {
		if path.Ext(n) != ".html" {
			serve("/"+n, n)
		}
	}
	serve("/{$}", "index.html")
	serve("/index.html", "index.html")
	serve("/docs/{$}", "docs.html") // bez logowania
	p.mux.Handle("GET /docs", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "docs/")
		w.WriteHeader(http.StatusFound)
	}))
}

// confirm sprawdza hasło zalogowanego. Ma własny licznik prób ("c/"), żeby
// nieudane logowania obcych nie blokowały właściciela.
func (p *Panel) confirm(u *store.User, pass string) error {
	if err := p.guard.Check("c/" + u.Name); err != nil {
		return err
	}
	p.argon <- struct{}{}
	ok := passOK(u, pass)
	<-p.argon
	if !ok {
		p.guard.Fail("c/"+u.Name, guard.PerIP)
		return httpErr{403, "Złe hasło do konta."}
	}
	return nil
}

func (p *Panel) routes() {
	for _, m := range []string{"GET", "OPTIONS"} {
		p.mux.HandleFunc(m+" /-/", func(w http.ResponseWriter, r *http.Request) { p.API.Extra("panel", w, r) })
	}
	// Pliki pod adresem samego panelu, gdy strona nie jest na Cloudflare.
	for _, m := range []string{"GET", "POST", "PUT", "OPTIONS"} {
		p.mux.HandleFunc(m+" "+s3api.BrowseAPI, func(w http.ResponseWriter, r *http.Request) { p.API.ServeHTTP(w, r) })
	}
	handle(p, "POST /api/files/ticket", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Bucket string }) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola pozwala zobaczyć listę plików, ale nie ich treść."}
		}
		if err := p.owns(u, in.Bucket); err != nil {
			return nil, err
		}
		if _, err := p.E.Bucket(in.Bucket); err != nil {
			return nil, bad("Nie ma takiego bucketu.")
		}
		return map[string]any{"token": p.API.Ticket(u, in.Bucket), "seconds": int(s3api.TicketFor.Seconds())}, nil
	})
	handle(p, "POST /api/login", "", func(w http.ResponseWriter, r *http.Request, _ *store.User, in creds) (any, error) {
		return p.login(w, r, in)
	})
	handle(p, "POST /api/passkey/start", "", func(w http.ResponseWriter, r *http.Request, _ *store.User, _ none) (any, error) {
		return p.passkeyLoginStart(r)
	})
	handle(p, "POST /api/passkey/login", "", func(w http.ResponseWriter, r *http.Request, _ *store.User, in passkeyReply) (any, error) {
		return p.passkeyLogin(w, r, in)
	})
	handle(p, "POST /api/me/passkey/start", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Pass, Name string }) (any, error) {
		if err := p.confirm2(u, in.Pass); err != nil {
			return nil, err
		}
		return p.passkeyStart(r, u, in.Name)
	})
	handle(p, "POST /api/me/passkey/add", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in passkeyReply) (any, error) {
		return p.passkeyAdd(r, u, in)
	})
	handle(p, "POST /api/me/passkey/delete", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		p.S.Event("warn", "logowanie", "%s usunął(-ęła) passkey", u.Name)
		return nil, p.edit(u, func(x *store.User) {
			x.Passkeys = slices.DeleteFunc(x.Passkeys, func(k store.Passkey) bool { return k.ID == in.ID })
		})
	})
	for n, b := range p.Files {
		p.mux.HandleFunc("GET /docs/"+n, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, n, time.Time{}, bytes.NewReader(b))
		})
	}
	handle(p, "POST /api/join", "", func(w http.ResponseWriter, r *http.Request, _ *store.User, in creds) (any, error) {
		return p.join(w, r, in)
	})
	handle(p, "POST /api/node/detect", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID, Domain string }) (any, error) {
		var n store.Node
		if err := p.S.Get(store.KNode, in.ID, &n); err != nil {
			return nil, err
		}
		a, notes, err := nodes.Detect(r.Context(), n, in.Domain)
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"addr": a, "notes": notes}, nil
	})
	handle(p, "POST /api/node/addr", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct {
		ID   string
		Addr store.Addr
	}) (any, error) {
		var n store.Node
		if err := p.S.Get(store.KNode, in.ID, &n); err != nil {
			return nil, err
		}
		a, err := nodes.Clean(in.Addr)
		if err != nil {
			return nil, bad(err.Error())
		}
		p.S.Event("info", "sieć", "%s zmienił(a) adresy serwera %s", u.Name, n.Name)
		return nil, p.S.Put(store.Write{Kind: store.KAddr, Key: n.ID, Doc: a})
	})
	handle(p, "POST /api/logout", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		var ws []store.Write
		for _, c := range cookies(r) {
			ws = append(ws, store.Write{Kind: store.KSession, Key: hash(c)})
		}
		p.cookie(w, r, "", -1)
		return nil, p.S.Put(ws...)
	})
	handle(p, "GET /api/state", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		if isFriend(u) {
			return p.friendState(u)
		}
		return p.state(u)
	})
	handle(p, "GET /api/awarie", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		return map[string]string{"text": p.Rescue}, nil
	})
	handle(p, "GET /api/events", "viewer", func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) { return p.events(300) })
	handle(p, "GET /api/objects", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		return p.userObjects(u, r.URL.Query())
	})
	handle(p, "POST /api/me/password", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Old, New string }) (any, error) {
		if err := p.confirm2(u, in.Old); err != nil {
			return nil, err
		}
		var n store.User
		if err := SetPassword(&n, in.New); err != nil {
			return nil, err
		}
		if err := p.edit(u, func(x *store.User) { x.Hash, x.Salt = n.Hash, n.Salt }); err != nil {
			return nil, err
		}
		if err := p.endSessions(u.Name); err != nil {
			return nil, err
		}
		return p.start(w, r, u) // ta przeglądarka dostaje nową sesję
	})
	handle(p, "POST /api/me/fav", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Buckets []string }) (any, error) {
		if len(in.Buckets) > 1000 {
			return nil, bad("Za dużo ulubionych.")
		}
		return nil, p.S.Put(store.Write{Kind: store.KFav, Key: u.Name, Doc: in.Buckets})
	})
	handle(p, "POST /api/me/totp/start", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		return p.totpStart(u)
	})
	handle(p, "POST /api/me/totp/enable", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Code string }) (any, error) {
		return p.totpEnable(u, in.Code)
	})
	handle(p, "POST /api/me/totp/disable", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Pass string }) (any, error) {
		if err := p.confirm(u, in.Pass); err != nil {
			return nil, err
		}
		return nil, p.edit(u, func(x *store.User) { x.TOTP, x.Recovery = nil, nil })
	})
	handle(p, "POST /api/provider", "operator", func(w http.ResponseWriter, r *http.Request, u *store.User, in provIn) (any, error) {
		return p.saveProvider(r.Context(), in)
	})
	handle(p, "POST /api/provider/delete", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		return nil, p.deleteProvider(in.ID)
	})
	handle(p, "POST /api/bucket", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in bucketIn) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		return p.saveBucket(u, in)
	})
	handle(p, "POST /api/bucket/delete", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Name string }) (any, error) {
		if u.Role != "admin" && !isFriend(u) {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		if err := p.owns(u, in.Name); err != nil {
			return nil, err
		}
		return nil, p.deleteBucket(in.Name)
	})
	handle(p, "POST /api/bucket/key", store.Friend, p.bucketKey)
	handle(p, "POST /api/kit", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Pass, KitPass string }) (any, error) {
		if err := p.confirm(u, in.Pass); err != nil {
			return nil, err
		}
		ps, err := store.All[store.Provider](p.S, store.KProvider)
		if err != nil {
			return nil, err
		}
		k := Kit{Key: p.Key}
		for _, x := range ps {
			k.Providers = append(k.Providers, x)
		}
		b, err := SealKit(k, in.KitPass)
		if err != nil {
			return nil, err
		}
		p.S.Event("warn", "klucze", "%s pobrał(a) zestaw ratunkowy", u.Name)
		return b, p.S.Put(store.Write{Kind: "meta", Key: "kit", Doc: kitInfo{time.Now().UnixMilli(), len(ps)}})
	})
	handle(p, "POST /api/key", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in store.S3Key) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		if err := p.friendKey(u, &in); err != nil {
			return nil, err
		}
		if len(in.Name) > 200 || len(in.Prefix) > 1024 || len(in.Buckets) > 1000 {
			return nil, bad("Za długa nazwa, folder albo lista bucketów.")
		}
		if strings.TrimSpace(in.Name) == "" || len(in.Buckets) == 0 || !(in.Read || in.Write || in.Delete) {
			return nil, bad("Podaj nazwę, co najmniej jeden bucket i jedno uprawnienie.")
		}
		for _, b := range in.Buckets {
			if b != "*" {
				if _, err := p.E.Bucket(b); err != nil {
					return nil, bad("Nie ma bucketu " + b + ".")
				}
			}
		}
		if in.ID != "" { // zmiana uprawnień: klucz i sekret zostają te same
			var old store.S3Key
			if err := p.S.Get(store.KS3Key, in.ID, &old); err != nil {
				return nil, err
			}
			in.Owner, in.Secret, in.Friend, in.Kind = old.Owner, old.Secret, old.Friend, old.Kind
			p.S.Event("info", "dostęp", "%s zmienił(a) uprawnienia dostępu %s", u.Name, in.Name)
			if err := p.expose(u, &in); err != nil {
				return nil, err
			}
			return nil, p.S.Put(store.Write{Kind: store.KS3Key, Key: in.ID, Doc: in})
		}
		if in.Kind == "" {
			in.Kind = "s3"
		}
		if kinds[in.Kind] == "" {
			return nil, bad("Nieznany rodzaj dostępu.")
		}
		if err := p.expose(u, &in); err != nil {
			return nil, err
		}
		in.ID = "JC" + strings.ToUpper(crypt.ID()[:18])
		in.Owner = u.Name
		sec := crypt.ID() + crypt.ID()[:8]
		in.Secret = p.E.Seal(sec, s3api.SecretAAD(in.ID))
		p.S.Event("info", "dostęp", "%s utworzył(a) dostęp %s: %s", u.Name, kinds[in.Kind], in.Name)
		return map[string]string{"access_key": in.ID, "secret_key": sec}, p.S.Put(store.Write{Kind: store.KS3Key, Key: in.ID, Doc: in})
	})
	handle(p, "POST /api/key/delete", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		if err := p.ownsKey(u, in.ID); err != nil {
			return nil, err
		}
		p.S.Event("info", "dostęp", "%s usunął/usunęła dostęp %s", u.Name, in.ID)
		return nil, p.S.Put(store.Write{Kind: store.KS3Key, Key: in.ID})
	})
	handle(p, "POST /api/user", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct {
		Name, Role, Pass    string
		Disabled, ResetTOTP bool
		Grants              []store.Grant
	}) (any, error) {
		if !regexp.MustCompile(`^[a-zA-Z0-9._-]{2,32}$`).MatchString(in.Name) || levels[in.Role] == 0 {
			return nil, bad("Zła nazwa konta albo rola.")
		}
		if in.Name == u.Name && (in.Role != "admin" || in.Disabled) {
			return nil, bad("Nie możesz odebrać uprawnień własnemu kontu.")
		}
		p.accounts.Lock()
		defer p.accounts.Unlock()
		x := store.User{Name: in.Name}
		if err := p.S.Get(store.KUser, in.Name, &x); err != nil && in.Pass == "" {
			return nil, bad("Nowe konto wymaga hasła.")
		}
		if in.Role == store.Friend && !friendName.MatchString(in.Name) {
			return nil, bad("Nazwa konta znajomego: 2–20 znaków, małe litery, cyfry i myślniki. Od niej zaczną się nazwy jego bucketów.")
		}
		// Zmiana roli w miejscu przeniosłaby stare klucze i buckety pod nowe zasady.
		if x.Role != "" && x.Role != in.Role && (x.Role == store.Friend || in.Role == store.Friend) {
			return nil, bad("Konta znajomego nie da się zamienić na inne ani odwrotnie. Załóż osobne konto.")
		}
		if x.Grants = nil; in.Role == store.Friend {
			if x.Role == "" {
				if err := p.friendComes(&x); err != nil {
					return nil, err
				}
			}
			var err error
			if x.Grants, err = p.friendGrants(in.Grants); err != nil {
				return nil, err
			}
		}
		x.Role, x.Disabled = in.Role, in.Disabled
		if in.Pass != "" {
			if err := SetPassword(&x, in.Pass); err != nil {
				return nil, err
			}
		}
		if in.ResetTOTP {
			x.TOTP, x.Recovery, x.Passkeys = nil, nil, nil
		}
		if in.Name != u.Name {
			if err := p.endSessions(in.Name); err != nil {
				return nil, err
			}
		}
		return nil, p.S.Put(store.Write{Kind: store.KUser, Key: x.Name, Doc: x})
	})
	handle(p, "POST /api/user/delete", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Name string }) (any, error) {
		if in.Name == u.Name {
			return nil, bad("Nie możesz usunąć własnego konta.")
		}
		p.accounts.Lock()
		defer p.accounts.Unlock()
		ws, err := p.friendLeaves(in.Name)
		if err != nil {
			return nil, err
		}
		if ws == nil {
			if ws, err = p.dropLinks(func(l store.Link) bool { return l.Owner == in.Name }); err != nil {
				return nil, err
			}
		}
		if err := p.endSessions(in.Name); err != nil {
			return nil, err
		}
		return nil, p.S.Put(append(ws, store.Write{Kind: store.KUser, Key: in.Name})...)
	})
	handle(p, "POST /api/invite", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Addr string }) (any, error) {
		if in.Addr == "" {
			in.Addr = strings.Join(p.inviteAddrs(), ",")
		}
		if !strings.Contains(in.Addr, ":") {
			return nil, bad(noDoor)
		}
		t, err := p.C.Invite(in.Addr)
		return map[string]string{"token": t}, err
	})
	handle(p, "POST /api/node/name", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID, Name string }) (any, error) {
		return nil, p.renameNode(u, in.ID, in.Name)
	})
	handle(p, "POST /api/node/revoke", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		var n store.Node
		if in.ID == p.S.Node {
			return nil, bad("Nie możesz odłączyć node'a, na którym jesteś.")
		}
		if err := p.S.Get(store.KNode, in.ID, &n); err != nil {
			return nil, err
		}
		n.Revoked = true
		p.S.Event("warn", "sieć", "%s odłączył(a) node %s", u.Name, n.Name)
		return nil, p.S.Put(store.Write{Kind: store.KNode, Key: n.ID, Doc: n})
	})
	handle(p, "POST /api/alerts", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Type, URL string }) (any, error) {
		if in.Type == "" {
			return nil, p.S.Put(store.Write{Kind: "meta", Key: "alerts"})
		}
		x, err := url.Parse(in.URL)
		if err != nil || (x.Scheme != "https" && x.Scheme != "http") || x.Host == "" || (in.Type != "discord" && in.Type != "webhook" && in.Type != "ntfy") {
			return nil, bad("Podaj pełny adres http(s).")
		}
		if err := alert.Send(r.Context(), in.Type, in.URL, "👋 junk-cloud będzie tu pisać, gdy padnie dysk albo serwer."); err != nil {
			return nil, err
		}
		return nil, p.S.Put(store.Write{Kind: "meta", Key: "alerts", Doc: alert.Settings{Type: in.Type, URL: p.E.Seal(in.URL, alert.AAD)}})
	})
	handle(p, "POST /api/backup", "operator", func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		return nil, p.E.Backup(r.Context())
	})
}

type kitInfo struct {
	At        int64 `json:"at"`
	Providers int   `json:"providers"`
}

type provOut struct {
	store.Provider
	Secret  []byte            `json:"secret,omitempty"` // zawsze puste
	Has     []string          `json:"has_secrets"`
	Status  engine.ProvStatus `json:"status"`
	Used    []string          `json:"used_by"`
	Failure string            `json:"failure"`
}

// failure to wspólny punkt awarii: dwa dyski z tą samą wartością to pozorny mirror.
func failure(x store.Provider) string {
	if x.Domain != "" {
		return x.Domain
	}
	switch x.Type {
	case "local", "guest":
		return "node:" + x.Node
	case "ftp", "sftp", "smb":
		h := x.Params["host"]
		if y, _, err := net.SplitHostPort(h); err == nil {
			h = y
		}
		return "host:" + strings.ToLower(h)
	case "s3":
		e := x.Params["endpoint"]
		if !strings.Contains(e, "://") {
			e = "https://" + e
		}
		if u, err := url.Parse(e); err == nil {
			return "s3:" + u.Hostname()
		}
	}
	return x.Type
}

func (p *Panel) events(n int) (any, error) {
	rows, err := p.S.DB.Query(`SELECT ts,level,src,msg FROM events ORDER BY id DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type ev struct {
		TS    int64  `json:"ts"`
		Level string `json:"level"`
		Src   string `json:"src"`
		Msg   string `json:"msg"`
	}
	o := []ev{}
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.TS, &e.Level, &e.Src, &e.Msg); err != nil {
			return nil, err
		}
		o = append(o, e)
	}
	return o, rows.Err()
}

func (p *Panel) state(u *store.User) (any, error) {
	sum, e7 := p.E.Summary()
	stored, e8 := p.S.Stored()
	objs, e9 := p.S.Objects()
	ps, e1 := store.All[store.Provider](p.S, store.KProvider)
	bs, e2 := store.All[store.Bucket](p.S, store.KBucket)
	ns, e3 := store.All[store.Node](p.S, store.KNode)
	ks, e4 := store.All[store.S3Key](p.S, store.KS3Key)
	us, e5 := store.All[store.User](p.S, store.KUser)
	as, e6 := store.All[store.Addr](p.S, store.KAddr)
	if err := errors.Join(e1, e2, e3, e4, e5, e6, e7, e8, e9); err != nil {
		return nil, err
	}
	provs := []provOut{}
	for _, x := range ps {
		o := provOut{Provider: x, Status: p.E.ProvLive(x.ID), Used: []string{}, Failure: failure(x)}
		o.Status.Chunks, o.Status.Bytes = stored[x.ID].N, stored[x.ID].Bytes
		sec := map[string]string{}
		if len(x.Secret) > 0 && p.E.Unseal(x.Secret, "provider/"+x.ID, &sec) == nil {
			for k, v := range sec {
				if v != "" {
					o.Has = append(o.Has, k)
				}
			}
		}
		for _, b := range bs {
			for _, s := range b.Mirror {
				for _, id := range s {
					if id == x.ID {
						o.Used = append(o.Used, b.Name)
					}
				}
			}
		}
		provs = append(provs, o)
	}
	sort.Slice(provs, func(i, j int) bool { return provs[i].Name < provs[j].Name })
	type bOut struct {
		store.Bucket
		Key     []byte `json:"key,omitempty"`
		Objects int64  `json:"objects"`
		Bytes   int64  `json:"bytes"`
	}
	bucks := []bOut{}
	for _, b := range bs {
		bucks = append(bucks, bOut{Bucket: b, Objects: objs[b.Name].N, Bytes: objs[b.Name].Bytes})
	}
	sort.Slice(bucks, func(i, j int) bool { return bucks[i].Name < bucks[j].Name })
	st := p.C.Status()
	type nOut struct {
		store.Node
		Me     bool                   `json:"me"`
		Status cluster.PeerStatus     `json:"status"`
		Addr   store.Addr             `json:"addr"`
		URLs   map[string][]nodes.URL `json:"urls"`
	}
	nodeL := []nOut{}
	for _, n := range ns {
		o := nOut{Node: n, Me: n.ID == p.S.Node, Status: st[n.ID], Addr: as[n.ID], URLs: nodes.URLs(n, as[n.ID])}
		if o.Me {
			o.Status.Online, o.Status.Build = true, p.C.Build()
		}
		nodeL = append(nodeL, o)
	}
	sort.Slice(nodeL, func(i, j int) bool { return nodeL[i].Name < nodeL[j].Name })
	keys := []store.S3Key{}
	for _, k := range ks {
		k.Secret = nil
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
	type uOut struct {
		Name     string       `json:"name"`
		Role     string       `json:"role"`
		TOTP     bool         `json:"totp"`
		Disabled bool         `json:"disabled"`
		Passkeys []passkeyOut `json:"passkeys"`
		Grants   []grantOut   `json:"grants,omitempty"`
	}
	var upd any
	if u.Role == "admin" && p.Releases != nil {
		upd = p.updates()
	}
	users := []uOut{}
	for _, x := range us {
		if u.Role == "admin" || x.Name == u.Name {
			users = append(users, uOut{x.Name, x.Role, len(x.TOTP) > 0, x.Disabled, passkeyList(&x), p.grantsOf(&x)})
		}
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
	var kit kitInfo
	p.S.Get("meta", "kit", &kit)
	var al alert.Settings
	p.S.Get("meta", "alerts", &al)
	fav := []string{}
	p.S.Get(store.KFav, u.Name, &fav)
	ev, err := p.events(12)
	if err != nil {
		return nil, err
	}
	links, err := p.linksOf(u)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"me":      uOut{u.Name, u.Role, len(u.TOTP) > 0, false, passkeyList(u), nil},
		"summary": sum, "providers": provs, "buckets": bucks, "nodes": nodeL, "guests": p.guests(), "keys": keys, "users": users, "events": ev, "links": links, "kit": kit, "alerts": al.Type, "fav": fav, "updates": upd,
		"config": map[string]any{"cluster": p.Cfg.Cluster.Listen, "advertise": p.inviteAddrs(), "version": p.C.Version},
	}, err
}

// renameNode zmienia nazwę pokazywaną wszędzie: w panelu, API i dzienniku.
// Sieć rozpoznaje serwery po kluczu, więc niczego to nie rozłącza.
func (p *Panel) renameNode(u *store.User, id, name string) error {
	name = strings.Join(strings.Fields(name), " ")
	if n := len([]rune(name)); n == 0 || n > 40 || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return bad("Nazwa: od 1 do 40 znaków.")
	}
	ns, err := store.All[store.Node](p.S, store.KNode)
	if err != nil {
		return err
	}
	n, ok := ns[id]
	if !ok || n.Revoked {
		return store.ErrNotFound
	}
	if n.Name == name {
		return nil
	}
	for k, x := range ns {
		if k != id && !x.Revoked && (strings.EqualFold(x.Name, name) || strings.EqualFold(x.Conf, name)) {
			return bad("Inny serwer ma już taką nazwę.")
		}
	}
	// Serwer przy starcie zapisuje swój wpis; odcięty nadpisałby nową nazwę starą.
	if id != p.S.Node && !slices.Contains(p.C.Online(), id) {
		return bad("Ten serwer jest teraz niedostępny. Zmień nazwę, gdy wróci.")
	}
	old := n.Name
	if n.Conf == "" {
		n.Conf = old
	}
	n.Name = name
	if err := p.S.Put(store.Write{Kind: store.KNode, Key: id, Doc: n}); err != nil {
		return err
	}
	p.S.Event("info", "sieć", "%s zmienił(a) nazwę serwera %s na %s", u.Name, old, name)
	return nil
}

func (p *Panel) objects(q url.Values) (any, error) {
	b, pre, after := q.Get("bucket"), q.Get("prefix"), q.Get("after")
	type o struct {
		Name   string         `json:"name"`
		Dir    bool           `json:"dir,omitempty"`
		Size   int64          `json:"size"`
		MTime  int64          `json:"mtime"`
		Copies map[string]int `json:"copies,omitempty"` // provider → liczba kawałków
		Chunks int            `json:"chunks"`
	}
	out := []o{}
	more := false
	for len(out) < 200 {
		l, err := p.S.ListAfter(b, pre, after, 200)
		if err != nil {
			return nil, err
		}
		if len(l) == 0 {
			break
		}
		jump := false
		for _, x := range l {
			if len(out) >= 200 {
				more = true
				break
			}
			after = x.Key
			rest := x.Key[len(pre):]
			if i := strings.IndexByte(rest, '/'); i >= 0 {
				d := rest[:i+1]
				if len(out) == 0 || out[len(out)-1].Name != d {
					out = append(out, o{Name: d, Dir: true})
				}
				after, jump = pre+d+"\U0010FFFF", true
				break
			}
			i := o{Name: rest, Size: x.Size, MTime: x.MTime.UnixMilli(), Copies: map[string]int{}}
			rows, err := p.S.DB.Query(`SELECT p.provider,COUNT(*) FROM chunks c JOIN places p ON p.chunk=c.chunk WHERE c.vid=? GROUP BY p.provider`, x.VID)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var id string
				var n int
				rows.Scan(&id, &n)
				i.Copies[id] = n
			}
			rows.Close()
			p.S.DB.QueryRow(`SELECT COUNT(*) FROM chunks WHERE vid=?`, x.VID).Scan(&i.Chunks)
			out = append(out, i)
		}
		if !jump && len(l) < 200 {
			break
		}
	}
	if len(out) >= 200 && !more { // strona skończyła się równo z porcją z bazy
		l, err := p.S.ListAfter(b, pre, after, 1)
		if err != nil {
			return nil, err
		}
		more = len(l) > 0
	}
	return map[string]any{"items": out, "after": after, "more": more}, nil
}

type provIn struct {
	store.Provider
	Secrets map[string]string `json:"secrets"`
	Path    string            `json:"path"`
}

func (p *Panel) saveProvider(ctx context.Context, in provIn) (any, error) {
	x := in.Provider
	x.Name = strings.TrimSpace(x.Name)
	if x.Name == "" {
		return nil, bad("Podaj nazwę.")
	}
	var old store.Provider
	fresh := x.ID == ""
	if fresh {
		x.ID = crypt.ID()
	} else if err := p.S.Get(store.KProvider, x.ID, &old); err != nil {
		return nil, err
	} else if old.Type != x.Type || (old.Root != x.Root && x.Type != "local") {
		return nil, bad("Typu i folderu nie można zmienić, bo leżą tam dane. Dodaj nowego providera.")
	}
	if x.State != "" && x.State != "readonly" && x.State != "dead" {
		return nil, bad("Nieznany stan.")
	}
	all, err := store.All[store.Provider](p.S, store.KProvider)
	if err != nil {
		return nil, err
	}
	for id, o := range all {
		if id != x.ID && o.Name == x.Name {
			return nil, bad("Taka nazwa już istnieje.")
		}
	}
	sec := map[string]string{}
	if len(old.Secret) > 0 {
		if err := p.E.Unseal(old.Secret, "provider/"+x.ID, &sec); err != nil {
			return nil, err
		}
	}
	if x.Params == nil {
		x.Params = map[string]string{}
	}
	if !fresh && moved(old.Params, x.Params) {
		// Zapisane hasło nie może pójść pod nowy adres: kto może zmienić dysk,
		// nie musi mieć prawa poznać jego hasła.
		if len(sec) > 0 && !hasNew(in.Secrets) {
			return nil, bad("Zmienił się adres lub szyfrowanie połączenia. Wpisz ponownie hasło albo klucz do tego dysku.")
		}
		clear(sec)
	}
	for k, v := range in.Secrets { // puste pole = zostaw poprzednią wartość
		if v != "" {
			sec[k] = strings.TrimSpace(v)
		}
	}
	switch x.Type {
	case "bunny":
		if h := x.Params["host"]; h != "" && !strings.HasSuffix(h, ".bunnycdn.com") {
			return nil, bad("Region bunny.net to adres kończący się na .bunnycdn.com.")
		}
		// Klucz konta służy tylko do odczytania hasła strefy i nie jest zapisywany.
		if k := sec["api_key"]; k != "" {
			delete(sec, "api_key")
			c, f := context.WithTimeout(ctx, 20*time.Second)
			defer f()
			pass, host, err := provider.BunnyZone(c, k, x.Params["zone"])
			if err != nil {
				return nil, bad(err.Error())
			}
			sec["password"], x.Params["host"] = pass, host
		}
	case "sftp":
		// Pierwsze połączenie zapamiętuje klucz serwera; zmiana adresu pyta od nowa.
		if x.Params["hostkey"] == "" && x.Params["host"] == old.Params["host"] {
			x.Params["hostkey"] = old.Params["hostkey"]
		}
		if x.Params["hostkey"] == "" && (x.Node == "" || x.Node == p.S.Node) {
			c, f := context.WithTimeout(ctx, 20*time.Second)
			defer f()
			fp, err := provider.HostKey(c, x.Params["host"])
			if err != nil {
				return nil, bad("Serwer SFTP nie odpowiada: " + err.Error())
			}
			x.Params["hostkey"] = fp
		}
	}
	x.Secret = p.E.Seal(sec, "provider/"+x.ID)
	if x.Type == cluster.GuestType {
		if fresh {
			return nil, bad("Skarbiec znajomego dodaje się zaproszeniem (Serwery → Zaproś znajomego z dyskiem).")
		}
		x.Node, x.Params, x.Secret, x.Pack = old.Node, old.Params, old.Secret, old.Pack
	} else if x.Type == "local" {
		if x.Node == "" {
			x.Node = p.S.Node
		}
		if x.Node == p.S.Node {
			if err := provider.InitLocal(x.ID, x.Params["path"], x.Root); err != nil {
				return nil, err
			}
		} else if fresh || x.Params["path"] != old.Params["path"] {
			return nil, bad("Folder dodaje się w panelu serwera, na którym leży.")
		}
	} else if x.Type != "ftp" && x.Type != "sftp" && x.Type != "smb" {
		x.Node = ""
	} else if x.Node != "" && x.Node != p.S.Node && (fresh || !maps.Equal(x.Params, old.Params) || hasNew(in.Secrets)) {
		return nil, bad("Z tym dyskiem łączy się inny serwer. Zmień połączenie w jego panelu.")
	}
	if x.State == "" { // wyłączany provider może już nie odpowiadać
		c, f := context.WithTimeout(ctx, 60*time.Second)
		defer f()
		if err := p.E.TestProvider(c, x); err != nil {
			return nil, bad("Test nie przeszedł: " + err.Error())
		}
	}
	if fresh {
		p.S.Event("info", x.Name, "dodano providera (%s)", x.Type)
	}
	if err := p.S.Put(store.Write{Kind: store.KProvider, Key: x.ID, Doc: x}); err != nil {
		return nil, err
	}
	go p.E.Backup(context.WithoutCancel(ctx)) // nowe miejsce od razu dostaje kopię bazy
	return map[string]string{"id": x.ID}, nil
}

// moved: dysk ma łączyć się gdzie indziej albo słabiej sprawdzać, z kim.
// S3 nie wysyła sekretu, tylko podpis, więc zmiana jego adresu niczego nie zdradza.
func moved(old, cur map[string]string) bool {
	for _, k := range []string{"host", "tls", "insecure", "hostkey", "api", "upload", "webdav"} {
		a, b := strings.TrimPrefix(old[k], "false"), strings.TrimPrefix(cur[k], "false")
		if k == "hostkey" && b == "" {
			continue // puste pole zostawia zapamiętany odcisk
		}
		if a != b {
			return true
		}
	}
	return false
}

func hasNew(m map[string]string) bool {
	for _, v := range m {
		if v != "" {
			return true
		}
	}
	return false
}

func (p *Panel) deleteProvider(id string) error {
	bs, err := store.All[store.Bucket](p.S, store.KBucket)
	if err != nil {
		return err
	}
	for _, b := range bs {
		for _, s := range b.Mirror {
			for _, x := range s {
				if x == id {
					return bad("Najpierw usuń providera z bucketu " + b.Name + ".")
				}
			}
		}
	}
	var x store.Provider
	if err := p.S.Get(store.KProvider, id, &x); err != nil {
		return err
	}
	n, err := p.S.StoredOn(id)
	if err != nil {
		return err
	}
	if n.N > 0 && x.State != "dead" {
		return bad("Nadal są tu dane. Poczekaj, aż przeniosą się na inne dyski, albo oznacz providera jako martwego.")
	}
	p.S.Event("warn", x.Name, "usunięto providera")
	var g store.Guest
	ws := []store.Write{{Kind: store.KProvider, Key: id}}
	if x.Type == cluster.GuestType && p.S.Get(store.KGuest, x.Node, &g) == nil && !g.Revoked {
		ps, err := store.All[store.Provider](p.S, store.KProvider)
		if err != nil {
			return err
		}
		more := false // inne dyski tego komputera działają dalej
		for _, o := range ps {
			more = more || o.ID != id && o.Type == cluster.GuestType && o.Node == g.ID
		}
		if w, ok := p.C.NextDisk(g, id); ok {
			ws = append(ws, w)
		} else if !more {
			g.Revoked = true
			ws = append(ws, store.Write{Kind: store.KGuest, Key: g.ID, Doc: g})
		}
	}
	return p.S.Put(ws...)
}

type bucketIn struct {
	store.Bucket
	KeyHex string `json:"key_hex"`
	Create bool   `json:"create"`
	Plan   bool   `json:"plan"` // tylko pokaż skutki
}

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

func (p *Panel) saveBucket(u *store.User, in bucketIn) (any, error) {
	b := in.Bucket
	if !bucketName.MatchString(b.Name) {
		return nil, bad("Nazwa: 3–63 znaki, małe litery, cyfry i myślniki.")
	}
	// Przed pytaniem, czy bucket istnieje: znajomy nie pozna cudzych nazw.
	if isFriend(u) && !strings.HasPrefix(b.Name, u.BucketPrefix()) {
		return nil, bad("Nazwy Twoich bucketów zaczynają się od " + u.BucketPrefix())
	}
	var old store.Bucket
	err := p.S.Get(store.KBucket, b.Name, &old)
	exists := err == nil
	if in.Create && exists {
		return nil, bad("Taki bucket już istnieje.")
	}
	if !in.Create && !exists {
		return nil, store.ErrNotFound
	}
	if isFriend(u) {
		if exists && old.Owner != u.Name {
			return nil, store.ErrNotFound
		}
		if err := p.friendBucket(u, &b, !exists); err != nil {
			return nil, err
		}
	}
	if b.ChunkSize < 1<<20 || b.ChunkSize > 256<<20 || b.ReadAhead < 0 || b.ReadAhead > 32 || b.KeepDays < 0 || b.Quota < 0 {
		return nil, bad("Wartości poza zakresem: kawałek 1–256 MiB, wyprzedzenie 0–32.")
	}
	b.Share = slices.DeleteFunc(b.Share, func(s string) bool { return s == "ftp" }) // usługa sprzed 0.9.0
	for _, s := range b.Share {
		if s != "webdav" && s != "sftp" && s != "smb" {
			return nil, bad("Nieznana usługa.")
		}
	}
	if b.Ack != "fast" && b.Ack != "safe" && b.Ack != "all" {
		return nil, bad("Nieznany tryb zapisu.")
	}
	ps, err := store.All[store.Provider](p.S, store.KProvider)
	if err != nil {
		return nil, err
	}
	if len(b.Mirror) == 0 || len(b.Mirror) > 8 {
		return nil, bad("Wybierz dyski dla 1–8 kopii.")
	}
	seen, dom := map[string]bool{}, map[string]int{}
	for i, s := range b.Mirror {
		if len(s) == 0 {
			return nil, bad("Każda kopia musi mieć co najmniej jeden dysk.")
		}
		for _, id := range s {
			x, ok := ps[id]
			if !ok || seen[id] {
				return nil, bad("Dysk nie istnieje albo jest wybrany dwa razy.")
			}
			seen[id] = true
			if j, ok := dom[failure(x)]; ok && j != i {
				dom["!"] = 1
			} else {
				dom[failure(x)] = i
			}
		}
	}
	warn := []string{}
	if dom["!"] == 1 {
		warn = append(warn, "Co najmniej dwie kopie zależą od tego samego serwera lub dostawcy. Jego awaria zabierze obie.")
	}
	if len(b.Mirror) == 1 {
		if len(b.Mirror[0]) > 1 {
			warn = append(warn, "Suma dysków bez kopii: awaria jednego dysku zabierze pliki, które na nim leżą.")
		} else {
			warn = append(warn, "Tylko jedna kopia: awaria dysku oznacza utratę danych.")
		}
	}
	if b.Ack == "fast" {
		warn = append(warn, "Tryb szybki: plik potwierdzony, a jeszcze niewysłany, przepadnie razem z dyskiem tego serwera.")
	}
	if !b.Encrypt {
		warn = append(warn, "Bez szyfrowania dostawca może czytać treść plików.")
	}
	if exists {
		b.Encrypt, b.Key, b.Created, b.Owner = old.Encrypt, old.Key, old.Created, old.Owner
	} else {
		b.Created, b.Owner = time.Now().UnixMilli(), u.Name
		b.Key = nil
	}
	owner := u
	if b.Owner != u.Name {
		owner = &store.User{}
		p.S.Get(store.KUser, b.Owner, owner)
	}
	if err := guestRules(b, ps, owner); err != nil {
		return nil, err
	}
	if in.Plan {
		sets, err := p.S.Cover(b.Name)
		if err != nil {
			return nil, err
		}
		var copyB, rm int64
		for _, c := range sets {
			for _, s := range b.Mirror {
				if !c.On(s) {
					copyB += c.Bytes
				}
			}
			for _, id := range c.Provs {
				if !seen[id] {
					rm += c.Bytes
				}
			}
		}
		return map[string]any{"copy": copyB, "remove": rm, "warnings": warn}, nil
	}
	if !exists && b.Encrypt {
		var kit kitInfo
		if p.S.Get("meta", "kit", &kit) != nil {
			if isFriend(u) {
				return nil, httpErr{409, "Właściciel sieci musi najpierw pobrać zestaw ratunkowy. Daj mu znać."}
			}
			return nil, httpErr{409, "Najpierw pobierz zestaw ratunkowy (Dostęp → Klucze ratunkowe). Bez niego po awarii serwera szyfrowanych danych nie da się odzyskać."}
		}
		key := crypt.Random(32)
		if in.KeyHex != "" {
			if key, err = hex.DecodeString(strings.TrimSpace(in.KeyHex)); err != nil || len(key) != 32 {
				return nil, bad("Własny klucz to 64 znaki szesnastkowe (32 bajty).")
			}
		}
		b.Key = crypt.SealBox(p.Key, key, "bucket/"+b.Name)
	}
	p.S.Event("info", "bucket "+b.Name, "%s zapisał(a) ustawienia", u.Name)
	return map[string]any{"warnings": warn}, p.S.Put(store.Write{Kind: store.KBucket, Key: b.Name, Doc: b})
}

func (p *Panel) deleteBucket(n string) error {
	var c int
	if err := p.S.DB.QueryRow(`SELECT COUNT(*) FROM objects WHERE bucket=? AND tomb=0`, n).Scan(&c); err != nil {
		return err
	}
	if c > 0 {
		return bad("Bucket nie jest pusty. Najpierw usuń z niego pliki.")
	}
	// Bez tego stare linki otworzyłyby nowy bucket o tej samej nazwie.
	ws, err := p.dropLinks(func(l store.Link) bool { return l.Bucket == n })
	if err != nil {
		return err
	}
	p.S.Event("warn", "bucket "+n, "usunięto bucket")
	return p.S.Put(append(ws, store.Write{Kind: store.KBucket, Key: n})...)
}
