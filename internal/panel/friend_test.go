package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"junkcloud/internal/cluster"
	"junkcloud/internal/config"
	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/files"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
)

type friendRig struct {
	t *testing.T
	p *Panel
	h http.Handler
	d map[string]string // nazwa dysku → ID
}

func newFriendRig(t *testing.T) *friendRig {
	id, _ := cluster.LoadIdentity(cluster.NewKey())
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), id.ID)
	if err != nil {
		t.Fatal(err)
	}
	key := crypt.Random(32)
	c, _ := engine.OpenCache(t.TempDir(), 256<<20)
	e := engine.New(s, c, key)
	s.OnChange = e.Changed
	ctx, stop := context.WithCancel(context.Background())
	p := &Panel{S: s, E: e, Key: key, Cfg: &config.Config{}, C: &cluster.Cluster{ID: id, S: s, E: e, Key: key}}
	r := &friendRig{t, p, nil, map[string]string{}}
	p.Releases = &update.Store{Dir: t.TempDir()}
	r.h = p.Init()
	s.Put(store.Write{Kind: store.KNode, Key: id.ID, Doc: store.Node{ID: id.ID, Name: "dom", Cert: id.FP, Advertise: "10.0.0.9:7773", Svc: store.Services{S3: "10.0.0.9:7771"}}},
		store.Write{Kind: store.KAddr, Key: id.ID, Doc: store.Addr{S3: "https://a.example.com"}},
		store.Write{Kind: "meta", Key: "kit", Doc: kitInfo{1, 1}})
	for _, n := range []string{"tajny-dysk", "wspolny", "pula-a", "pula-b"} {
		x := crypt.ID()
		dir := t.TempDir()
		provider.InitLocal(x, dir, "")
		r.d[n] = x
		s.Put(store.Write{Kind: store.KProvider, Key: x, Doc: store.Provider{ID: x, Name: n, Type: "local", Node: id.ID, Params: map[string]string{"path": dir, "reserve": "1"}}})
	}
	x := crypt.ID() // skarbiec znajomego; w teście tylko wpis
	r.d["jego"] = x
	s.Put(store.Write{Kind: store.KProvider, Key: x, Doc: store.Provider{ID: x, Name: "jego", Type: cluster.GuestType, Node: strings.Repeat("a", 32), Params: map[string]string{}}})
	u := store.User{Name: "admin", Role: "admin"}
	SetPassword(&u, "dlugie-haslo-1")
	s.Put(store.Write{Kind: store.KUser, Key: "admin", Doc: u})
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); e.Wait(); s.Close() })
	return r
}

func (r *friendRig) login(u string) string {
	r.t.Helper()
	w := post(r.h, "/api/login", "1.1.1.1:1", "", creds{User: u, Pass: "dlugie-haslo-1"})
	if w.Code != 200 {
		r.t.Fatal(w.Body)
	}
	return w.Result().Cookies()[0].Value
}

func (r *friendRig) do(ck, path string, in any) (int, string) {
	w := post(r.h, path, "1.1.1.1:1", ck, in)
	return w.Code, w.Body.String()
}

func (r *friendRig) ok(ck, path string, in any) string {
	r.t.Helper()
	c, b := r.do(ck, path, in)
	if c != 200 {
		r.t.Fatal(path, c, b)
	}
	return b
}

func (r *friendRig) get(ck, path string) (int, string) {
	q := httptest.NewRequest("GET", path, nil)
	q.Header.Set("Cookie", "jc="+ck)
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, q)
	return w.Code, w.Body.String()
}

func bucketOf(name string, create bool, mirror ...[]string) map[string]any {
	return map[string]any{"name": name, "create": create, "mirror": mirror, "ack": "all", "chunk_size": 1 << 20, "keep_days": 1, "encrypt": false}
}

type grants = []store.Grant

func (r *friendRig) account(ck, name string, g grants) {
	r.t.Helper()
	r.ok(ck, "/api/user", map[string]any{"Name": name, "Role": store.Friend, "Pass": "dlugie-haslo-1", "Grants": g})
}

