package s3api

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/guard"
	"junkcloud/internal/nodes"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

type apiErr struct {
	Status    int
	Code, Msg string
}

func (e *apiErr) Error() string { return e.Code + ": " + e.Msg }

var (
	errDenied   = &apiErr{403, "AccessDenied", "Klucz nie ma tego uprawnienia"}
	errNoBucket = &apiErr{404, "NoSuchBucket", "Nie ma takiego bucketu"}
	errNoKey    = &apiErr{404, "NoSuchKey", "Nie ma takiego obiektu"}
	errNoUpload = &apiErr{404, "NoSuchUpload", "Nie ma takiego uploadu"}
	errImpl     = &apiErr{501, "NotImplemented", "Tej operacji junk-cloud nie obsługuje"}
	errRoom     = &apiErr{403, "QuotaExceeded", "Limit miejsca na udostępnionym dysku jest wyczerpany"}
	errQuota    = &apiErr{403, "QuotaExceeded", "Limit bucketu wyczerpany"}
	errMethod   = &apiErr{405, "MethodNotAllowed", "Buckety tworzy się w panelu"}
)

type Server struct {
	E *engine.Engine
	// Site i Panel: wspólna strona panelu i panel tego serwera pod /-/panel/.
	// Puste, gdy administrator nie włączył ich w ustawieniach.
	Site  string
	Panel http.Handler
	// Tunnel przyjmuje połączenia innych serwerów (cluster.TunnelPath).
	Tunnel func(w http.ResponseWriter, r *http.Request, ip string)
	// DAV to WebDAV pod nodes.DAVPath, żeby z internetu wystarczył port 443.
	DAV http.Handler
	// Linki do plików: strona, klucz klastra do przepustek i folder miniatur.
	Page http.Handler
	Key  []byte
	Dir  string

	tries *guard.Guard
	argon chan struct{}
	zips  chan struct{}
	pics  *semaphore.Weighted
}

// New przygotowuje bramkę; dir to folder na miniatury.
func New(e *engine.Engine, key []byte, dir string) *Server {
	return &Server{E: e, Key: key, Dir: dir, tries: guard.New(), argon: make(chan struct{}, 2), zips: make(chan struct{}, 4), pics: semaphore.NewWeighted(2)}
}

type req struct {
	w      http.ResponseWriter
	r      *http.Request
	q      url.Values
	key    *store.S3Key
	sig    *sigInfo
	bucket *engine.Bucket
	obj    string
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := crypt.ID()[:16]
	w.Header().Set("Server", "junk-cloud")
	w.Header().Set("X-Amz-Request-Id", id)
	if s.Tunnel != nil && r.URL.Path == "/-/cluster" {
		s.Tunnel(w, r, guard.ClientIP(r))
		return
	}
	if s.Panel != nil && s.panel(w, r) {
		return
	}
	if s.Key != nil && (strings.HasPrefix(r.URL.Path, linkAPI) || strings.HasPrefix(r.URL.Path, BrowseAPI)) {
		s.links(w, r)
		return
	}
	if s.Page != nil && strings.HasPrefix(r.URL.Path, LinkPage) {
		http.StripPrefix(strings.TrimSuffix(LinkPage, "/"), s.Page).ServeHTTP(w, r)
		return
	}
	if s.DAV != nil && (r.URL.Path == nodes.DAVPath || strings.HasPrefix(r.URL.Path, nodes.DAVPath+"/")) {
		if !safe(r) { // hasło idzie w każdym zapytaniu
			http.Error(w, "WebDAV działa tu tylko przez HTTPS", http.StatusForbidden)
			return
		}
		s.DAV.ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/-/") {
		s.Extra("s3", w, r)
		return
	}
	cors(w)
	if r.Method == http.MethodOptions { // przeglądarka pyta o zgodę przed zapytaniem
		w.WriteHeader(204)
		return
	}
	err := engine.ErrPart // także lista bucketów byłaby niepełna
	if s.E.S.Full() {
		err = s.serve(w, r)
	}
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	a := s.asErr(w, err)
	if a.Status >= 500 && err != engine.ErrPart {
		log.Printf("s3 %s %s %s: %v", id, r.Method, r.URL.Path, err)
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(a.Status)
	if r.Method != http.MethodHead {
		writeXML(w, struct {
			XMLName                            xml.Name `xml:"Error"`
			Code, Message, Resource, RequestId string
		}{Code: a.Code, Message: a.Msg, Resource: r.URL.Path, RequestId: id})
	}
}

// asErr zamienia błąd silnika na odpowiedź dla klienta.
func (s *Server) asErr(w http.ResponseWriter, err error) *apiErr {
	var a *apiErr
	var wait guard.Wait
	switch {
	case errors.As(err, &a):
	case errors.As(err, &wait):
		a = &apiErr{429, "SlowDown", wait.Error()}
		w.Header().Set("Retry-After", strconv.Itoa(wait.Seconds()))
	case errors.Is(err, engine.ErrLimit):
		a = errRoom
	case errors.Is(err, store.ErrNotFound):
		a = errNoKey
	case errors.Is(err, engine.ErrCopies):
		a = &apiErr{503, "ServiceUnavailable", "Dysk tego bucketu nie przyjmuje teraz zapisu. Powód widać w panelu, w zakładce Dyski"}
		w.Header().Set("Retry-After", "30")
	case errors.Is(err, engine.ErrPart):
		a = &apiErr{503, "ServiceUnavailable", "Ten serwer pobiera jeszcze listę plików z sieci, użyj innego"}
		w.Header().Set("Retry-After", "60")
	case errors.Is(err, engine.ErrBusy), errors.Is(err, provider.ErrOffline), errors.Is(err, context.DeadlineExceeded):
		a = &apiErr{503, "SlowDown", "Dyski nie nadążają albo są niedostępne, spróbuj za chwilę"}
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, io.ErrUnexpectedEOF):
		a = &apiErr{400, "IncompleteBody", "Połączenie przerwane przed końcem danych"}
	default:
		a = &apiErr{500, "InternalError", "Błąd wewnętrzny, szczegóły w logu (" + w.Header().Get("X-Amz-Request-Id") + ")"}
	}
	return a
}

