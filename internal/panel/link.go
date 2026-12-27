package panel

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"junkcloud/internal/crypt"
	"junkcloud/internal/nodes"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

const maxLinks = 200 // na konto znajomego

type linkOut struct {
	store.Link
	Hash   []byte `json:"hash,omitempty"` // puste: przesłania pola z Link
	Salt   []byte `json:"salt,omitempty"`
	Locked bool   `json:"locked"`
	URL    string `json:"url"`
}

// linkBase to początek adresu linków: wspólna strona albo ten serwer.
func (p *Panel) linkBase() string {
	if p.Cfg.Panel.Site != "" {
		return p.Cfg.Panel.Site + "/s/"
	}
	var n store.Node
	var a store.Addr
	p.S.Get(store.KNode, p.S.Node, &n)
	p.S.Get(store.KAddr, p.S.Node, &a)
	if u := nodes.PublicS3(n, a); u != "" {
		return u + s3api.LinkPage
	}
	if l := nodes.URLs(n, a)["s3"]; len(l) > 0 {
		return l[0].URL + s3api.LinkPage
	}
	return s3api.LinkPage
}

func (p *Panel) linkURL(l store.Link) string {
	if l.Slug != "" {
		return p.linkBase() + l.Slug + "-" + l.ID
	}
	return p.linkBase() + l.ID
}

// linksOf: znajomy widzi swoje, operator i administrator wszystkie. Podgląd nie
// widzi żadnych, bo adres sam daje dostęp do plików.
func (p *Panel) linksOf(u *store.User) ([]linkOut, error) {
	o := []linkOut{}
	if u.Role == "viewer" {
		return o, nil
	}
	ls, err := store.All[store.Link](p.S, store.KLink)
	for _, l := range ls {
		if isFriend(u) && l.Owner != u.Name {
			continue
		}
		o = append(o, linkOut{Link: l, Locked: len(l.Hash) > 0, URL: p.linkURL(l)})
	}
	slices.SortFunc(o, func(a, b linkOut) int { return cmp.Or(cmp.Compare(b.Created, a.Created), strings.Compare(a.ID, b.ID)) })
	return o, err
}

var polish = strings.NewReplacer("ą", "a", "ć", "c", "ę", "e", "ł", "l", "ń", "n", "ó", "o", "ś", "s", "ź", "z", "ż", "z")
var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(t string) string {
	s := strings.Trim(notSlug.ReplaceAllString(polish.Replace(strings.ToLower(t)), "-"), "-")
	return strings.Trim(s[:min(len(s), 40)], "-")
}

type linkIn struct {
	ID, Title, Bucket, Prefix, Pass string
	View, Upload, NoPass, Off       bool
	Expires, Max                    int64
}

func (p *Panel) ownLink(u *store.User, id string) (l store.Link, err error) {
	if err = p.S.Get(store.KLink, id, &l); err == nil && isFriend(u) && l.Owner != u.Name {
		err = store.ErrNotFound
	}
	return l, err
}

func (p *Panel) saveLink(u *store.User, in linkIn) (any, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || len(in.Title) > 120 || !(in.View || in.Upload) || in.Max < 0 || in.Expires < 0 {
		return nil, bad("Podaj tytuł i zaznacz, co można robić przez link.")
	}
	l := store.Link{ID: s3api.NewLinkID(), Slug: slug(in.Title), Owner: u.Name, Friend: isFriend(u), Bucket: in.Bucket, Created: time.Now().UnixMilli()}
	if in.ID != "" { // adres i miejsce zostają: link mógł już pójść do ludzi
		var err error
		if l, err = p.ownLink(u, in.ID); err != nil {
			return nil, err
		}
	} else {
		if err := p.owns(u, in.Bucket); err != nil {
			return nil, err
		}
		if _, err := p.E.Bucket(in.Bucket); err != nil {
			return nil, bad("Nie ma takiego bucketu.")
		}
		if in.Prefix = strings.Trim(in.Prefix, "/"); in.Prefix != "" {
			if path.Clean(in.Prefix) != in.Prefix || strings.HasPrefix(in.Prefix, "..") || in.Prefix == "." || len(in.Prefix) > 500 {
				return nil, bad("Zły folder.")
			}
			l.Prefix = in.Prefix + "/"
		}
		ls, err := p.linksOf(u)
		if err != nil {
			return nil, err
		}
		if isFriend(u) && len(ls) >= maxLinks {
			return nil, bad("Masz już najwięcej linków, ile można. Usuń nieużywane.")
		}
	}
	l.Title, l.View, l.Upload, l.Expires, l.Max, l.Off = in.Title, in.View, in.Upload, in.Expires, in.Max, in.Off
	switch {
	case in.NoPass:
		l.Hash, l.Salt = nil, nil
	case in.Pass != "":
		if len(in.Pass) < 4 || len(in.Pass) > 200 {
			return nil, bad("Hasło do linku: co najmniej 4 znaki.")
		}
		l.Salt = crypt.Random(16)
		p.argon <- struct{}{}
		l.Hash = crypt.PassKey(in.Pass, l.Salt)
		<-p.argon
	}
	what := "zmienił(a)"
	if in.ID == "" {
		what = "utworzył(a)"
	}
	p.S.Event("info", "linki", "%s %s link „%s” do bucketu %s", u.Name, what, l.Title, l.Bucket)
	return map[string]string{"id": l.ID, "url": p.linkURL(l)}, p.S.Put(store.Write{Kind: store.KLink, Key: l.ID, Doc: l})
}

