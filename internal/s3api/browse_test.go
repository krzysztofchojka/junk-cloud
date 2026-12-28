package s3api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

func TestBrowse(t *testing.T) {
	h, _ := setup(t)
	srv := h.Config.Handler.(*Server)
	st := srv.E.S
	user := func(n, role string, off bool) *store.User {
		u := store.User{Name: n, Role: role, Disabled: off, Hash: []byte("h" + n)}
		st.Put(store.Write{Kind: store.KUser, Key: n, Doc: u})
		return &u
	}
	open := func(u *store.User, b string) guest { return guest{t, h.URL + BrowseAPI + b + "/", srv.Ticket(u, b)} }
	ada := user("ada", "admin", false)
	g := open(ada, "jeden")

	// Zostaw oba, zastąp, sprawdź zajęte.
	g.want(200, "PUT", "put", at("d/a.txt", "size", "1"), []byte("1"))
	g.want(200, "PUT", "put", at("d/a.txt", "size", "1"), []byte("2"))
	g.want(200, "PUT", "put", at("d/a.txt", "size", "1", "over", "1"), []byte("3"))
	if a, b := g.want(200, "GET", "file", at("d/a.txt"), nil), g.want(200, "GET", "file", at("d/a (2).txt"), nil); string(a) != "3" || string(b) != "2" {
		t.Fatal(string(a), string(b))
	}
	if x := string(g.want(200, "POST", "clash", nil, []byte(`{"Paths":["d/a.txt","d/b.txt"]}`))); x != `{"clash":["d/a.txt"]}`+"\n" {
		t.Fatal(x)
	}

	// Przepustka: cudzy bucket, podróbka, termin, rola, blokada, zmiana hasła.
	guest{t, h.URL + BrowseAPI + "dwa/", g.k}.want(401, "GET", "list", at(""), nil)
	guest{t, g.base, ""}.want(401, "GET", "list", at(""), nil)
	guest{t, g.base, g.k[:len(g.k)-1] + "x"}.want(401, "GET", "list", at(""), nil)
	guest{t, g.base, srv.ticket(ada, "jeden", time.Now().Unix()-1)}.want(401, "GET", "list", at(""), nil)
	open(user("wid", "viewer", false), "jeden").want(401, "GET", "list", at(""), nil)
	open(user("zla", "admin", true), "jeden").want(401, "GET", "list", at(""), nil)
	open(user("ola", store.Friend, false), "jeden").want(404, "GET", "list", at(""), nil)
	ada.Hash = []byte("nowe")
	st.Put(store.Write{Kind: store.KUser, Key: "ada", Doc: ada})
	g.want(401, "GET", "list", at(""), nil)
	g = open(ada, "jeden")

	// Goście linków nie dostają nowych operacji ani zastępowania.
	l := store.Link{ID: NewLinkID(), Title: "x", Owner: "ada", Bucket: "jeden", View: true, Upload: true}
	st.Put(store.Write{Kind: store.KLink, Key: l.ID, Doc: l})
	lg := guest{t, h.URL + linkAPI + l.ID + "/", ""}
	for _, op := range []string{"unzip", "clash", "delete", "measure", "remove"} {
		lg.want(405, "POST", op, at("d/a.txt"), nil)
	}
	lg.want(200, "PUT", "put", at("d/a.txt", "size", "1", "over", "1"), []byte("9"))
	if x := g.want(200, "GET", "file", at("d/a.txt"), nil); string(x) != "3" {
		t.Fatal("gość podmienił plik")
	}
}

