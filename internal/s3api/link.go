package s3api

import (
	"archive/zip"
	"crypto/hmac"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/guard"
	"junkcloud/internal/store"
)

// Linki: folder bucketu otwarty w przeglądarce dla każdego, kto zna adres.
// Strona leży pod /-/s/ (i na Cloudflare pod /s/), a dane pod /-/v1/link/ID/.
// Nic tu nie używa ciasteczek, więc zgoda CORS dla wszystkich jest bezpieczna.
const (
	LinkPage = "/-/s/"
	linkAPI  = "/-/v1/link/"
	linkPart = 8 << 20
)

var (
	errLink   = &apiErr{404, "NoSuchLink", "Ten link nie istnieje, wygasł albo został wyłączony"}
	errLocked = &apiErr{401, "PasswordRequired", "Podaj hasło"}
	errPath   = &apiErr{400, "InvalidPath", "Zła nazwa pliku lub folderu"}
	errBig    = &apiErr{413, "TooLarge", "Plik jest większy, niż pozwala ten link"}
	errTaken  = &apiErr{409, "NameTaken", "Ktoś właśnie wysłał plik o tej nazwie"}
)

var linkID = regexp.MustCompile(`^[a-z0-9]{12}$`)

// NewLinkID losuje 60 bitów, bez znaków łatwych do pomylenia.
func NewLinkID() string {
	const abc = "abcdefghjkmnpqrstuvwxyz023456789"
	b := crypt.Random(12)
	for i := range b {
		b[i] = abc[b[i]%32]
	}
	return string(b)
}

// link zwraca działający link i jego bucket. Traci ważność razem z kontem
// właściciela, a link znajomego działa tylko w jego własnym buckecie.
func (s *Server) link(name string) (*store.Link, *engine.Bucket, error) {
	id := name[strings.LastIndexByte(name, '-')+1:]
	if !linkID.MatchString(id) {
		return nil, nil, errLink
	}
	l := &store.Link{}
	var u store.User
	if err := s.E.S.Get(store.KLink, id, l); errors.Is(err, store.ErrNotFound) {
		return nil, nil, errLink
	} else if err != nil {
		return nil, nil, err
	}
	b, err := s.E.Bucket(l.Bucket)
	if err != nil || s.E.S.Get(store.KUser, l.Owner, &u) != nil || u.Disabled || l.Off ||
		l.Expires > 0 && time.Now().UnixMilli() >= l.Expires ||
		(l.Friend || u.Role == store.Friend) && b.Owner != u.Name {
		return nil, nil, errLink
	}
	return l, b, nil
}

// pass to przepustka po podaniu hasła: ważna na każdym serwerze przez dobę,
// a po zmianie hasła wcale.
func (s *Server) pass(l *store.Link, exp int64) string {
	k := crypt.PassKeyless(s.Key, "junk-cloud/link")
	return strconv.FormatInt(exp, 36) + "." + hex.EncodeToString(mac(k, fmt.Sprintf("%s\n%d\n%x", l.ID, exp, l.Hash)))
}

func (s *Server) opened(l *store.Link, r *http.Request) bool {
	if len(l.Hash) == 0 {
		return true
	}
	t := r.URL.Query().Get("t")
	e, _, _ := strings.Cut(t, ".")
	exp, err := strconv.ParseInt(e, 36, 64)
	return err == nil && time.Now().Unix() < exp && hmac.Equal([]byte(t), []byte(s.pass(l, exp)))
}

