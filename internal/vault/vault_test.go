package vault

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

func wait(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 400 {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("nie doczekałem się: " + what)
}

func files(dir string) (o []string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			o = append(o, p)
		}
		return nil
	})
	return
}

// Cały obieg: zaproszenie, kopia u znajomego, odczyt tylko z niej, limit,
// pauza, odejście i ponowne zaproszenie.
func TestVault(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	id, _ := cluster.LoadIdentity(cluster.NewKey())
	s, err := store.Open(filepath.Join(t.TempDir(), "db"), id.ID)
	if err != nil {
		t.Fatal(err)
	}
	key := crypt.Random(32)
	cache, _ := engine.OpenCache(filepath.Join(t.TempDir(), "cache"), 64<<20)
	e := engine.New(s, cache, key)
	c := &cluster.Cluster{ID: id, S: s, E: e, Key: key, Name: "dom"}
	e.Peers, s.OnChange = c, e.Changed
	s.OnLocal = func(r []store.Rec) { c.Broadcast(r, "") }
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	s.Put(store.Write{Kind: store.KNode, Key: id.ID, Doc: store.Node{ID: id.ID, Name: "dom", Cert: id.FP, Advertise: addr}})
	c.Start(ctx, ln)
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); c.Wait(); e.Wait(); s.Close() })

	// Znajomy.
	gid, _ := cluster.LoadIdentity(cluster.NewKey())
	disk, dir := t.TempDir(), t.TempDir()
	tok, _ := c.InviteGuest(addr, "kolega", "")
	r, err := cluster.JoinGuest(ctx, gid, tok)
	if err != nil {
		t.Fatal(err)
	}
	if err := Create(dir, Settings{Name: r.Name, Provider: r.Provider, Path: disk, Quota: 2 << 30, Peers: r.Peers}); err != nil {
		t.Fatal(err)
	}
	v, err := Open(dir, gid, "test")
	if err != nil {
		t.Fatal(err)
	}
	vctx, vstop := context.WithCancel(ctx)
	vdone := make(chan struct{})
	go func() { v.Run(vctx); close(vdone) }()
	// Dysk pojawia się u właściciela sam i działa.
	wait(t, "dysk znajomego", func() bool { h := e.ProvLive(r.Provider); return h.State == "online" && h.Usage.Limit > 0 })
	var p store.Provider
	if s.Get(store.KProvider, r.Provider, &p) != nil || p.Name != "kolega" || p.Type != cluster.GuestType {
		t.Fatal(p)
	}
	if err := e.TestProvider(ctx, p); err != nil {
		t.Fatal(err)
	}

	own := t.TempDir()
	oid := crypt.ID()
	provider.InitLocal(oid, own, "")
	op := store.Provider{ID: oid, Name: "wlasny", Type: "local", Node: id.ID, Params: map[string]string{"path": own, "reserve": "1"}}
	s.Put(store.Write{Kind: store.KProvider, Key: oid, Doc: op},
		store.Write{Kind: store.KBucket, Key: "x", Doc: store.Bucket{Name: "tajny-bucket", Encrypt: true, Ack: "all", ChunkSize: 256 << 10,
			Mirror: [][]string{{oid}, {r.Provider}}, Key: crypt.SealBox(key, crypt.Random(32), "bucket/x")}})
	s.Put(store.Write{Kind: store.KBucket, Key: "x", Doc: store.Bucket{Name: "x", Encrypt: true, Ack: "all", ChunkSize: 256 << 10,
		Mirror: [][]string{{oid}, {r.Provider}}, Key: crypt.SealBox(key, crypt.Random(32), "bucket/x")}})
	wait(t, "bucket", func() bool { _, err := e.Bucket("x"); return err == nil })
	b, _ := e.Bucket("x")
	plain := bytes.Repeat([]byte("bardzo tajna treść "), 40000)
	if _, _, err := e.PutObject(ctx, b, "tajny-plik.txt", "", nil, bytes.NewReader(plain), nil); err != nil {
		t.Fatal(err)
	}
	wait(t, "komplet kopii", func() bool { return v.View().Files >= 3 })
	if err := e.Backup(ctx); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, f := range files(disk) {
		x, _ := os.ReadFile(f)
		sum += int64(len(x))
		if bytes.Contains(x, []byte("tajn")) || strings.Contains(f, "tajn") || strings.Contains(f, "/meta/") {
			t.Fatal("u znajomego widać dane, nazwę albo bazę:", f)
		}
	}
	if x := v.View(); x.Used != sum || x.In < sum || x.Name != "kolega" || len(x.Links) != 1 || x.Links[0].Since == 0 {
		t.Fatalf("statystyki: %+v, na dysku %d", x, sum)
	}

	// Własny dysk ginie: plik wraca od znajomego, a nie z cache.
	op.State = "dead"
	s.Put(store.Write{Kind: store.KProvider, Key: oid, Doc: op})
	d, err := provider.Local(r.Provider, disk, Root(r.Provider))
	if err != nil {
		t.Fatal(err)
	}
	drv := c.Driver(gid.ID, r.Provider)
	one := strings.TrimPrefix(files(disk)[0], filepath.Join(disk, Root(r.Provider))+"/")
	get := func(d provider.Driver) []byte {
		rd, err := d.Get(ctx, one, "", 10, 1000)
		if err != nil {
			t.Fatal(err)
		}
		defer rd.Close()
		x, _ := io.ReadAll(rd)
		return x
	}
	if x := get(drv); len(x) != 1000 || !bytes.Equal(x, get(d)) {
		t.Fatal("odczyt od znajomego", len(x))
	}

	// Limit, pauza i zapowiedź odejścia.
	big := func(n int64) error {
		_, err := drv.Put(ctx, "test/duzy", n, func() (io.ReadCloser, error) { return io.NopCloser(io.LimitReader(zero{}, n)), nil })
		return err
	}
	if err := v.SetQuota(r.Provider, 100); err == nil {
		t.Fatal("limit 100 bajtów")
	}
	v.change(func(s *Settings) { s.Quota = v.drives[0].used + 1000 })
	if err := big(5000); err != provider.ErrFull {
		t.Fatal("ponad limit:", err)
	}
	if err := big(900); err != nil {
		t.Fatal(err)
	}
	if err := big(400); err != nil && err != provider.ErrFull {
		t.Fatal(err)
	}
	drv.Delete(ctx, "test/duzy", "")
	if v.View().Used != sum {
		t.Fatal("licznik miejsca się rozjechał:", v.View().Used, sum)
	}
	v.SetQuota(r.Provider, 2<<30)
	v.Configure(0, true)
	if _, err := drv.Ping(ctx); err == nil {
		t.Fatal("wstrzymany odpowiada")
	}
	v.Configure(0, false)
	v.Leave(true)
	wait(t, "odejście", func() bool { s.Get(store.KProvider, r.Provider, &p); return p.State == "readonly" })
	v.Leave(false)
	wait(t, "powrót", func() bool { var q store.Provider; s.Get(store.KProvider, r.Provider, &q); return q.State == "" })

	// Restart: liczy pliki od nowa. Odłączony wraca z zaproszeniem dla niego.
	vstop()
	<-vdone
	v, _ = Open(dir, gid, "test")
	vdone = make(chan struct{})
	go func() { v.Run(ctx); close(vdone) }()
	wait(t, "restart", func() bool { x := v.View(); return x.Ready && x.Used == sum && x.Links[0].Since > 0 })
	var g store.Guest
	s.Get(store.KGuest, gid.ID, &g)
	g.Revoked = true
	s.Put(store.Write{Kind: store.KGuest, Key: g.ID, Doc: g})
	wait(t, "odłączenie", func() bool { return v.View().Links[0].Since == 0 })
	if tok, err = c.InviteGuest(addr, "", gid.ID); err != nil {
		t.Fatal(err)
	}
	if err := v.Rejoin(ctx, tok); err != nil {
		t.Fatal(err)
	}
	wait(t, "powrót po zaproszeniu", func() bool { x := v.View(); return x.Links[0].Since > 0 && x.Used == sum && x.Name == "kolega" })
	cancel()
	<-vdone
}

