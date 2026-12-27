package s3api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

type guest struct {
	t       *testing.T
	base, k string
}

func (g guest) do(method, op string, q url.Values, body []byte) (int, []byte, http.Header) {
	g.t.Helper()
	if g.k != "" {
		if q == nil {
			q = url.Values{}
		}
		q.Set("t", g.k)
	}
	r, _ := http.NewRequest(method, g.base+op+"?"+q.Encode(), bytes.NewReader(body))
	p, err := http.DefaultClient.Do(r)
	if err != nil {
		g.t.Fatal(err)
	}
	defer p.Body.Close()
	b, _ := io.ReadAll(p.Body)
	return p.StatusCode, b, p.Header
}

func (g guest) want(code int, method, op string, q url.Values, body []byte) []byte {
	g.t.Helper()
	c, b, _ := g.do(method, op, q, body)
	if c != code {
		g.t.Fatalf("%s %s %v: %d zamiast %d: %.200s", method, op, q, c, code, b)
	}
	return b
}

func at(p string, kv ...string) url.Values {
	v := url.Values{"path": {p}}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func size(b []byte) string { return fmt.Sprint(len(b)) }

func TestLinks(t *testing.T) {
	h, _ := setup(t)
	srv := h.Config.Handler.(*Server)
	st := srv.E.S
	st.Put(store.Write{Kind: store.KUser, Key: "ada", Doc: store.User{Name: "ada", Role: "admin"}})
	b, _ := srv.E.Bucket("jeden")
	put := func(k, v string) {
		if _, _, err := srv.E.PutObject(context.Background(), b, k, "", nil, strings.NewReader(v), nil); err != nil {
			t.Fatal(err)
		}
	}
	put("wesele/a.txt", "stara")
	put("wesele/pod/b.txt", "b")
	put("tajne.txt", "tajne")
	put("wesele2/c.txt", "tajne")
	put("wesele/x.html", "<script>1</script>")
	open := func(l store.Link) guest {
		l.ID, l.Title, l.Owner, l.Bucket, l.Prefix = NewLinkID(), "Wesele", "ada", "jeden", "wesele/"
		if len(l.Hash) > 0 {
			l.Salt = crypt.Random(16)
			l.Hash = crypt.PassKey(string(l.Hash), l.Salt)
		}
		st.Put(store.Write{Kind: store.KLink, Key: l.ID, Doc: l})
		return guest{t, h.URL + linkAPI + "wesele-" + l.ID + "/", ""}
	}
	g := open(store.Link{View: true, Upload: true})
	if b := string(g.want(200, "GET", "list", at(""), nil)); !strings.Contains(b, "a.txt") || !strings.Contains(b, `"name":"pod","dir":true`) || strings.Contains(b, "tajne") || strings.Contains(b, "c.txt") {
		t.Fatal(b)
	}
	if b := g.want(200, "GET", "file", at("pod/b.txt"), nil); string(b) != "b" {
		t.Fatal(string(b))
	}
	for _, p := range []string{"../tajne.txt", "pod/../../tajne.txt", "..", "a\x00", "pod//b.txt", "./a.txt"} {
		g.want(400, "GET", "file", at(p), nil)
		g.want(400, "PUT", "put", at(p, "size", "1"), []byte("x"))
	}
	g.want(404, "GET", "file", at("tajne.txt"), nil)
	if _, _, hd := g.do("GET", "file", at("x.html"), nil); !strings.HasPrefix(hd.Get("Content-Disposition"), "attachment") || strings.Contains(hd.Get("Content-Type"), "html") {
		t.Fatal("HTML gościa otwiera się w naszej domenie", hd)
	}

	// Gość nigdy nie podmienia pliku.
	g.want(200, "PUT", "put", at("a.txt", "size", "4"), []byte("nowa"))
	if a, n := g.want(200, "GET", "file", at("a.txt"), nil), g.want(200, "GET", "file", at("a (2).txt"), nil); string(a) != "stara" || string(n) != "nowa" {
		t.Fatal(string(a), string(n))
	}
	g.want(400, "PUT", "put", at("zle", "size", "9"), []byte("x"))

	// Duży plik w częściach, a w trakcie ktoś zajmuje jego nazwę.
	d := crypt.Random(linkPart + 12345)
	var up struct{ ID string }
	json.Unmarshal(g.want(200, "POST", "start", at("film.mp4", "size", size(d)), nil), &up)
	g.want(200, "PUT", "part", url.Values{"id": {up.ID}, "n": {"1"}}, d[:linkPart])
	g.want(400, "POST", "finish", url.Values{"id": {up.ID}, "size": {size(d)}}, nil)
	put("wesele/film.mp4", "inny")
	g.want(200, "PUT", "part", url.Values{"id": {up.ID}, "n": {"2"}}, d[linkPart:])
	other := open(store.Link{View: true, Upload: true})
	other.want(404, "POST", "abort", url.Values{"id": {up.ID}}, nil)
	g.want(200, "POST", "finish", url.Values{"id": {up.ID}, "size": {size(d)}}, nil)
	if x := g.want(200, "GET", "file", at("film (2).mp4"), nil); !bytes.Equal(x, d) {
		t.Fatal("zły plik", len(x))
	}
	if x := g.want(200, "GET", "file", at("film.mp4"), nil); string(x) != "inny" {
		t.Fatal("podmieniony")
	}

	z := g.want(200, "GET", "zip", at(""), nil)
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil || len(zr.File) != 6 {
		t.Fatal(err, len(zr.File))
	}
	f, _ := zr.Open("film (2).mp4")
	if x, _ := io.ReadAll(f); !bytes.Equal(x, d) {
		t.Fatal("ZIP")
	}

	// Miniatura obrócona według EXIF.
	var j bytes.Buffer
	jpeg.Encode(&j, image.NewGray(image.Rect(0, 0, 1000, 500)), nil)
	ex := []byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	img := append([]byte{0xff, 0xd8, 0xff, 0xe1}, binary.BigEndian.AppendUint16(nil, uint16(len(ex)+2))...)
	img = append(append(img, ex...), j.Bytes()[2:]...)
	g.want(200, "PUT", "put", at("Jan/foto.JPG", "size", size(img)), img)
	if c, err := jpeg.DecodeConfig(bytes.NewReader(g.want(200, "GET", "thumb", at("Jan/foto.JPG"), nil))); err != nil || c.Width != 240 || c.Height != 480 {
		t.Fatal(err, c.Width, c.Height)
	}
	g.want(415, "GET", "thumb", at("a.txt"), nil)

	// Uprawnienia, limit i hasło.
	see, drop := open(store.Link{View: true}), open(store.Link{Upload: true, Max: 3})
	for _, op := range []string{"put", "part"} {
		see.want(403, "PUT", op, at("n", "size", "1"), []byte("x"))
	}
	for _, op := range []string{"start", "finish", "abort", "folder"} {
		see.want(403, "POST", op, at("n", "size", "1"), nil)
	}
	for _, op := range []string{"list", "file", "thumb", "zip"} {
		drop.want(403, "GET", op, at("a.txt"), nil)
	}
	drop.want(200, "PUT", "put", at("n", "size", "3"), []byte("abc"))
	drop.want(413, "PUT", "put", at("n", "size", "4"), []byte("abcd"))
	drop.want(413, "POST", "start", at("n", "size", "4"), nil)

	p := open(store.Link{View: true, Hash: []byte("sekret")})
	p.want(401, "GET", "list", at(""), nil)
	if x := p.want(200, "GET", "", nil, nil); strings.Contains(string(x), "view") {
		t.Fatal(string(x))
	}
	p.want(403, "POST", "open", nil, []byte(`{"Pass":"zle"}`))
	var tok struct{ Token string }
	json.Unmarshal(p.want(200, "POST", "open", nil, []byte(`{"Pass":"sekret"}`)), &tok)
	q := open(store.Link{View: true, Hash: []byte("sekret")})
	p.k, q.k = tok.Token, tok.Token
	p.want(200, "GET", "list", at(""), nil)
	q.want(401, "GET", "list", at(""), nil)

	// Wygasły, wyłączony, znajomy w cudzym buckecie, zablokowane konto.
	open(store.Link{View: true, Expires: time.Now().UnixMilli() - 1}).want(404, "GET", "list", at(""), nil)
	open(store.Link{View: true, Off: true}).want(404, "GET", "", nil, nil)
	open(store.Link{View: true, Friend: true}).want(404, "GET", "list", at(""), nil)
	guest{t, h.URL + linkAPI + "aaaaaaaaaaaa/", ""}.want(404, "GET", "", nil, nil)
	st.Put(store.Write{Kind: store.KUser, Key: "ada", Doc: store.User{Name: "ada", Role: "admin", Disabled: true}})
	g.want(404, "GET", "list", at(""), nil)
}