func (s *Server) openLink(l *store.Link, r *http.Request) (any, error) {
	var in struct{ Pass string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		return nil, errLocked
	}
	k := "link/" + l.ID + "/" + guard.Net(guard.ClientIP(r))
	if err := s.tries.Check(k); err != nil {
		return nil, err
	}
	select { // argon2 bierze 64 MiB
	case s.argon <- struct{}{}:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	ok := subtle.ConstantTimeCompare(crypt.PassKey(in.Pass, l.Salt), l.Hash) == 1
	<-s.argon
	if !ok {
		s.tries.Fail(k, guard.PerIP)
		return nil, &apiErr{403, "WrongPassword", "Złe hasło"}
	}
	s.tries.OK(k)
	return map[string]string{"token": s.pass(l, time.Now().Add(24*time.Hour).Unix())}, nil
}

// inLink sprawdza ścieżkę podaną przez gościa. dir: folder, "" to początek.
func inLink(p string, dir bool) (string, error) {
	p = strings.Trim(p, "/")
	if p == "" && dir {
		return "", nil
	}
	if p == "" || len(p) > 900 || !utf8.ValidString(p) || strings.ContainsFunc(p, unicode.IsControl) {
		return "", errPath
	}
	for x := range strings.SplitSeq(p, "/") {
		if x == "" || x == "." || x == ".." || len(x) > 255 {
			return "", errPath
		}
	}
	if dir {
		p += "/"
	}
	return p, nil
}

func (s *Server) links(w http.ResponseWriter, r *http.Request) {
	cors(w)
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex")
	h.Set("Referrer-Policy", "no-referrer")
	if r.Method == http.MethodOptions {
		w.WriteHeader(204)
		return
	}
	out, err := s.linkOp(w, r)
	if err == nil {
		if out != nil {
			h.Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(out)
		}
		return
	}
	if r.Context().Err() != nil {
		return
	}
	a := s.asErr(w, err)
	if a.Status >= 500 {
		log.Printf("link: %s %s: %v", r.Method, path.Base(r.URL.Path), err)
	}
	for _, k := range []string{"Content-Length", "Content-Range", "ETag", "Last-Modified", "Content-Disposition"} {
		h.Del(k)
	}
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(a.Status)
	json.NewEncoder(w).Encode(map[string]string{"code": a.Code, "error": a.Msg})
}

func (s *Server) linkOp(w http.ResponseWriter, r *http.Request) (any, error) {
	if !safe(r) {
		return nil, &apiErr{403, "InsecureTransport", "Pliki przesyłamy tylko przez HTTPS"}
	}
	if x, ok := strings.CutPrefix(r.URL.Path, BrowseAPI); ok {
		name, op, _ := strings.Cut(x, "/")
		l, b, err := s.browser(name, r)
		if err != nil {
			return nil, err
		}
		return s.folderOp(w, r, l, b, op, true)
	}
	name, op, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, linkAPI), "/")
	l, b, err := s.link(name)
	if err != nil {
		return nil, err
	}
	return s.folderOp(w, r, l, b, op, false)
}

// folderOp wykonuje operację na plikach linku albo, gdy panel, całego bucketu.
func (s *Server) folderOp(w http.ResponseWriter, r *http.Request, l *store.Link, b *engine.Bucket, op string, panel bool) (any, error) {
	want := map[string]string{"": "GET", "list": "GET", "file": "GET", "thumb": "GET", "zip": "GET",
		"open": "POST", "folder": "POST", "start": "POST", "finish": "POST", "abort": "POST", "put": "PUT", "part": "PUT"}[op]
	if panel {
		if x := map[string]string{"zipinfo": "GET", "unzip": "POST", "clash": "POST", "delete": "POST", "measure": "POST", "remove": "POST"}[op]; x != "" {
			want = x
		} else if op == "" || op == "open" {
			want = ""
		}
	}
	if want == "" || r.Method != want && !(want == "GET" && r.Method == http.MethodHead) {
		return nil, &apiErr{405, "MethodNotAllowed", "Nie ma takiej operacji"}
	}
	if op == "open" {
		return s.openLink(l, r)
	}
	ok := s.opened(l, r)
	if op == "" { // przed hasłem tylko tytuł
		o := map[string]any{"title": l.Title, "locked": !ok}
		if ok {
			o["view"], o["upload"], o["max"], o["part"] = l.View, l.Upload, l.Max, linkPart
		}
		return o, nil
	}
	if !ok {
		return nil, errLocked
	}
	switch op {
	case "list", "file", "thumb", "zip":
		if !l.View {
			return nil, errDenied
		}
	default:
		if !l.Upload {
			return nil, errDenied
		}
	}
	q := &req{w: w, r: r, q: r.URL.Query(), bucket: b, key: &store.S3Key{ID: "link/" + l.ID, Read: true, Write: true, Prefix: l.Prefix}, sig: &sigInfo{payload: "UNSIGNED-PAYLOAD"}}
	switch op {
	case "zipinfo", "unzip", "clash", "delete", "measure", "remove":
		return s.browseOp(q, op)
	case "list":
		return s.linkList(q)
	case "file":
		p, err := inLink(q.q.Get("path"), false)
		if err != nil {
			return nil, err
		}
		q.obj = l.Prefix + p
		return nil, s.linkFile(q)
	case "thumb":
		p, err := inLink(q.q.Get("path"), false)
		if err != nil {
			return nil, err
		}
		return nil, s.thumb(w, r, b, l.Prefix+p)
	case "zip":
		return nil, s.linkZip(q, l)
	}
	return s.linkUpload(q, l, op, panel && q.q.Get("over") != "")
}