type zero struct{}

func (zero) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// Serwer właściciela też nie może wyjść poza swój folder u znajomego.
func TestDiskFence(t *testing.T) {
	dir, disk := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(disk, "prywatne.txt"), []byte("zdjęcia"), 0o600)
	prov := crypt.ID()
	if err := Create(dir, Settings{Provider: prov, Path: disk, Quota: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	id, _ := cluster.LoadIdentity(cluster.NewKey())
	v, err := Open(dir, id, "")
	if err != nil {
		t.Fatal(err)
	}
	v.drives[0].counted = true
	do := func(op, blob string) int {
		r := httptest.NewRequest("POST", "/p/"+prov+"/"+op+"?off=0&n=100&blob="+blob, strings.NewReader("abc"))
		w := httptest.NewRecorder()
		v.ServeHTTP(w, r)
		if strings.Contains(w.Body.String(), "zdj") || strings.Contains(w.Body.String(), disk) {
			t.Fatal("wyciek:", op, blob, w.Body)
		}
		return w.Code
	}
	for _, op := range []string{"put", "get", "delete", "list"} {
		for _, b := range []string{"", ".", "..", "../../prywatne.txt", "data/../../../prywatne.txt", "/etc/passwd", "data/..", ".junk-cloud-provider", "data/.x", "data//x", "inne/x", "data/a%00b", "data/a/b/c/d/e"} {
			if c := do(op, b); c < 400 {
				t.Fatal("przepuścił", op, b, c)
			}
		}
	}
	if c := do("put", "data/aa/x"); c != 200 {
		t.Fatal(c)
	}
	r := httptest.NewRequest("GET", "/p/"+crypt.ID()+"/ping", nil)
	w := httptest.NewRecorder()
	v.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatal("cudzy dysk", w.Code)
	}
}

