package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"junkcloud/internal/config"
	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/guard"
	"junkcloud/internal/store"
)

func newPanel(t *testing.T) (*Panel, http.Handler) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	key := crypt.Random(32)
	c, err := engine.OpenCache(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	p := &Panel{S: s, E: engine.New(s, c, key), Key: key, Cfg: &config.Config{}}
	h := p.Init()
	u := store.User{Name: "admin", Role: "admin"}
	SetPassword(&u, "dlugie-haslo-1")
	s.Put(store.Write{Kind: store.KUser, Key: "admin", Doc: u})
	return p, h
}

func post(h http.Handler, path, ip, cookie string, in any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(in)
	r := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
	r.Header.Set("X-JC", "1")
	r.RemoteAddr = ip
	if cookie != "" {
		r.Header.Set("Cookie", "jc="+cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func login(t *testing.T, h http.Handler, ip, pass string) string {
	t.Helper()
	w := post(h, "/api/login", ip, "", creds{User: "admin", Pass: pass})
	if w.Code != 200 || len(w.Result().Cookies()) == 0 {
		t.Fatal(w.Code, w.Body)
	}
	return w.Result().Cookies()[0].Value
}

func TestPasswordChangeEndsSessions(t *testing.T) {
	p, h := newPanel(t)
	a, b := login(t, h, "1.1.1.1:1", "dlugie-haslo-1"), login(t, h, "1.1.1.2:1", "dlugie-haslo-1")
	w := post(h, "/api/me/password", "1.1.1.1:1", a, map[string]string{"Old": "dlugie-haslo-1", "New": "dlugie-haslo-2"})
	if w.Code != 200 || len(w.Result().Cookies()) == 0 {
		t.Fatal(w.Body)
	}
	if w := post(h, "/api/me/fav", "1.1.1.1:1", a, map[string]any{}); w.Code != 401 {
		t.Fatal("stare ciasteczko działa po zmianie hasła", w.Code)
	}
	a = w.Result().Cookies()[0].Value // ta przeglądarka dostaje nowe
	if w := post(h, "/api/me/fav", "1.1.1.1:1", a, map[string]any{"Buckets": []string{"x"}}); w.Code != 200 {
		t.Fatal("własna sesja miała zostać", w.Body)
	}
	if w := post(h, "/api/me/fav", "1.1.1.2:1", b, map[string]any{}); w.Code != 401 {
		t.Fatal("stara sesja działa po zmianie hasła", w.Code)
	}
	// Hasło zmienione na innym serwerze przychodzi samą bazą.
	var u store.User
	p.S.Get(store.KUser, "admin", &u)
	SetPassword(&u, "dlugie-haslo-3")
	p.S.Put(store.Write{Kind: store.KUser, Key: "admin", Doc: u})
	if w := post(h, "/api/me/fav", "1.1.1.1:1", a, map[string]any{}); w.Code != 401 {
		t.Fatal("sesja przeżyła zmianę hasła na innym serwerze", w.Code)
	}
}

func TestStrangerCannotLockOwner(t *testing.T) {
	p, h := newPanel(t)
	c := login(t, h, "9.9.9.9:1", "dlugie-haslo-1")
	for range 8 {
		post(h, "/api/login", "[2001:db8::1]:1", "", creds{User: "admin", Pass: "zle"})
	}
	if w := post(h, "/api/login", "[2001:db8::ffff]:1", "", creds{User: "admin", Pass: "dlugie-haslo-1"}); w.Code != 429 {
		t.Fatal("sąsiedni adres IPv6 omija blokadę", w.Code)
	}
	for range 40 {
		p.guard.Fail("u/admin", guard.PerAccount)
	}
	if w := post(h, "/api/me/password", "9.9.9.9:1", c, map[string]string{"Old": "dlugie-haslo-1", "New": "dlugie-haslo-2"}); w.Code != 200 {
		t.Fatal("obcy zablokował zalogowanego właściciela", w.Body)
	}
	// Konto ma przerwę: nowy adres czeka, znany właścicielowi wchodzi od razu.
	in := creds{User: "admin", Pass: "dlugie-haslo-2"}
	if w := post(h, "/api/login", "8.8.8.8:1", "", in); w.Code != 429 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"wait"`) {
		t.Fatal("konto atakowane z wielu adresów nie ma przerwy", w.Code, w.Body)
	}
	login(t, h, "9.9.9.9:2", "dlugie-haslo-2")
}

// Równoległe próby nie mogą wyprzedzić licznika.
func TestParallelGuessesAreLimited(t *testing.T) {
	_, h := newPanel(t)
	var tried atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			if post(h, "/api/login", "7.7.7.7:1", "", creds{User: "admin", Pass: "zle"}).Code == 401 {
				tried.Add(1)
			}
		})
	}
	wg.Wait()
	if n := tried.Load(); n < 5 || n > 7 {
		t.Fatal("sprawdzonych haseł:", n)
	}
}

func TestMovedNeedsSecret(t *testing.T) {
	o := map[string]string{"host": "nas:22", "hostkey": "SHA256:a", "path": "/x"}
	for _, x := range []struct {
		p    map[string]string
		want bool
	}{
		{map[string]string{"host": "nas:22", "hostkey": "SHA256:a", "insecure": "false"}, false},
		{map[string]string{"host": "nas:22", "hostkey": ""}, false},
		{map[string]string{"host": "evil:22", "hostkey": "SHA256:a"}, true},
		{map[string]string{"host": "nas:22", "hostkey": "SHA256:b"}, true},
		{map[string]string{"host": "nas:22", "hostkey": "SHA256:a", "insecure": "true"}, true},
		{map[string]string{"host": "nas:22", "hostkey": "SHA256:a", "api": "https://evil"}, true},
	} {
		if moved(o, x.p) != x.want {
			t.Error(x)
		}
	}
	p, h := newPanel(t)
	c := login(t, h, "1.1.1.1:1", "dlugie-haslo-1")
	p.S.Put(store.Write{Kind: store.KProvider, Key: "d", Doc: store.Provider{ID: "d", Name: "ftp", Type: "ftp", Root: "jc", State: "readonly",
		Params: map[string]string{"host": "nas"}, Secret: p.E.Seal(map[string]string{"password": "tajne"}, "provider/d")}})
	in := map[string]any{"id": "d", "name": "ftp", "type": "ftp", "root": "jc", "state": "readonly", "params": map[string]string{"host": "evil"}}
	if w := post(h, "/api/provider", "1.1.1.1:1", c, in); w.Code != 400 || !strings.Contains(w.Body.String(), "Wpisz ponownie") {
		t.Fatal("zapisane hasło poszłoby pod nowy adres", w.Code, w.Body)
	}
}