func TestFriendSeesOnlyOwn(t *testing.T) {
	r := newFriendRig(t)
	ad := r.login("admin")
	r.ok(ad, "/api/bucket", bucketOf("prywatne-filmy", true, []string{r.d["tajny-dysk"]}, []string{r.d["wspolny"]}))
	r.ok(ad, "/api/key", map[string]any{"name": "moj-odtwarzacz", "buckets": []string{"*"}, "read": true})
	b, _ := r.p.E.Bucket("prywatne-filmy")
	if _, _, err := r.p.E.PutObject(t.Context(), b, "wakacje.mkv", "", nil, strings.NewReader("sekret"), nil); err != nil {
		t.Fatal(err)
	}
	r.p.S.Event("info", "x", "zdarzenie-domowe")
	ks, _ := store.All[store.S3Key](r.p.S, store.KS3Key)
	var adminKey string
	for id := range ks {
		adminKey = id
	}

	r.account(ad, "jan", grants{{Provider: r.d["wspolny"], Max: 10 << 20}, {Provider: r.d["jego"], Own: true}})
	r.account(ad, "ola", grants{{Provider: r.d["wspolny"], Max: 10 << 20}})
	jan, ola := r.login("jan"), r.login("ola")

	// Cudze nie istnieje: ani przez panel, ani po nazwie, ani w komunikatach.
	for _, x := range []struct {
		path string
		in   any
	}{
		{"/api/bucket", bucketOf("prywatne-filmy", false, []string{r.d["wspolny"]})},
		{"/api/bucket", bucketOf("prywatne-filmy", true, []string{r.d["wspolny"]})},
		{"/api/bucket", bucketOf("jan-x", true, []string{r.d["tajny-dysk"]})},
		{"/api/bucket", bucketOf("jan-x", true, []string{r.d["wspolny"]}, []string{r.d["pula-a"]})},
		{"/api/bucket/delete", map[string]string{"Name": "prywatne-filmy"}},
		{"/api/bucket/key", map[string]string{"Name": "prywatne-filmy", "Pass": "dlugie-haslo-1"}},
		{"/api/key", map[string]any{"name": "x", "buckets": []string{"*"}, "read": true}},
		{"/api/key", map[string]any{"name": "x", "buckets": []string{"prywatne-filmy"}, "read": true}},
		{"/api/key/delete", map[string]string{"ID": adminKey}},
		{"/api/provider", map[string]any{"name": "x", "type": "local", "params": map[string]string{"path": "/tmp"}}},
		{"/api/provider/delete", map[string]string{"ID": r.d["pula-a"]}},
		{"/api/user", map[string]any{"Name": "jan", "Role": "admin"}},
		{"/api/user/delete", map[string]string{"Name": "ola"}},
		{"/api/kit", map[string]string{"Pass": "dlugie-haslo-1", "KitPass": "dlugie-haslo-12"}},
		{"/api/invite", map[string]string{}}, {"/api/guest/invite", map[string]string{"Name": "x"}}, {"/api/guest/revoke", map[string]string{"ID": "x"}},
		{"/api/node/revoke", map[string]string{"ID": "x"}}, {"/api/node/addr", map[string]string{}}, {"/api/node/name", map[string]string{"ID": r.p.S.Node, "Name": "x"}}, {"/api/node/detect", map[string]string{}},
		{"/api/update/check", map[string]bool{"Force": false}}, {"/api/update/start", map[string]string{"ID": r.p.S.Node}}, {"/api/alerts", map[string]string{}}, {"/api/backup", map[string]string{}},
		{"/api/dns/token", map[string]string{}}, {"/api/setup/https", map[string]string{}}, {"/api/setup/proxy", map[string]string{}}, {"/api/setup/check", map[string]string{}},
		{"/api/join", creds{User: "jan", Pass: "dlugie-haslo-1"}},
	} {
		c, b := r.do(jan, x.path, x.in)
		if c < 400 || strings.Contains(b, "już istnieje") || strings.Contains(b, "wakacje") {
			t.Fatal(x.path, x.in, c, b)
		}
	}
	for _, x := range []string{"/api/events", "/api/setup", "/api/objects?bucket=prywatne-filmy"} {
		if c, b := r.get(jan, x); c < 400 {
			t.Fatal(x, c, b)
		}
	}

	r.ok(jan, "/api/bucket", bucketOf("jan-foto", true, []string{r.d["wspolny"]}))
	r.ok(jan, "/api/bucket", bucketOf("jan-dom", true, []string{r.d["jego"]})) // własny skarbiec może być jedyną kopią
	if c, b := r.do(ola, "/api/bucket", bucketOf("ola-x", true, []string{r.d["jego"]})); c < 400 {
		t.Fatal("cudzy skarbiec", b)
	}
	if b, _ := r.p.E.Bucket("jan-foto"); !b.Encrypt || b.Owner != "jan" {
		t.Fatal(b.Bucket)
	}
	for ck, not := range map[string][]string{jan: {"ola"}, ola: {"jan", "jego"}} {
		c, st := r.get(ck, "/api/state")
		if c != 200 {
			t.Fatal(st)
		}
		for _, s := range append(not, "prywatne", "tajny-dysk", "pula-", "moj-odtwarzacz", "admin", "zdarzenie", "10.0.0.9", "/tmp", "\"path\"", "\"secret\"", "\"hash\"") {
			if strings.Contains(st, s) {
				t.Fatalf("stan zdradza %q: %s", s, st)
			}
		}
		if !strings.Contains(st, "https://a.example.com") {
			t.Fatal(st)
		}
	}
	for _, x := range []string{"/api/bucket/delete", "/api/bucket/key"} {
		if c, _ := r.do(ola, x, map[string]string{"Name": "jan-foto", "Pass": "dlugie-haslo-1"}); c < 400 {
			t.Fatal("cudzy bucket", x)
		}
	}
	r.ok(jan, "/api/bucket/key", map[string]string{"Name": "jan-foto", "Pass": "dlugie-haslo-1"})

	// Klucz znajomego: nawet ręcznie wpisana gwiazdka nie wychodzi poza jego buckety.
	var k struct {
		ID  string `json:"access_key"`
		Sec string `json:"secret_key"`
	}
	json.Unmarshal([]byte(r.ok(jan, "/api/key", map[string]any{"name": "k", "kind": "webdav", "buckets": []string{"jan-foto"}, "read": true, "write": true, "delete": true})), &k)
	var sk store.S3Key
	r.p.S.Get(store.KS3Key, k.ID, &sk)
	if !sk.Friend || sk.Owner != "jan" {
		t.Fatal(sk)
	}
	sk.Buckets = []string{"*"}
	r.p.S.Put(store.Write{Kind: store.KS3Key, Key: k.ID, Doc: sk})
	x, err := s3api.Key(r.p.E, k.ID)
	if err != nil || s3api.Allowed(x, "prywatne-filmy") || !s3api.Allowed(x, "jan-foto") || len(x.Buckets) != 2 {
		t.Fatal(x, err)
	}
	if _, err := files.Login(r.p.E, "webdav", "2.2.2.2:1", k.ID, k.Sec); err != nil {
		t.Fatal(err)
	}
	// Klucz jest do jednej usługi, a jego bucket od razu się w niej pojawia.
	if _, err := files.Login(r.p.E, "sftp", "2.2.2.2:1", k.ID, k.Sec); err == nil {
		t.Fatal("dostęp WebDAV działa w SFTP")
	}
	var jb store.Bucket
	if r.p.S.Get(store.KBucket, "jan-foto", &jb); !slices.Contains(jb.Share, "webdav") {
		t.Fatal("bucket nie został wystawiony", jb.Share)
	}
	for _, in := range []map[string]any{{"name": "z", "kind": "smb", "buckets": []string{"prywatne-filmy"}, "read": true}, {"name": "z", "kind": "ftp", "buckets": []string{"jan-foto"}, "read": true}} {
		if c, _ := r.do(jan, "/api/key", in); c < 400 {
			t.Fatal("utworzono", in)
		}
	}
	if r.p.S.Get(store.KBucket, "prywatne-filmy", &jb); slices.Contains(jb.Share, "smb") {
		t.Fatal("cudzy bucket wystawiony")
	}

	// Z prywatnych adresów znajomy zna tylko Sambę.
	var nd store.Node
	r.p.S.Get(store.KNode, r.p.S.Node, &nd)
	nd.Svc.SMB, nd.Svc.SFTP = "10.0.0.9:445", "10.0.0.9:7775"
	r.p.S.Put(store.Write{Kind: store.KNode, Key: nd.ID, Doc: nd})
	if _, b := r.get(jan, "/api/state"); !strings.Contains(b, "smb://10.0.0.9") || strings.Contains(b, "sftp://10") || strings.Contains(b, "http://10") {
		t.Fatal(b)
	}

	// Linki: tylko do własnych bucketów, a cudzych nie widać i nie da się zmienić.
	if c, _ := r.do(jan, "/api/link", map[string]any{"Title": "x", "Bucket": "prywatne-filmy", "View": true}); c < 400 {
		t.Fatal("link do cudzego bucketu")
	}
	if c, _ := r.do(jan, "/api/link", map[string]any{"Title": "x", "Bucket": "jan-foto", "Prefix": "../x", "View": true}); c < 400 {
		t.Fatal("zły folder")
	}
	var l struct{ ID, URL string }
	json.Unmarshal([]byte(r.ok(jan, "/api/link", map[string]any{"Title": "Wesele Żani & Łukasza", "Bucket": "jan-foto", "Prefix": "wesele", "View": true, "Upload": true, "Pass": "sekret"})), &l)
	if !strings.HasPrefix(l.URL, "https://a.example.com/-/s/wesele-zani-lukasza-") || !strings.HasSuffix(l.URL, l.ID) {
		t.Fatal(l)
	}
	if _, b := r.get(ola, "/api/state"); strings.Contains(b, l.ID) {
		t.Fatal("cudzy link widoczny")
	}
	if _, b := r.get(jan, "/api/state"); !strings.Contains(b, l.ID) || strings.Contains(b, `"salt"`) || strings.Contains(b, `"hash"`) {
		t.Fatal("stan linku", b)
	}
	for _, x := range []string{"/api/link/delete", "/api/link/qr", "/api/link"} {
		if c, _ := r.do(ola, x, map[string]any{"ID": l.ID, "Title": "x", "View": true}); c < 400 {
			t.Fatal("cudzy link", x)
		}
	}
	r.ok(jan, "/api/link/qr", map[string]any{"ID": l.ID})
	r.ok(jan, "/api/link", map[string]any{"ID": l.ID, "Title": "Inny", "Bucket": "prywatne-filmy", "Prefix": "", "View": true})
	var sl store.Link
	if r.p.S.Get(store.KLink, l.ID, &sl); sl.Bucket != "jan-foto" || sl.Prefix != "wesele/" || sl.Title != "Inny" || len(sl.Hash) == 0 {
		t.Fatal("zmiana linku", sl)
	}

	// Zablokowane konto to też martwe klucze, a nowe nie dziedziczy po starym.
	r.ok(ad, "/api/user", map[string]any{"Name": "jan", "Role": store.Friend, "Disabled": true, "Grants": grants{}})
	if x, _ := s3api.Key(r.p.E, k.ID); s3api.Active(x) {
		t.Fatal("klucz zablokowanego działa")
	}
	if c, _ := r.get(jan, "/api/state"); c != 401 {
		t.Fatal("sesja zablokowanego działa")
	}
	if c, b := r.do(ad, "/api/user/delete", map[string]string{"Name": "jan"}); c < 400 {
		t.Fatal("konto z bucketami usunięte", b)
	}
	if c, _ := r.do(ad, "/api/user", map[string]any{"Name": "ola", "Role": "operator"}); c < 400 {
		t.Fatal("znajomy awansował w miejscu")
	}
	if c, _ := r.do(ad, "/api/user", map[string]any{"Name": "prywatne", "Role": store.Friend, "Pass": "dlugie-haslo-1"}); c < 400 {
		t.Fatal("konto przejęłoby cudzy bucket po nazwie")
	}
}