func TestUnzip(t *testing.T) {
	h, _ := setup(t)
	srv := h.Config.Handler.(*Server)
	u := &store.User{Name: "ada", Role: "admin"}
	srv.E.S.Put(store.Write{Kind: store.KUser, Key: "ada", Doc: u})
	b, _ := srv.E.Bucket("jeden")
	g := guest{t, h.URL + BrowseAPI + "jeden/", srv.Ticket(u, "jeden")}
	put := func(k string, d []byte) {
		if _, _, err := srv.E.PutObject(context.Background(), b, k, "", nil, bytes.NewReader(d), nil); err != nil {
			t.Fatal(err)
		}
	}
	big := crypt.Random(3<<20 + 77)
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	add := func(n string, d []byte, raw bool) {
		w, err := z.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Deflate, NonUTF8: raw})
		if err != nil {
			t.Fatal(err)
		}
		w.Write(d)
	}
	add("Foto/", nil, false)
	add("Foto/a.txt", []byte("aaa"), false)
	add("Foto/duzy.bin", big, false)
	add(`Foto\win\b.txt`, []byte("b"), false)
	add("Foto/za\x88\xa5.txt", []byte("cp852"), true) // „załą” w CP852
	add("Foto/../../zly.txt", []byte("x"), false)
	add("Foto/pusty", nil, false)
	add("__MACOSX/Foto/._a.txt", []byte("x"), false)
	add("Foto/.DS_Store", []byte("x"), false)
	z.Close()
	put("p/arch.zip", buf.Bytes())
	put("p/Foto/a.txt", []byte("stare"))

	var in struct {
		V     string
		Items []struct{ N, W string }
	}
	json.Unmarshal(g.want(200, "GET", "zipinfo", at("p/arch.zip"), nil), &in)
	if len(in.Items) != 8 || in.Items[2].N != "Foto/win/b.txt" || in.Items[3].N != "Foto/załą.txt" || in.Items[4].W != "path" {
		t.Fatalf("%+v", in)
	}
	type step struct {
		Next, Files, Skipped int
		Done                 bool
		Error                string
	}
	defer func(d time.Duration) { zipTurn = d }(zipTurn)
	run := func(kv ...string) (sum step) {
		for turns := 0; !sum.Done; turns++ {
			q := at("p/arch.zip", append(kv, "v", in.V, "from", size(make([]byte, sum.Next)))...)
			var s step
			json.Unmarshal(g.want(200, "POST", "unzip", q, nil), &s)
			if s.Error != "" || !s.Done && s.Next <= sum.Next || turns > 20 {
				t.Fatalf("%+v", s)
			}
			sum = step{s.Next, sum.Files + s.Files, sum.Skipped + s.Skipped, s.Done, ""}
		}
		return
	}
	// Po jednym pliku na zapytanie; istniejący zostaje.
	zipTurn = 0
	if s := run("to", "p", "junk", "1"); s.Files != 4 || s.Skipped != 2 {
		t.Fatalf("%+v", s)
	}
	for k, v := range map[string]string{"p/Foto/a.txt": "stare", "p/Foto/duzy.bin": string(big), "p/Foto/win/b.txt": "b", "p/Foto/załą.txt": "cp852", "p/Foto/pusty": ""} {
		if x := g.want(200, "GET", "file", at(k), nil); string(x) != v {
			t.Fatal(k, len(x))
		}
	}
	zipTurn = time.Minute
	if s := run("to", "p", "junk", "1", "over", "1"); s.Files != 5 {
		t.Fatalf("%+v", s)
	}
	if x := g.want(200, "GET", "file", at("p/Foto/a.txt"), nil); string(x) != "aaa" {
		t.Fatal(string(x))
	}
	// Bez folderu głównego, do nowego folderu.
	run("to", "q", "strip", "Foto", "junk", "1")
	g.want(200, "GET", "file", at("q/win/b.txt"), nil)
	if x := string(g.want(200, "GET", "list", at("q"), nil)); strings.Contains(x, "DS_Store") || strings.Contains(x, "MACOSX") || strings.Contains(x, "zly") {
		t.Fatal(x)
	}
	g.want(409, "POST", "unzip", at("p/arch.zip", "to", "q", "v", "inna", "from", "0"), nil)
	g.want(400, "POST", "unzip", at("p/arch.zip", "to", "../x", "v", in.V, "from", "0"), nil)

	// Uszkodzone dane i cisza przerywana spacjami.
	bad := bytes.Clone(buf.Bytes())
	bad[len(bad)/2] ^= 0xff
	put("zly.zip", bad)
	put("nie.zip", []byte("to nie zip"))
	g.want(422, "GET", "zipinfo", at("nie.zip"), nil)
	in.V = ""
	json.Unmarshal(g.want(200, "GET", "zipinfo", at("zly.zip"), nil), &in)
	g.want(422, "POST", "unzip", at("zly.zip", "to", "z", "v", in.V, "from", "0"), nil)
	defer func(d time.Duration) { zipBeat = d }(zipBeat)
	zipBeat = time.Microsecond
	if x := string(g.want(200, "POST", "unzip", at("zly.zip", "to", "z2", "v", in.V, "from", "0"), nil)); x[0] != ' ' || !strings.Contains(x, "BadZip") || !json.Valid([]byte(x)) {
		t.Fatal(x)
	}
	g.want(409, "POST", "delete", at("zly.zip", "v", "x"), nil)
	g.want(200, "POST", "delete", at("zly.zip", "v", in.V), nil)
	g.want(404, "GET", "file", at("zly.zip"), nil)

	// Limit bucketu sprawdzany przed startem.
	var bk store.Bucket
	srv.E.S.Get(store.KBucket, "jeden", &bk)
	bk.Quota = 1
	srv.E.S.Put(store.Write{Kind: store.KBucket, Key: "jeden", Doc: bk})
	json.Unmarshal(g.want(200, "GET", "zipinfo", at("p/arch.zip"), nil), &in)
	g.want(403, "POST", "unzip", at("p/arch.zip", "to", "w", "v", in.V, "from", "0"), nil)
}