// types: przeglądarka ma dostać typ z rozszerzenia, bo SFTP, Samba i część
// programów S3 go nie podają. Lista jest własna, żeby nie zależała od systemu.
var types = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif", ".heic": "image/heic", ".heif": "image/heif", ".bmp": "image/bmp",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm", ".mkv": "video/x-matroska",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav", ".flac": "audio/flac",
	".pdf": "application/pdf", ".txt": "text/plain; charset=utf-8", ".md": "text/plain; charset=utf-8", ".log": "text/plain; charset=utf-8", ".csv": "text/plain; charset=utf-8", ".json": "application/json", ".zip": "application/zip",
}

func ctype(name string) string {
	if t := types[strings.ToLower(path.Ext(name))]; t != "" {
		return t
	}
	return "application/octet-stream"
}

func attachment(name string) string {
	// mime sam przechodzi na filename*=utf-8'' przy polskich znakach.
	if d := mime.FormatMediaType("attachment", map[string]string{"filename": name}); d != "" {
		return d
	}
	return "attachment"
}

func (s *Server) linkFile(q *req) error {
	name := path.Base(q.obj)
	t := ctype(name)
	o := url.Values{"response-content-type": {t}, "response-cache-control": {"private, no-cache"}, "response-content-disposition": {"inline"}}
	if q.q.Get("dl") != "" || t == "application/octet-stream" || !inert(t) {
		o.Set("response-content-disposition", attachment(name))
	}
	q.q = o
	return s.get(q)
}

type linkItem struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir,omitempty"`
	Size  int64  `json:"size,omitempty"`
	MTime int64  `json:"mtime,omitempty"`
	V     string `json:"v,omitempty"` // zmienia się razem z treścią
}

const linkPageSize = 500

func (s *Server) linkList(q *req) (any, error) {
	dir, err := inLink(q.q.Get("path"), true)
	if err != nil {
		return nil, err
	}
	if q.bucket.AskPeers {
		s.E.Peers.Refresh(q.r.Context())
	}
	pre := q.key.Prefix + dir
	items, next := []linkItem{}, ""
	after := q.q.Get("after")
	if after != "" && !strings.HasPrefix(after, pre) {
		return nil, errPath
	}
scan:
	for {
		page, err := s.E.S.ListAfter(q.bucket.Name, pre, after, linkPageSize+1)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, x := range page {
			if len(items) == linkPageSize {
				next = after
				break scan
			}
			after = x.Key
			rest := x.Key[len(pre):]
			if d, _, sub := strings.Cut(rest, "/"); sub {
				if d != "" {
					items = append(items, linkItem{Name: d, Dir: true})
				}
				after = before(store.PrefixEnd(pre + d + "/")) // pomiń resztę folderu
				continue scan
			}
			if rest != "" {
				items = append(items, linkItem{rest, false, x.Size, x.MTime.UnixMilli(), x.VID[:12]})
			}
		}
	}
	return map[string]any{"items": items, "next": next}, nil
}