func writeXML(w io.Writer, v any) error {
	io.WriteString(w, xml.Header)
	return xml.NewEncoder(w).Encode(v)
}

func (s *Server) xml(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/xml")
	return writeXML(w, v)
}

func SecretAAD(id string) string { return "s3key/" + id }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) error {
	if _, _, basic := r.BasicAuth(); basic {
		return errNoAuth
	}
	k, sig, err := s.login(r)
	if err != nil {
		return err
	}
	q := &req{w: w, r: r, q: r.URL.Query(), key: k, sig: sig}
	bn, obj, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q.obj = obj
	if bn == "" {
		if r.Method != http.MethodGet {
			return errImpl
		}
		return s.listBuckets(q)
	}
	if !Allowed(k, bn) {
		return errDenied
	}
	b, err := s.E.Bucket(bn)
	if err != nil {
		if r.Method == http.MethodPut && obj == "" {
			return errMethod
		}
		return errNoBucket
	}
	q.bucket = b
	if obj == "" {
		return s.bucketOp(q)
	}
	if len(obj) > 1024 {
		return &apiErr{400, "KeyTooLongError", "Nazwa jest za długa"}
	}
	if !strings.HasPrefix(obj, k.Prefix) {
		return errDenied
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		ct, m := headers(r.Header)
		n := len(ct)
		for k, v := range m {
			n += len(k) + len(v)
		}
		if n > 8<<10 { // leżą w bazie na każdym serwerze
			return &apiErr{400, "MetadataTooLarge", "Metadane pliku mogą mieć najwyżej 8 KB"}
		}
	}
	return s.objectOp(q)
}

// Active: klucz nie wygasł i nie jest wstrzymany.
func Active(k *store.S3Key) bool {
	return !k.Off && (k.Expires == 0 || time.Now().UnixMilli() < k.Expires)
}

// Key czyta klucz razem z ograniczeniami jego właściciela. Klucz znajomego
// działa tylko w jego własnych bucketach, cokolwiek jest w nim wpisane, i traci
// ważność razem z kontem.
func Key(e *engine.Engine, id string) (*store.S3Key, error) {
	k := &store.S3Key{}
	if err := e.S.Get(store.KS3Key, id, k); err != nil {
		return nil, err
	}
	var u store.User
	if err := e.S.Get(store.KUser, k.Owner, &u); errors.Is(err, store.ErrNotFound) {
		if k.Friend {
			k.Off = true
		}
		return k, nil
	} else if err != nil {
		return nil, err
	}
	if k.Friend = k.Friend || u.Role == store.Friend; !k.Friend {
		return k, nil
	}
	k.Off = k.Off || u.Disabled
	var own []string
	for _, b := range e.Buckets() {
		if b.Owner == u.Name && Allowed(k, b.Name) {
			own = append(own, b.Name)
		}
	}
	k.Buckets = own
	return k, nil
}

func Allowed(k *store.S3Key, b string) bool {
	return contains(k.Buckets, "*") || contains(k.Buckets, b)
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func (s *Server) listBuckets(q *req) error {
	type bk struct{ Name, CreationDate string }
	var o struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
		Owner   struct{ ID, DisplayName string }
		Buckets struct{ Bucket []bk }
	}
	o.Owner.ID, o.Owner.DisplayName = q.key.Owner, q.key.Owner
	for _, b := range s.E.Buckets() {
		if Allowed(q.key, b.Name) {
			o.Buckets.Bucket = append(o.Buckets.Bucket, bk{b.Name, iso(time.UnixMilli(b.Created))})
		}
	}
	sort.Slice(o.Buckets.Bucket, func(i, j int) bool { return o.Buckets.Bucket[i].Name < o.Buckets.Bucket[j].Name })
	return s.xml(q.w, o)
}