// Dysk tylko do odczytu zgłasza awarię i powód, a po naprawie wraca sam.
func TestReadOnlyDisk(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root pisze mimo uprawnień")
	}
	dir, disk, prov := t.TempDir(), t.TempDir(), crypt.ID()
	if err := Create(dir, Settings{Provider: prov, Path: disk, Quota: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	id, _ := cluster.LoadIdentity(cluster.NewKey())
	v, err := Open(dir, id, "")
	if err != nil {
		t.Fatal(err)
	}
	v.drives[0].counted = true
	do := func(op string) (int, string) {
		w := httptest.NewRecorder()
		v.ServeHTTP(w, httptest.NewRequest("POST", "/p/"+prov+"/"+op+"?blob=data/aa/x", strings.NewReader("abc")))
		return w.Code, w.Body.String()
	}
	if c, b := do("ping"); c != 200 {
		t.Fatal(c, b)
	}
	root := filepath.Join(disk, Root(prov), "data")
	os.Chmod(root, 0o500)
	defer os.Chmod(root, 0o700)
	for _, op := range []string{"put", "ping", "ping"} {
		if c, b := do(op); c != 502 || !strings.Contains(b, "nie ma prawa pisać") || strings.Contains(b, disk) {
			t.Fatal(op, c, b)
		}
	}
	if !strings.Contains(v.View().Disks[0].Error, "chown") {
		t.Fatal(v.View().Disks[0].Error)
	}
	os.Chmod(root, 0o700)
	if c, b := do("ping"); c != 200 || v.View().Disks[0].Error != "" {
		t.Fatal(c, b, v.View().Disks[0].Error)
	}
	if c, b := do("put"); c != 200 || v.View().Files != 1 {
		t.Fatal(c, b)
	}
}