func TestFriendLimit(t *testing.T) {
	r := newFriendRig(t)
	ad := r.login("admin")
	const mb = 1 << 20
	r.account(ad, "jan", grants{{Provider: r.d["wspolny"], Max: 5 * mb}, {Provider: r.d["pula-a"], Max: 2 * mb}, {Provider: r.d["pula-b"], Max: 4 * mb}})
	jan := r.login("jan")
	r.ok(jan, "/api/bucket", bucketOf("jan-a", true, []string{r.d["wspolny"]}))
	r.ok(jan, "/api/bucket", bucketOf("jan-b", true, []string{r.d["pula-a"], r.d["pula-b"]}))
	bk := func(n string) *engine.Bucket {
		b, err := r.p.E.Bucket(n)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	put := func(b, k string, n int) error {
		_, _, err := r.p.E.PutObject(t.Context(), bk(b), k, "", nil, bytes.NewReader(crypt.Random(n)), nil)
		return err
	}
	on := func(d string) int64 { c, _ := r.p.S.StoredOn(r.d[d]); return c.Bytes }

	// Osiem równoległych wysyłek po 1 MB na dysk z limitem 5 MB.
	var wg sync.WaitGroup
	var mu sync.Mutex
	good := 0
	for i := range 8 {
		wg.Go(func() {
			if err := put("jan-a", fmt.Sprint(i), mb-1000); err == nil {
				mu.Lock()
				good++
				mu.Unlock()
			} else if !errors.Is(err, engine.ErrLimit) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := on("wspolny"); good != 5 || n > 5*mb {
		t.Fatal("limit przekroczony:", good, n)
	}
	// Usunięcie nie zwalnia miejsca, dopóki stara wersja leży na dysku.
	for i := range 8 {
		r.p.E.DeleteObject("jan-a", fmt.Sprint(i))
	}
	if err := put("jan-a", "z", mb); !errors.Is(err, engine.ErrLimit) {
		t.Fatal("stare wersje poza limitem:", err)
	}
	if err := s3api.Quota(r.p.E, bk("jan-a"), "z", mb); err == nil {
		t.Fatal("S3 przyjmuje ponad limit")
	}
	// Usunięty bucket też nadal zajmuje dysk.
	r.ok(jan, "/api/bucket/delete", map[string]string{"Name": "jan-a"})
	r.ok(jan, "/api/bucket", bucketOf("jan-c", true, []string{r.d["wspolny"]}))
	if err := put("jan-c", "z", mb); !errors.Is(err, engine.ErrLimit) {
		t.Fatal("nowy bucket ominął limit:", err)
	}

	// Pula: żaden dysk nie przekracza swojego limitu, choć suma to 6 MB.
	if err := put("jan-b", "duzy", 7*mb); !errors.Is(err, engine.ErrLimit) {
		t.Fatal(err)
	}
	if a, b := on("pula-a"), on("pula-b"); a > 2*mb || b > 4*mb {
		t.Fatal("pula ponad limit:", a, b)
	}
	// Przerwana wysyłka zajmuje miejsce, dopóki gc jej nie sprzątnie.
	u := &store.User{}
	r.p.S.Get(store.KUser, "jan", u)
	use, _ := r.p.E.FriendUse(u)
	if use[r.d["pula-a"]]+use[r.d["pula-b"]] == 0 {
		t.Fatal("porzucone kawałki poza limitem", use)
	}

	// Cofnięcie dysku zatrzymuje zapis, a pozostałych kont limit nie dotyczy.
	r.ok(ad, "/api/user", map[string]any{"Name": "jan", "Role": store.Friend, "Grants": grants{}})
	if err := put("jan-b", "maly", 1000); !errors.Is(err, engine.ErrLimit) {
		t.Fatal("zapis bez dostępu:", err)
	}
	r.ok(ad, "/api/bucket", bucketOf("domowy", true, []string{r.d["wspolny"]}))
	if err := put("domowy", "x", 8*mb); err != nil {
		t.Fatal(err)
	}
}

// Znajomy przeciąga wysyłanie zapytania, a administrator w tym czasie zmienia
// jego konto: stara kopia konta nie może wrócić do bazy.
func TestSlowRequestCannotUndoBlock(t *testing.T) {
	r := newFriendRig(t)
	ad := r.login("admin")
	g := grants{{Provider: r.d["wspolny"], Max: 100 << 20}}
	r.account(ad, "jan", g)
	slow := func(ck, path, body string, mid func()) int {
		pr, pw := io.Pipe()
		q := httptest.NewRequest("POST", path, pr)
		q.Header.Set("X-JC", "1")
		q.Header.Set("Cookie", "jc="+ck)
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { r.h.ServeHTTP(w, q); close(done) }()
		io.WriteString(pw, body[:1])
		mid()
		io.WriteString(pw, body[1:])
		pw.Close()
		<-done
		return w.Code
	}
	pass := `{"Old":"dlugie-haslo-1","New":"dlugie-haslo-2"}`
	block := map[string]any{"Name": "jan", "Role": store.Friend, "Disabled": true, "Grants": grants{}}
	if c := slow(r.login("jan"), "/api/me/password", pass, func() { r.ok(ad, "/api/user", block) }); c != 401 {
		t.Fatal(c)
	}
	var u store.User
	if r.p.S.Get(store.KUser, "jan", &u); !u.Disabled || len(u.Grants) != 0 {
		t.Fatal("blokada cofnięta", u)
	}
	// To samo z kopią konta wczytaną tuż przed zmianą.
	r.account(ad, "jan", g)
	r.p.S.Get(store.KUser, "jan", &u)
	r.ok(ad, "/api/user", block)
	if r.p.edit(&u, func(x *store.User) { x.TOTP = nil }) == nil {
		t.Fatal("zapis starej kopii")
	}
	// Mniejszy limit zostaje, a zmiana hasła i tak się udaje.
	r.account(ad, "jan", g)
	r.p.S.Get(store.KUser, "jan", &u)
	r.ok(ad, "/api/user", map[string]any{"Name": "jan", "Role": store.Friend, "Grants": grants{{Provider: r.d["wspolny"], Max: 1 << 20}}})
	if err := r.p.edit(&u, func(x *store.User) { x.Recovery = []string{"x"} }); err != nil {
		t.Fatal(err)
	}
	if r.p.S.Get(store.KUser, "jan", &u); u.Grants[0].Max != 1<<20 || len(u.Recovery) != 1 {
		t.Fatal(u)
	}
	// Odcięty serwer mógł dostać decyzję, której tu jeszcze nie widać.
	x := strings.Repeat("b", 32)
	r.p.S.Put(store.Write{Kind: store.KNode, Key: x, Doc: store.Node{ID: x, Name: "odciety"}})
	if r.p.edit(&u, func(*store.User) {}) == nil {
		t.Fatal("znajomy zmienił konto mimo odciętego serwera")
	}
	r.p.S.Get(store.KUser, "admin", &u)
	if err := r.p.edit(&u, func(*store.User) {}); err != nil {
		t.Fatal(err)
	}
}

// Usunięcie jednego z dysków znajomego zostawia resztę, ostatniego odłącza skarbiec.
func TestDeleteGuestDisk(t *testing.T) {
	r := newFriendRig(t)
	gid, two := strings.Repeat("a", 32), crypt.ID()
	r.p.S.Put(store.Write{Kind: store.KGuest, Key: gid, Doc: store.Guest{ID: gid, Name: "jego", Provider: r.d["jego"]}},
		store.Write{Kind: store.KProvider, Key: two, Doc: store.Provider{ID: two, Name: "jego: backup", Type: cluster.GuestType, Node: gid, Params: map[string]string{}}})
	for _, x := range []struct {
		del, main string
		revoked   bool
	}{{r.d["jego"], two, false}, {two, two, true}} {
		if err := r.p.deleteProvider(x.del); err != nil {
			t.Fatal(err)
		}
		var g store.Guest
		if r.p.S.Get(store.KGuest, gid, &g); g.Provider != x.main || g.Revoked != x.revoked {
			t.Fatalf("%+v", g)
		}
	}
}