func (s *Server) bucketOp(q *req) error {
	switch q.r.Method {
	case http.MethodHead:
		return nil
	case http.MethodPut:
		return &apiErr{409, "BucketAlreadyOwnedByYou", "Bucket już istnieje"}
	case http.MethodDelete:
		return errMethod
	case http.MethodPost:
		if q.q.Has("delete") {
			return s.deleteMany(q)
		}
		return errImpl
	case http.MethodGet:
	default:
		return errImpl
	}
	if q.q.Has("location") {
		return s.xml(q.w, struct {
			XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
		}{})
	}
	if q.q.Has("versioning") {
		return s.xml(q.w, struct {
			XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ VersioningConfiguration"`
		}{})
	}
	if q.q.Has("uploads") {
		return s.listUploads(q)
	}
	for _, x := range []string{"acl", "policy", "lifecycle", "cors", "encryption", "tagging", "object-lock", "versions", "website", "notification", "replication"} {
		if q.q.Has(x) {
			return errImpl
		}
	}
	return s.list(q)
}

type content struct {
	Key, LastModified, ETag string
	Size                    int64
	StorageClass            string
}

func (s *Server) list(q *req) error {
	if !q.key.Read {
		return errDenied
	}
	v2 := q.q.Get("list-type") == "2"
	prefix, delim := q.q.Get("prefix"), q.q.Get("delimiter")
	if !strings.HasPrefix(prefix, q.key.Prefix) {
		return errDenied
	}
	limit := 1000
	if m := q.q.Get("max-keys"); m != "" {
		n, err := strconv.Atoi(m)
		if err != nil || n < 0 {
			return &apiErr{400, "InvalidArgument", "max-keys"}
		}
		limit = min(n, 1000)
	}
	after := q.q.Get("marker")
	if v2 {
		after = q.q.Get("start-after")
		if t := q.q.Get("continuation-token"); t != "" {
			b, err := base64.RawURLEncoding.DecodeString(t)
			if err != nil {
				return &apiErr{400, "InvalidArgument", "continuation-token"}
			}
			after = string(b)
		}
	}
	enc := func(x string) string { return x }
	if q.q.Get("encoding-type") == "url" {
		enc = func(x string) string { return escape(x, false) }
	}
	if q.bucket.AskPeers {
		s.E.Peers.Refresh(q.r.Context())
	}
	type cp struct{ Prefix string }
	var o struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
		Name, Prefix          string
		Marker                *string `xml:",omitempty"`
		NextMarker            string  `xml:",omitempty"`
		StartAfter            string  `xml:",omitempty"`
		ContinuationToken     string  `xml:",omitempty"`
		NextContinuationToken string  `xml:",omitempty"`
		KeyCount              *int    `xml:",omitempty"`
		MaxKeys               int
		Delimiter             string `xml:",omitempty"`
		EncodingType          string `xml:",omitempty"`
		IsTruncated           bool
		Contents              []content
		CommonPrefixes        []cp
	}
	o.Name, o.Prefix, o.MaxKeys, o.Delimiter, o.EncodingType = q.bucket.Name, enc(prefix), limit, enc(delim), q.q.Get("encoding-type")
	n, last := 0, after
	// Po znaczniku będącym wspólnym prefiksem trzeba pominąć całą jego zawartość.
	if delim != "" && strings.HasPrefix(after, prefix) && strings.HasSuffix(after, delim) && len(after) > len(prefix) {
		after = store.PrefixEnd(after)
		after = before(after)
	}
scan:
	for limit > 0 {
		page, err := s.E.S.ListAfter(q.bucket.Name, prefix, after, 1001)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			break
		}
		for _, x := range page {
			if n >= limit {
				o.IsTruncated = true
				break scan
			}
			after = x.Key
			if delim != "" {
				if i := strings.Index(x.Key[len(prefix):], delim); i >= 0 {
					p := x.Key[:len(prefix)+i+len(delim)]
					o.CommonPrefixes = append(o.CommonPrefixes, cp{enc(p)})
					n++
					last = p
					after = before(store.PrefixEnd(p))
					continue scan // przeskocz resztę "folderu" jednym zapytaniem
				}
			}
			o.Contents = append(o.Contents, content{enc(x.Key), iso(x.MTime), `"` + x.ETag + `"`, x.Size, "STANDARD"})
			n++
			last = x.Key
		}
	}
	if v2 {
		o.KeyCount = &n
		o.StartAfter, o.ContinuationToken = enc(q.q.Get("start-after")), q.q.Get("continuation-token")
		if o.IsTruncated {
			o.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(last))
		}
	} else {
		m := enc(q.q.Get("marker"))
		o.Marker = &m
		if o.IsTruncated {
			o.NextMarker = enc(last)
		}
	}
	return s.xml(q.w, o)
}

// before zwraca ciąg tuż przed end, żeby warunek "klucz > after" objął end.
func before(end string) string {
	if end == "" {
		return "\U0010FFFF"
	}
	b := []byte(end)
	b[len(b)-1]--
	return string(b) + "\U0010FFFF\U0010FFFF"
}

var metaName = regexp.MustCompile(`(?i)^x-amz-meta-`)