func (p *Panel) dropLinks(f func(store.Link) bool) ([]store.Write, error) {
	ls, err := store.All[store.Link](p.S, store.KLink)
	var ws []store.Write
	for id, l := range ls {
		if f(l) {
			ws = append(ws, store.Write{Kind: store.KLink, Key: id})
		}
	}
	return ws, err
}

func (p *Panel) linkRoutes() {
	handle(p, "POST /api/link", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in linkIn) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		return p.saveLink(u, in)
	})
	handle(p, "POST /api/link/delete", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		l, err := p.ownLink(u, in.ID)
		if err != nil {
			return nil, err
		}
		p.S.Event("info", "linki", "%s usunął/usunęła link „%s”", u.Name, l.Title)
		return nil, p.S.Put(store.Write{Kind: store.KLink, Key: l.ID})
	})
	handle(p, "POST /api/link/qr", store.Friend, func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ ID string }) (any, error) {
		if u.Role == "viewer" {
			return nil, httpErr{403, "Twoja rola na to nie pozwala."}
		}
		l, err := p.ownLink(u, in.ID)
		if err != nil {
			return nil, err
		}
		b, err := qrcode.Encode(p.linkURL(l), qrcode.Medium, 640)
		return map[string]string{"qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)}, err
	})
}

// kinds: rodzaje dostępu, które można utworzyć.
var kinds = map[string]string{"s3": "S3", "sftp": "SFTP", "webdav": "WebDAV", "smb": "Samba"}

// expose wystawia buckety w usłudze, do której właśnie powstał dostęp. Bez tego
// login by działał, a folder był pusty.
func (p *Panel) expose(u *store.User, k *store.S3Key) error {
	if k.Kind == "s3" || k.Kind == "" {
		return nil
	}
	var ws []store.Write
	for _, n := range k.Buckets {
		var b store.Bucket
		if n == "*" || p.S.Get(store.KBucket, n, &b) != nil || slices.Contains(b.Share, k.Kind) {
			continue
		}
		b.Share = append(slices.Clone(b.Share), k.Kind)
		ws = append(ws, store.Write{Kind: store.KBucket, Key: n, Doc: b})
	}
	if len(ws) == 0 {
		return nil
	}
	return p.S.Put(ws...)
}

// LinkPage podaje stronę linków z tego serwera: /ID to strona, a nazwa z kropką
// to jej plik.
func LinkPage() http.Handler {
	files, v := pages(nil)
	html := bytes.ReplaceAll(files["link.html"], []byte(`="/`), []byte(`="`+s3api.LinkPage))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp(""))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Robots-Tag", "noindex")
		h.Set("Cache-Control", "no-cache")
		n := strings.TrimPrefix(r.URL.Path, "/")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "GET", http.StatusMethodNotAllowed)
			return
		}
		if !strings.Contains(n, ".") {
			http.ServeContent(w, r, "link.html", time.Time{}, bytes.NewReader(html))
			return
		}
		b, ok := files[n]
		if !ok || path.Ext(n) == ".html" {
			http.NotFound(w, r)
			return
		}
		h.Set("ETag", `"`+v+`"`)
		http.ServeContent(w, r, n, time.Time{}, bytes.NewReader(b))
	})
}