// linkZip wysyła cały folder jednym strumieniem, bez kompresji: zdjęcia i filmy
// i tak już są skompresowane.
func (s *Server) linkZip(q *req, l *store.Link) error {
	dir, err := inLink(q.q.Get("path"), true)
	if err != nil {
		return err
	}
	free, err := s.zipSlot()
	if err != nil {
		return err
	}
	defer free()
	name := l.Title
	if dir != "" {
		name = path.Base(dir)
	}
	pre, after := l.Prefix+dir, ""
	page, err := s.E.S.ListAfter(q.bucket.Name, pre, after, 500)
	if err != nil {
		return err
	}
	if len(page) == 0 {
		return errNoKey
	}
	q.w.Header().Set("Content-Type", "application/zip")
	q.w.Header().Set("Content-Disposition", attachment(strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, name)+".zip"))
	if q.r.Method == http.MethodHead {
		return nil
	}
	z := zip.NewWriter(q.w)
	fail := func(err error) {
		if q.r.Context().Err() == nil {
			log.Printf("link: przerwany ZIP: %v", err)
		}
		panic(http.ErrAbortHandler) // ucięte archiwum ma być widoczne jako błąd
	}
	for len(page) > 0 {
		for _, x := range page {
			after = x.Key
			rel := x.Key[len(pre):]
			if p, err := inLink(rel, false); err != nil || p != rel || strings.Contains(rel, `\`) {
				continue // znacznik folderu albo nazwa, której nie da się bezpiecznie rozpakować
			}
			var v store.Version
			if err := s.E.S.Get(store.KVersion, x.VID, &v); errors.Is(err, store.ErrNotFound) {
				continue // skasowany w trakcie
			} else if err != nil {
				fail(err)
			}
			f, err := z.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Store, Modified: x.MTime})
			if err != nil {
				fail(err)
			}
			if v.Size == 0 {
				continue
			}
			rd, err := s.E.Open(q.bucket, &v, 0, v.Size)
			if err != nil {
				fail(err)
			}
			_, err = io.Copy(f, rd)
			rd.Close()
			if err != nil {
				fail(err)
			}
		}
		if page, err = s.E.S.ListAfter(q.bucket.Name, pre, after, 500); err != nil {
			fail(err)
		}
	}
	if err := z.Close(); err != nil {
		fail(err)
	}
	return nil
}

// free znajduje wolną nazwę: gość nigdy nie zastąpi istniejącego pliku.
func (s *Server) free(q *req, key string, over bool) (string, error) {
	if over {
		return key, nil
	}
	ext := path.Ext(key)
	if ext == path.Base(key) {
		ext = ""
	}
	base := strings.TrimSuffix(key, ext)
	for i := 1; i < 1000; i++ {
		k := key
		if i > 1 {
			k = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		_, _, err := s.E.Head(q.r.Context(), q.bucket, k)
		if errors.Is(err, store.ErrNotFound) {
			return k, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errTaken
}

// clean podstawia własne nagłówki: gość nie ustala typu, metadanych ani warunków.
// over: właściciel w panelu kazał zastąpić istniejący plik.
func clean(q *req, key string, over bool) {
	q.obj = key
	r := q.r.Clone(q.r.Context())
	r.Header = http.Header{"If-None-Match": {"*"}, "Content-Type": {ctype(key)}}
	if over {
		r.Header.Del("If-None-Match")
	}
	q.r = r
}

type sink struct{ h http.Header }

func (s sink) Header() http.Header         { return s.h }
func (s sink) Write(b []byte) (int, error) { return len(b), nil }
func (s sink) WriteHeader(int)             {}

func taken(err error) bool {
	var a *apiErr
	return errors.As(err, &a) && a.Status == 412
}

func (s *Server) linkUpload(q *req, l *store.Link, op string, over bool) (any, error) {
	limit := l.Max
	if limit <= 0 {
		limit = math.MaxInt64
	}
	switch op {
	case "put", "start", "folder":
		p, err := inLink(q.q.Get("path"), false)
		if err != nil {
			return nil, err
		}
		size, err := strconv.ParseInt(q.q.Get("size"), 10, 64)
		if op != "folder" && (err != nil || size < 0) {
			return nil, &apiErr{400, "InvalidArgument", "size"}
		}
		if size > limit {
			return nil, errBig
		}
		if op == "folder" {
			q.r.Body = http.NoBody
			q.r.ContentLength = 0
			clean(q, l.Prefix+p+"/", false)
			if err := s.put(q); err != nil && !taken(err) {
				return nil, err
			}
			return map[string]string{"name": p}, nil
		}
		key, err := s.free(q, l.Prefix+p, over)
		if err != nil {
			return nil, err
		}
		if op == "put" {
			if q.r.ContentLength != size || size > 2*linkPart {
				return nil, &apiErr{400, "InvalidArgument", "Zła wielkość; większe pliki wyślij w częściach"}
			}
			clean(q, key, over)
			if err := s.put(q); taken(err) {
				return nil, errTaken
			} else if err != nil {
				return nil, err
			}
			return map[string]string{"name": strings.TrimPrefix(key, l.Prefix)}, nil
		}
		if size > linkPart*10000 {
			return nil, errBig
		}
		if err := Quota(s.E, q.bucket, key, size); err != nil {
			return nil, err
		}
		id, err := s.begin(q.bucket, key, q.key.ID, ctype(key), nil)
		return map[string]string{"id": id}, err
	}
	// Część, koniec i porzucenie: tylko wysyłka zaczęta tym samym linkiem.
	id := q.q.Get("id")
	var doc []byte
	if err := s.E.S.DB.QueryRow(`SELECT key,doc FROM uploads WHERE id=? AND bucket=?`, id, q.bucket.Name).Scan(&q.obj, &doc); err != nil {
		return nil, errNoUpload
	}
	var u upDoc
	if json.Unmarshal(doc, &u) != nil || u.Key != q.key.ID {
		return nil, errNoUpload
	}
	q.q = url.Values{"uploadId": {id}, "partNumber": {q.q.Get("n")}}
	if op == "abort" {
		return map[string]bool{"ok": true}, s.Abort(id)
	}
	ps, err := s.parts(id)
	if err != nil {
		return nil, err
	}
	var sum int64
	for _, p := range ps {
		if strconv.Itoa(p.num) != q.q.Get("partNumber") {
			sum += p.size
		}
	}
	if op == "part" {
		if q.r.ContentLength < 1 || q.r.ContentLength > linkPart || sum+q.r.ContentLength > limit {
			return nil, errBig
		}
		clean(q, q.obj, over)
		return map[string]bool{"ok": true}, s.putPart(q, "")
	}
	if want, err := strconv.ParseInt(q.r.URL.Query().Get("size"), 10, 64); err != nil || want != sum || len(ps) == 0 {
		return nil, &apiErr{400, "InvalidPart", "Brakuje części pliku"}
	}
	type part struct {
		PartNumber int
		ETag       string
	}
	var in struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}
	for _, p := range ps {
		in.Part = append(in.Part, part{p.num, p.etag})
	}
	body, err := xml.Marshal(in)
	if err != nil {
		return nil, err
	}
	for range 5 {
		key, err := s.free(q, q.obj, over)
		if err != nil {
			return nil, err
		}
		if key != q.obj { // w czasie wysyłania ktoś zajął nazwę
			if err := s.moveUpload(id, key); err != nil {
				return nil, err
			}
		}
		clean(q, key, over)
		q.w, q.r.Body = sink{http.Header{}}, io.NopCloser(strings.NewReader(string(body)))
		if err = s.complete(q); err == nil {
			return map[string]string{"name": strings.TrimPrefix(key, l.Prefix)}, nil
		} else if !taken(err) {
			return nil, err
		}
	}
	return nil, errTaken
}