func headers(h http.Header) (string, map[string]string) {
	m := map[string]string{}
	for k, v := range h {
		l := strings.ToLower(k)
		if metaName.MatchString(l) || l == "cache-control" || l == "content-disposition" || l == "content-encoding" || l == "content-language" || l == "expires" {
			x := strings.Join(v, ",")
			if l == "content-encoding" {
				x = strings.Trim(strings.ReplaceAll(strings.ReplaceAll(x, "aws-chunked", ""), " ", ""), ",")
				if x == "" {
					continue
				}
			}
			m[l] = x
		}
	}
	return h.Get("Content-Type"), m
}

func (s *Server) objectOp(q *req) error {
	r := q.r
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !q.key.Read {
			return errDenied
		}
		if q.q.Has("uploadId") {
			return s.listParts(q)
		}
		for _, x := range []string{"acl", "tagging", "retention", "legal-hold", "attributes", "torrent"} {
			if q.q.Has(x) {
				return errImpl
			}
		}
		return s.get(q)
	case http.MethodPut:
		if !q.key.Write {
			return errDenied
		}
		if q.q.Has("acl") || q.q.Has("tagging") || q.q.Has("retention") {
			return errImpl
		}
		src := r.Header.Get("X-Amz-Copy-Source")
		if q.q.Has("partNumber") {
			return s.putPart(q, src)
		}
		if src != "" {
			return s.copy(q, src)
		}
		return s.put(q)
	case http.MethodPost:
		if !q.key.Write {
			return errDenied
		}
		if q.q.Has("uploads") {
			return s.startUpload(q)
		}
		if q.q.Has("uploadId") {
			return s.complete(q)
		}
		return errImpl
	case http.MethodDelete:
		if q.q.Has("uploadId") {
			if !q.key.Write {
				return errDenied
			}
			return s.abort(q)
		}
		if !q.key.Delete {
			return errDenied
		}
		if err := s.E.DeleteObject(q.bucket.Name, q.obj); err != nil {
			return err
		}
		q.w.WriteHeader(204)
		return nil
	}
	return errImpl
}

func etagIn(list, etag string) bool {
	for _, x := range strings.Split(list, ",") {
		x = strings.Trim(strings.TrimPrefix(strings.TrimSpace(x), "W/"), `"`)
		if x == "*" || x == etag {
			return true
		}
	}
	return false
}

func (s *Server) get(q *req) error {
	vid, v, err := s.E.Head(q.r.Context(), q.bucket, q.obj)
	if err != nil {
		return err
	}
	_ = vid
	h := q.w.Header()
	h.Set("ETag", `"`+v.ETag+`"`)
	mt := store.HLCTime(v.MTime)
	h.Set("Last-Modified", mt.UTC().Format(http.TimeFormat))
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Type", "binary/octet-stream")
	if v.CType != "" {
		h.Set("Content-Type", v.CType)
	}
	for k, x := range v.Meta {
		h.Set(k, x)
	}
	rh := q.r.Header
	if x := rh.Get("If-Match"); x != "" && !etagIn(x, v.ETag) {
		return &apiErr{412, "PreconditionFailed", "If-Match"}
	}
	if x := rh.Get("If-None-Match"); x != "" {
		if etagIn(x, v.ETag) {
			q.w.WriteHeader(304)
			return nil
		}
	} else if t, err := http.ParseTime(rh.Get("If-Modified-Since")); err == nil && !mt.Truncate(time.Second).After(t) {
		q.w.WriteHeader(304)
		return nil
	}
	if t, err := http.ParseTime(rh.Get("If-Unmodified-Since")); err == nil && mt.Truncate(time.Second).After(t) {
		return &apiErr{412, "PreconditionFailed", "If-Unmodified-Since"}
	}
	for k, x := range map[string]string{"response-content-type": "Content-Type", "response-content-disposition": "Content-Disposition", "response-cache-control": "Cache-Control"} {
		if y := q.q.Get(k); y != "" {
			h.Set(x, y)
		}
	}
	// Strona HTML wrzucona do bucketu nie może działać z prawami tej domeny:
	// panel i passkeye bywają pod sąsiednią.
	h.Set("X-Content-Type-Options", "nosniff")
	if !inert(h.Get("Content-Type")) {
		h.Set("Content-Security-Policy", "sandbox")
	}
	off, n, partial, ok := parseRange(rh.Get("Range"), v.Size)
	if !ok {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", v.Size))
		return &apiErr{416, "InvalidRange", "Zakres poza plikiem"}
	}
	h.Set("Content-Length", strconv.FormatInt(n, 10))
	code := 200
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+n-1, v.Size))
		code = 206
	}
	if q.r.Method == http.MethodHead || n == 0 {
		q.w.WriteHeader(code)
		return nil
	}
	rd, err := s.E.Open(q.bucket, v, off, n)
	if err != nil {
		return err
	}
	defer rd.Close()
	// Pierwszy bufor przed nagłówkiem: niedostępny plik da czytelny błąd, nie ucięcie.
	buf := make([]byte, 128<<10)
	m, err := io.ReadAtLeast(rd, buf, 1)
	if err != nil {
		h.Del("Content-Length")
		h.Del("Content-Range")
		h.Del("ETag")
		return fmt.Errorf("%w (%w)", provider.ErrOffline, err)
	}
	go s.E.PrefetchNext(q.bucket, q.obj)
	q.w.WriteHeader(code)
	if _, err := q.w.Write(buf[:m]); err != nil {
		return nil
	}
	if _, err := io.CopyBuffer(struct{ io.Writer }{q.w}, rd, buf); err != nil && q.r.Context().Err() == nil {
		log.Printf("s3: przerwany odczyt %s/%s: %v", q.bucket.Name, q.obj, err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

// inert: typy, w których przeglądarka na pewno nie uruchomi skryptu. Lista
// wyjątków, a nie zakazów, bo dokumentem bywa też np. text/xsl albo nagłówek
// z dwoma typami. PDF w piaskownicy by się nie otworzył.
func inert(ct string) bool {
	t, _, err := mime.ParseMediaType(ct)
	if err != nil || strings.Contains(ct, ",") {
		return false
	}
	kind, _, _ := strings.Cut(t, "/")
	switch {
	case t == "image/svg+xml" || strings.Contains(t, "xml") || strings.Contains(t, "html"):
		return false
	case kind == "image" || kind == "video" || kind == "audio" || kind == "font":
		return true
	}
	switch t {
	case "text/plain", "application/pdf", "application/octet-stream", "binary/octet-stream", "application/json", "application/zip":
		return true
	}
	return false
}

func parseRange(h string, size int64) (off, n int64, partial, ok bool) {
	x, is := strings.CutPrefix(h, "bytes=")
	if !is || strings.Contains(x, ",") {
		return 0, size, false, true
	}
	a, b, is := strings.Cut(x, "-")
	if !is {
		return 0, size, false, true
	}
	if a == "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			return 0, size, false, true
		}
		if n <= 0 || size == 0 {
			return 0, 0, false, false
		}
		n = min(n, size)
		return size - n, n, true, true
	}
	off, err := strconv.ParseInt(a, 10, 64)
	if err != nil {
		return 0, size, false, true
	}
	end := size - 1
	if b != "" {
		e, err := strconv.ParseInt(b, 10, 64)
		if err != nil || e < off {
			return 0, size, false, true
		}
		end = min(end, e)
	}
	if off >= size {
		return 0, 0, false, false
	}
	return off, end - off + 1, true, true
}