func TestRemove(t *testing.T) {
	h, _ := setup(t)
	srv := h.Config.Handler.(*Server)
	u := &store.User{Name: "ada", Role: "admin"}
	srv.E.S.Put(store.Write{Kind: store.KUser, Key: "ada", Doc: u})
	b, _ := srv.E.Bucket("jeden")
	g := guest{t, h.URL + BrowseAPI + "jeden/", srv.Ticket(u, "jeden")}
	for _, k := range []string{"a/1", "a/2", "a/b/3", "a/", "ab/4", "a.txt", "a.txt2", "z"} {
		if _, _, err := srv.E.PutObject(context.Background(), b, k, "", nil, strings.NewReader("xx"), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{`""`, `"/"`, `"../a"`, `"a//"`, `"/a.txt"`} {
		g.want(400, "POST", "remove", url.Values{"from": {"0"}}, []byte(`{"Paths":[`+p+`]}`))
	}
	g.want(400, "POST", "remove", url.Values{"from": {"0"}}, []byte(`{"Paths":[]}`))
	in := []byte(`{"Paths":["a/","a.txt","nie ma"]}`)
	if x := string(g.want(200, "POST", "measure", nil, in)); x != `{"bytes":8,"files":4}`+"\n" {
		t.Fatal(x)
	}
	defer func(d time.Duration) { zipTurn = d }(zipTurn)
	zipTurn = 0 // każde zapytanie robi jeden krok
	var r struct {
		Next, Files int
		Done        bool
	}
	sum := 0
	for i := 0; !r.Done; i++ {
		json.Unmarshal(g.want(200, "POST", "remove", url.Values{"from": {fmt.Sprint(r.Next)}}, in), &r)
		if sum += r.Files; i > 6 {
			t.Fatal("bez końca", r)
		}
	}
	l, err := srv.E.S.ListAfter("jeden", "", "", 100)
	if err != nil || sum != 4 || len(l) != 3 || l[0].Key != "a.txt2" || l[1].Key != "ab/4" || l[2].Key != "z" {
		t.Fatal(err, sum, l)
	}
}