// Quota sprawdza, czy zmieści się add bajtów zapisanych pod key. Zastępowany
// plik się nie liczy, a części trwających wysyłek tak.
func Quota(e *engine.Engine, b *engine.Bucket, key string, add int64) error {
	if room, err := e.FriendRoom(b); err != nil {
		return err
	} else if room <= 0 || room < add {
		return errRoom
	}
	if b.Quota <= 0 {
		return nil
	}
	var n int64
	if err := e.S.DB.QueryRow(`SELECT COALESCE((SELECT bytes FROM tally WHERE kind='obj' AND a=?1 AND b=''),0)-
		COALESCE((SELECT size FROM objects WHERE bucket=?1 AND key=?2 AND tomb=0),0)+
		(SELECT COALESCE(SUM(p.size),0) FROM uploads u JOIN parts p ON p.upload=u.id WHERE u.bucket=?1)`, b.Name, key).Scan(&n); err != nil {
		return err
	}
	if n >= b.Quota || n+max(0, add) > b.Quota {
		return errQuota
	}
	return nil
}

func (s *Server) precond(q *req) error {
	inm, im := q.r.Header.Get("If-None-Match"), q.r.Header.Get("If-Match")
	if inm == "" && im == "" {
		return nil
	}
	_, v, err := s.E.Head(q.r.Context(), q.bucket, q.obj)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil {
		return match(inm, im, false, "")
	}
	return match(inm, im, true, v.ETag)
}

func match(inm, im string, exists bool, etag string) error {
	if (inm != "" && exists && etagIn(inm, etag)) || (im != "" && (!exists || !etagIn(im, etag))) {
		return &apiErr{412, "PreconditionFailed", "Warunek zapisu niespełniony"}
	}
	return nil
}

// cond powtarza warunek w transakcji zapisu, więc na jednym serwerze dwa
// równoczesne zapisy nie przejdą oba. Inny serwer może jeszcze o pliku nie wiedzieć.
func cond(q *req) func(*sql.Tx) error {
	inm, im := q.r.Header.Get("If-None-Match"), q.r.Header.Get("If-Match")
	if inm == "" && im == "" {
		return nil
	}
	return func(t *sql.Tx) error {
		var etag string
		err := t.QueryRow(`SELECT etag FROM objects WHERE bucket=? AND key=? AND tomb=0`, q.bucket.Name, q.obj).Scan(&etag)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		return match(inm, im, err == nil, etag)
	}
}

func (s *Server) check(q *req) func(*engine.Written) error {
	return func(w *engine.Written) error {
		want := q.r.Header.Get("X-Amz-Decoded-Content-Length")
		if want == "" && q.r.ContentLength >= 0 {
			want = strconv.FormatInt(q.r.ContentLength, 10)
		}
		if want != "" && want != strconv.FormatInt(w.Size, 10) {
			return io.ErrUnexpectedEOF
		}
		if m := q.r.Header.Get("Content-Md5"); m != "" && m != base64.StdEncoding.EncodeToString(w.MD5) {
			return &apiErr{400, "BadDigest", "Suma MD5 się nie zgadza"}
		}
		return nil
	}
}

func bodySize(r *http.Request) int64 {
	if n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err == nil {
		return n
	}
	return r.ContentLength
}

func (s *Server) put(q *req) error {
	if err := errors.Join(s.precond(q), Quota(s.E, q.bucket, q.obj, bodySize(q.r))); err != nil {
		return err
	}
	body, ae := q.sig.body(q.r)
	if ae != nil {
		return ae
	}
	ct, meta := headers(q.r.Header)
	_, v, err := s.E.PutObjectIf(engine.WithSize(q.r.Context(), bodySize(q.r)), q.bucket, q.obj, ct, meta, body, s.check(q), cond(q))
	if err != nil {
		return err
	}
	q.w.Header().Set("ETag", `"`+v.ETag+`"`)
	return nil
}

func (s *Server) source(q *req, src string) (*engine.Bucket, *store.Version, error) {
	src, _, _ = strings.Cut(src, "?versionId=")
	src, err := url.PathUnescape(src)
	if err != nil {
		return nil, nil, &apiErr{400, "InvalidArgument", "x-amz-copy-source"}
	}
	bn, k, _ := strings.Cut(strings.TrimPrefix(src, "/"), "/")
	if !q.key.Read || !Allowed(q.key, bn) || !strings.HasPrefix(k, q.key.Prefix) {
		return nil, nil, errDenied
	}
	b, err := s.E.Bucket(bn)
	if err != nil {
		return nil, nil, errNoBucket
	}
	_, v, err := s.E.Head(q.r.Context(), b, k)
	return b, v, err
}

func (s *Server) copy(q *req, src string) error {
	b, v, err := s.source(q, src)
	if err != nil {
		return err
	}
	if err := Quota(s.E, q.bucket, q.obj, v.Size); err != nil {
		return err
	}
	n := *v
	n.Key = q.obj
	if q.r.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
		n.CType, n.Meta = headers(q.r.Header)
	}
	if b.Name == q.bucket.Name { // te same kawałki i klucz: kopia bez przesyłania danych
		if _, err := s.E.Commit(&n, nil); err != nil {
			return err
		}
		s.E.Confirm(q.r.Context(), b)
	} else {
		rd, err := s.E.Open(b, v, 0, v.Size)
		if err != nil {
			return err
		}
		defer rd.Close()
		_, nv, err := s.E.PutObject(engine.WithSize(q.r.Context(), v.Size), q.bucket, q.obj, n.CType, n.Meta, rd, nil)
		if err != nil {
			return err
		}
		n = *nv
	}
	return s.xml(q.w, struct {
		XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
		LastModified, ETag string
	}{LastModified: iso(store.HLCTime(n.MTime)), ETag: `"` + n.ETag + `"`})
}

func (s *Server) deleteMany(q *req) error {
	if !q.key.Delete {
		return errDenied
	}
	body, ae := q.sig.body(q.r)
	if ae != nil {
		return ae
	}
	var in struct {
		Quiet  bool
		Object []struct{ Key string }
	}
	if err := xml.NewDecoder(io.LimitReader(body, 4<<20)).Decode(&in); err != nil || len(in.Object) > 1000 {
		return &apiErr{400, "MalformedXML", "Zła lista obiektów"}
	}
	type e struct{ Key, Code, Message string }
	type d struct{ Key string }
	var o struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
		Deleted []d
		Error   []e
	}
	for _, x := range in.Object {
		if !strings.HasPrefix(x.Key, q.key.Prefix) {
			o.Error = append(o.Error, e{x.Key, "AccessDenied", errDenied.Msg})
		} else if err := s.E.DeleteObject(q.bucket.Name, x.Key); err != nil {
			o.Error = append(o.Error, e{x.Key, "InternalError", "Błąd wewnętrzny"})
		} else if !in.Quiet {
			o.Deleted = append(o.Deleted, d{x.Key})
		}
	}
	return s.xml(q.w, o)
}

// ---- multipart: stan trwającego uploadu żyje na node, który go zaczął ----

type upDoc struct {
	CType string            `json:"ct"`
	Meta  map[string]string `json:"meta"`
	DEK   []byte            `json:"dek"`
	Key   string            `json:"key_id"`
}

type partDoc struct {
	Chunks []store.Chunk `json:"c"`
}

func (s *Server) startUpload(q *req) error {
	if err := Quota(s.E, q.bucket, q.obj, 0); err != nil {
		return err
	}
	ct, meta := headers(q.r.Header)
	id, err := s.begin(q.bucket, q.obj, q.key.ID, ct, meta)
	if err != nil {
		return err
	}
	return s.xml(q.w, struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
		Bucket, Key, UploadId string
	}{Bucket: q.bucket.Name, Key: q.obj, UploadId: id})
}

func (s *Server) begin(b *engine.Bucket, key, by, ct string, meta map[string]string) (string, error) {
	_, wrapped := s.E.NewDEK(b)
	d, _ := json.Marshal(upDoc{ct, meta, wrapped, by})
	id := crypt.ID()
	return id, s.E.S.Tx(func(t *sql.Tx) error {
		_, err := t.Exec(`INSERT INTO uploads VALUES(?,?,?,?,?)`, id, b.Name, key, time.Now().UnixMilli(), d)
		return err
	})
}

func (s *Server) moveUpload(id, key string) error {
	return s.E.S.Tx(func(t *sql.Tx) error {
		_, err := t.Exec(`UPDATE uploads SET key=? WHERE id=?`, key, id)
		return err
	})
}

func (s *Server) upload(q *req) (string, *upDoc, error) {
	id := q.q.Get("uploadId")
	var b []byte
	err := s.E.S.DB.QueryRow(`SELECT doc FROM uploads WHERE id=? AND bucket=? AND key=?`, id, q.bucket.Name, q.obj).Scan(&b)
	if err == sql.ErrNoRows {
		return "", nil, errNoUpload
	}
	if err != nil {
		return "", nil, err
	}
	d := &upDoc{}
	return id, d, json.Unmarshal(b, d)
}

func (s *Server) putPart(q *req, src string) error {
	id, u, err := s.upload(q)
	if err != nil {
		return err
	}
	num, err := strconv.Atoi(q.q.Get("partNumber"))
	if err != nil || num < 1 || num > 10000 {
		return &apiErr{400, "InvalidArgument", "partNumber"}
	}
	dek, err := q.bucket.OpenDEK(u.DEK)
	if err != nil {
		return err
	}
	var body io.Reader
	if src != "" {
		b, v, err := s.source(q, src)
		if err != nil {
			return err
		}
		off, n, _, ok := parseRange(q.r.Header.Get("X-Amz-Copy-Source-Range"), v.Size)
		if !ok {
			return &apiErr{416, "InvalidRange", "x-amz-copy-source-range"}
		}
		rd, err := s.E.Open(b, v, off, n)
		if err != nil {
			return err
		}
		defer rd.Close()
		if err := Quota(s.E, q.bucket, q.obj, n); err != nil {
			return err
		}
		body = rd
	} else {
		if err := Quota(s.E, q.bucket, q.obj, bodySize(q.r)); err != nil {
			return err
		}
		var ae *apiErr
		if body, ae = q.sig.body(q.r); ae != nil {
			return ae
		}
	}
	w, err := s.E.Write(q.r.Context(), q.bucket, id, dek, body)
	if err != nil {
		return err
	}
	defer s.E.Release(w.Chunks)
	if src == "" {
		if err := s.check(q)(w); err != nil {
			s.E.Discard(w.Chunks)
			return err
		}
	}
	if err := s.E.WaitAck(q.r.Context(), w); err != nil {
		s.E.Discard(w.Chunks)
		return err
	}
	etag := hex.EncodeToString(w.MD5)
	b, _ := json.Marshal(partDoc{w.Chunks})
	if err := s.E.S.Tx(func(t *sql.Tx) error {
		_, err := t.Exec(`INSERT OR REPLACE INTO parts VALUES(?,?,?,?,?)`, id, num, w.Size, etag, b)
		return err
	}); err != nil {
		return err
	}
	if src != "" {
		return s.xml(q.w, struct {
			XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
			LastModified, ETag string
		}{LastModified: iso(time.Now()), ETag: `"` + etag + `"`})
	}
	q.w.Header().Set("ETag", `"`+etag+`"`)
	return nil
}

type part struct {
	num  int
	size int64
	etag string
	doc  partDoc
}

func (s *Server) parts(id string) ([]part, error) {
	rows, err := s.E.S.DB.Query(`SELECT num,size,etag,doc FROM parts WHERE upload=? ORDER BY num`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var o []part
	for rows.Next() {
		var p part
		var b []byte
		if err := rows.Scan(&p.num, &p.size, &p.etag, &b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &p.doc); err != nil {
			return nil, err
		}
		o = append(o, p)
	}
	return o, rows.Err()
}

func drop(id string) func(*sql.Tx) error {
	return func(t *sql.Tx) error {
		if _, err := t.Exec(`DELETE FROM parts WHERE upload=?`, id); err != nil {
			return err
		}
		r, err := t.Exec(`DELETE FROM uploads WHERE id=?`, id)
		if err == nil {
			if n, _ := r.RowsAffected(); n == 0 {
				return errNoUpload // równoległe zakończenie
			}
		}
		return err
	}
}

func (s *Server) complete(q *req) error {
	id, u, err := s.upload(q)
	if err != nil {
		return err
	}
	if err := s.precond(q); err != nil {
		return err
	}
	body, ae := q.sig.body(q.r)
	if ae != nil {
		return ae
	}
	var in struct {
		Part []struct {
			PartNumber int
			ETag       string
		}
	}
	if err := xml.NewDecoder(io.LimitReader(body, 4<<20)).Decode(&in); err != nil || len(in.Part) == 0 {
		return &apiErr{400, "MalformedXML", "Zła lista części"}
	}
	ps, err := s.parts(id)
	if err != nil {
		return err
	}
	have := map[int]part{}
	for _, p := range ps {
		have[p.num] = p
	}
	v := &store.Version{Bucket: q.bucket.Name, Key: q.obj, CType: u.CType, Meta: u.Meta, DEK: u.DEK}
	sum := md5.New()
	last := 0
	for i, x := range in.Part {
		p, ok := have[x.PartNumber]
		if !ok || p.etag != strings.Trim(x.ETag, `"`) {
			return &apiErr{400, "InvalidPart", fmt.Sprintf("Część %d", x.PartNumber)}
		}
		if x.PartNumber <= last {
			return &apiErr{400, "InvalidPartOrder", "Zła kolejność części"}
		}
		if i < len(in.Part)-1 && p.size < 5<<20 {
			return &apiErr{400, "EntityTooSmall", fmt.Sprintf("Część %d ma mniej niż 5 MiB", x.PartNumber)}
		}
		last = x.PartNumber
		b, _ := hex.DecodeString(p.etag)
		sum.Write(b)
		v.Size += p.size
		v.Chunks = append(v.Chunks, p.doc.Chunks...)
	}
	v.ETag = fmt.Sprintf("%x-%d", sum.Sum(nil), len(in.Part))
	if _, err := s.E.Commit(v, func(t *sql.Tx) error {
		if c := cond(q); c != nil {
			if err := c(t); err != nil {
				return err
			}
		}
		return drop(id)(t)
	}); err != nil {
		return err
	}
	s.E.Confirm(q.r.Context(), q.bucket)
	return s.xml(q.w, struct {
		XMLName                     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
		Location, Bucket, Key, ETag string
	}{Location: "/" + q.bucket.Name + "/" + escape(q.obj, false), Bucket: q.bucket.Name, Key: q.obj, ETag: `"` + v.ETag + `"`})
}

func (s *Server) abort(q *req) error {
	id, _, err := s.upload(q)
	if err != nil {
		return err
	}
	if err := s.Abort(id); err != nil {
		return err
	}
	q.w.WriteHeader(204)
	return nil
}

// Abort porzuca upload; wysłane kopie sprzątnie gc po dobie.
func (s *Server) Abort(id string) error {
	ps, err := s.parts(id)
	if err != nil {
		return err
	}
	if err := s.E.S.Tx(drop(id)); err != nil {
		return err
	}
	for _, p := range ps {
		s.E.Discard(p.doc.Chunks)
	}
	return nil
}

// AbortStale porzuca uploady starsze niż 7 dni.
func (s *Server) AbortStale() {
	rows, err := s.E.S.DB.Query(`SELECT id FROM uploads WHERE created<?`, time.Now().Add(-7*24*time.Hour).UnixMilli())
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var i string
		rows.Scan(&i)
		ids = append(ids, i)
	}
	rows.Close()
	for _, i := range ids {
		s.Abort(i)
	}
}

func (s *Server) listParts(q *req) error {
	id, _, err := s.upload(q)
	if err != nil {
		return err
	}
	ps, err := s.parts(id)
	if err != nil {
		return err
	}
	type pt struct {
		PartNumber int
		ETag       string
		Size       int64
	}
	var o struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
		Bucket, Key, UploadId string
		MaxParts              int
		IsTruncated           bool
		NextPartNumberMarker  int `xml:",omitempty"`
		Part                  []pt
	}
	o.Bucket, o.Key, o.UploadId, o.MaxParts = q.bucket.Name, q.obj, id, 1000
	after, _ := strconv.Atoi(q.q.Get("part-number-marker"))
	for _, p := range ps {
		if p.num <= after {
			continue
		}
		if len(o.Part) == o.MaxParts {
			o.IsTruncated = true
			o.NextPartNumberMarker = o.Part[len(o.Part)-1].PartNumber
			break
		}
		o.Part = append(o.Part, pt{p.num, `"` + p.etag + `"`, p.size})
	}
	return s.xml(q.w, o)
}

func (s *Server) listUploads(q *req) error {
	if !q.key.Read && !q.key.Write {
		return errDenied
	}
	rows, err := s.E.S.DB.Query(`SELECT id,key,created FROM uploads WHERE bucket=? ORDER BY key LIMIT 1000`, q.bucket.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	type up struct{ Key, UploadId, Initiated string }
	var o struct {
		XMLName     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
		Bucket      string
		MaxUploads  int
		IsTruncated bool
		Upload      []up
	}
	o.Bucket, o.MaxUploads = q.bucket.Name, 1000
	for rows.Next() {
		var u up
		var c int64
		if err := rows.Scan(&u.UploadId, &u.Key, &c); err != nil {
			return err
		}
		if strings.HasPrefix(u.Key, q.key.Prefix) && strings.HasPrefix(u.Key, q.q.Get("prefix")) {
			u.Initiated = iso(time.UnixMilli(c))
			o.Upload = append(o.Upload, u)
		}
	}
	return s.xml(q.w, o)
}

// NoRoom: odmowa z powodu limitu bucketu albo miejsca znajomego.
func NoRoom(err error) bool { return errors.Is(err, errQuota) || errors.Is(err, errRoom) }
