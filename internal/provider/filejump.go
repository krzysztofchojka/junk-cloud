package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// filejump: pobieranie przez REST z podpisanym linkiem, usuwanie wyłącznie
// przez WebDAV, wysyłanie tym, co szybsze. Sterownik celowo nie zna adresów
// kosza: leżą tam pliki innych programów.
type filejump struct {
	root             string
	api, up, dav     string
	token, user, pwd string
	hc               *http.Client
	puts, gets       *chooser

	mu      sync.Mutex
	folders map[string]int64
	links   map[string]link
	pauseTo time.Time
}

type link struct {
	url string
	exp time.Time
}

func newFileJump(root string, p, sec map[string]string) (Driver, error) {
	root = strings.Trim(path.Clean("/"+root), "/")
	if root == "" {
		return nil, errors.New("FileJump wymaga własnego folderu")
	}
	d := func(k, v string) string {
		if p[k] != "" {
			return strings.TrimRight(p[k], "/")
		}
		return v
	}
	f := &filejump{
		root: root, api: d("api", "https://filejump.com/api"), up: d("upload", "https://uploads.filejump.com/api/upload"),
		dav: d("webdav", "https://uploads.filejump.com/dav"), token: sec["token"], user: sec["webdav_user"], pwd: sec["webdav_token"],
		folders: map[string]int64{}, links: map[string]link{},
		hc: &http.Client{Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 16, IdleConnTimeout: 60 * time.Second,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 3 * time.Minute, // odpowiedź na upload przychodzi po zapisie u nich
			ForceAttemptHTTP2:     true,
		}},
	}
	hasAPI, hasDAV := f.token != "", f.user != "" && f.pwd != ""
	if !hasDAV {
		return nil, errors.New("FileJump wymaga tokena WebDAV: tylko tak da się usuwać pliki z pominięciem kosza")
	}
	pin := func(k string) string { return p[k] }
	if hasAPI {
		f.puts = newChooser("put", pin("method_put"), "api", "webdav")
		f.gets = newChooser("get", pin("method_get"), "api", "webdav")
	} else {
		f.puts, f.gets = newChooser("put", "", "webdav"), newChooser("get", "", "webdav")
	}
	return f, nil
}

func (f *filejump) Methods() []MethodStat { return append(f.puts.stats(), f.gets.stats()...) }

func (f *filejump) do(ctx context.Context, m, u string, h map[string]string, body io.Reader, size int64) (*http.Response, error) {
	f.mu.Lock()
	wait := time.Until(f.pauseTo)
	f.mu.Unlock()
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	rq, err := http.NewRequestWithContext(ctx, m, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		rq.ContentLength = size
	}
	for k, v := range h {
		rq.Header.Set(k, v)
	}
	switch {
	case strings.HasPrefix(u, f.dav+"/"):
		rq.SetBasicAuth(f.user, f.pwd)
	case strings.HasPrefix(u, f.api+"/") || u == f.up:
		rq.Header.Set("Authorization", "Bearer "+f.token)
		rq.Header.Set("Accept", "application/json")
	}
	rs, err := f.hc.Do(rq)
	if err != nil {
		// url.Error zawiera cały adres, a w nim podpis linku
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	if rs.StatusCode == http.StatusTooManyRequests {
		s, _ := strconv.Atoi(rs.Header.Get("Retry-After"))
		s = min(max(s, 5), 120)
		f.mu.Lock()
		f.pauseTo = time.Now().Add(time.Duration(s) * time.Second)
		f.mu.Unlock()
	}
	if rs.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(rs.Body, 200))
		rs.Body.Close()
		if rs.StatusCode == http.StatusNotFound {
			return nil, ErrNotExist
		}
		if rs.StatusCode == http.StatusInsufficientStorage || rs.StatusCode == http.StatusRequestEntityTooLarge {
			return nil, ErrFull
		}
		return nil, fmt.Errorf("FileJump HTTP %d: %s", rs.StatusCode, bytes.TrimSpace(b))
	}
	return rs, nil
}

func (f *filejump) json(ctx context.Context, m, u string, out any) error {
	ctx, c := context.WithTimeout(ctx, 45*time.Second)
	defer c()
	rs, err := f.do(ctx, m, u, nil, nil, 0)
	if err != nil {
		return err
	}
	defer rs.Body.Close()
	return json.NewDecoder(io.LimitReader(rs.Body, 32<<20)).Decode(out)
}

func (f *filejump) davURL(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return f.dav + "/" + strings.Join(parts, "/")
}

type fjItem struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// items znajduje listę w odpowiedzi niezależnie od poziomu zagnieżdżenia.
func items(raw json.RawMessage) []fjItem {
	var l []fjItem
	if json.Unmarshal(raw, &l) == nil {
		return l
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"data", "folders", "files", "items"} {
			if v, ok := m[k]; ok {
				return items(v)
			}
		}
	}
	return nil
}

func (f *filejump) listAll(ctx context.Context, u string) ([]fjItem, error) {
	var out []fjItem
	seen := map[int64]bool{}
	for page := 1; page <= 500; page++ {
		var r struct {
			Data json.RawMessage `json:"data"`
		}
		if err := f.json(ctx, "GET", u+"&page="+strconv.Itoa(page), &r); err != nil {
			return nil, err
		}
		fresh := 0
		for _, i := range items(r.Data) {
			if !seen[i.ID] {
				seen[i.ID] = true
				out = append(out, i)
				fresh++
			}
		}
		if fresh == 0 {
			break
		}
	}
	return out, nil
}

// folder zwraca ID folderu, w razie potrzeby tworząc go przez MKCOL
// (powtórne utworzenie jest nieszkodliwe, więc node'y nie zdublują folderu).
func (f *filejump) folder(ctx context.Context, p string, needID bool) (int64, error) {
	if p == "." || p == "" {
		return 0, nil
	}
	f.mu.Lock()
	id, ok := f.folders[p]
	f.mu.Unlock()
	if ok && (id > 0 || !needID) {
		return id, nil
	}
	parent, err := f.folder(ctx, path.Dir(p), needID)
	if err != nil {
		return 0, err
	}
	if !ok {
		cx, c := context.WithTimeout(ctx, 45*time.Second)
		rs, err := f.do(cx, "MKCOL", f.davURL(p), nil, nil, 0)
		if err == nil {
			rs.Body.Close()
		}
		c()
		if err != nil && !strings.Contains(err.Error(), "HTTP 405") {
			return 0, fmt.Errorf("tworzenie folderu: %w", err)
		}
	}
	if needID {
		q := "/folders?"
		if parent > 0 {
			q += "parent_id=" + strconv.FormatInt(parent, 10)
		}
		l, err := f.listAll(ctx, f.api+q)
		if err != nil {
			return 0, err
		}
		id = 0
		f.mu.Lock()
		for _, i := range l {
			f.folders[path.Join(path.Dir(p), i.Name)] = i.ID
			if i.Name == path.Base(p) {
				id = i.ID
			}
		}
		f.mu.Unlock()
		if id == 0 {
			return 0, errors.New("folder nie pojawił się na liście FileJump")
		}
	}
	f.mu.Lock()
	if f.folders[p] == 0 {
		f.folders[p] = id
	}
	f.mu.Unlock()
	return id, nil
}

func (f *filejump) Put(ctx context.Context, blob string, size int64, body Body) (rid string, err error) {
	full := path.Join(f.root, blob)
	err = f.puts.run(ctx, size, func(m string) error {
		id, err := f.folder(ctx, path.Dir(full), m == "api")
		if err != nil {
			return err
		}
		if m == "api" { // API nie nadpisuje, tylko tworzy dublet
			if err := f.Delete(ctx, blob, ""); err != nil && !errors.Is(err, ErrNotExist) {
				return err
			}
		}
		r, err := body()
		if err != nil {
			return err
		}
		defer r.Close()
		if m == "webdav" {
			rs, err := f.do(ctx, "PUT", f.davURL(full), map[string]string{"Content-Type": "application/octet-stream"}, r, size)
			if err != nil {
				return notExistIsError(err)
			}
			rs.Body.Close()
			rid = ""
			return nil
		}
		var b [16]byte
		rand.Read(b[:])
		bd := hex.EncodeToString(b[:])
		head := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"folder_id\"\r\n\r\n%d\r\n--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\nContent-Type: application/octet-stream\r\n\r\n", bd, id, bd, path.Base(full))
		tail := "\r\n--" + bd + "--\r\n"
		rs, err := f.do(ctx, "POST", f.up, map[string]string{"Content-Type": "multipart/form-data; boundary=" + bd},
			io.MultiReader(strings.NewReader(head), r, strings.NewReader(tail)), int64(len(head)+len(tail))+size)
		if err != nil {
			return notExistIsError(err)
		}
		defer rs.Body.Close()
		var o struct {
			Data struct {
				ID   int64  `json:"id"`
				File fjItem `json:"file"`
			} `json:"data"`
			File fjItem `json:"file"`
			ID   int64  `json:"id"`
		}
		if err := json.NewDecoder(io.LimitReader(rs.Body, 1<<20)).Decode(&o); err != nil {
			return err
		}
		for _, i := range []int64{o.Data.ID, o.Data.File.ID, o.File.ID, o.ID} {
			if i > 0 {
				rid = strconv.FormatInt(i, 10)
				return nil
			}
		}
		return errors.New("FileJump nie podał ID pliku")
	})
	return rid, err
}

// Przy zapisie 404 oznacza kłopot z folderem, a nie "brak pliku".
func notExistIsError(err error) error {
	if errors.Is(err, ErrNotExist) {
		return errors.New("FileJump HTTP 404 przy zapisie")
	}
	return err
}

func (f *filejump) signed(ctx context.Context, rid string) (string, error) {
	f.mu.Lock()
	l, ok := f.links[rid]
	f.mu.Unlock()
	if ok && time.Now().Before(l.exp) {
		return l.url, nil
	}
	var o struct {
		URL  string `json:"download_url"`
		Data struct {
			URL string `json:"download_url"`
		} `json:"data"`
	}
	if err := f.json(ctx, "GET", f.api+"/files/"+url.PathEscape(rid)+"/download", &o); err != nil {
		return "", err
	}
	u := o.URL
	if u == "" {
		u = o.Data.URL
	}
	p, err := url.Parse(u)
	if u == "" || err != nil || p.Scheme != "https" {
		return "", errors.New("FileJump nie podał linku")
	}
	f.mu.Lock()
	if len(f.links) > 5000 {
		clear(f.links)
	}
	f.links[rid] = link{u, time.Now().Add(2 * time.Minute)}
	f.mu.Unlock()
	return u, nil
}

func (f *filejump) lookup(ctx context.Context, full string) (string, error) {
	id, err := f.folder(ctx, path.Dir(full), true)
	if err != nil {
		return "", err
	}
	l, err := f.listAll(ctx, f.api+"/files?per_page=100&folder_id="+strconv.FormatInt(id, 10))
	if err != nil {
		return "", err
	}
	for _, i := range l {
		if i.Name == path.Base(full) {
			return strconv.FormatInt(i.ID, 10), nil
		}
	}
	return "", ErrNotExist
}

func (f *filejump) Get(ctx context.Context, blob, rid string, off, n int64) (out io.ReadCloser, err error) {
	full := path.Join(f.root, blob)
	rng := map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+n-1)}
	err = f.gets.run(ctx, 0, func(m string) error {
		u := f.davURL(full)
		if m == "api" {
			if rid == "" {
				if rid, err = f.lookup(ctx, full); err != nil {
					return err
				}
			}
			if u, err = f.signed(ctx, rid); err != nil {
				return err
			}
		}
		rs, err := f.do(ctx, "GET", u, rng, nil, 0)
		if err != nil {
			f.mu.Lock()
			delete(f.links, rid)
			f.mu.Unlock()
			return err
		}
		if rs.StatusCode != http.StatusPartialContent && off > 0 {
			rs.Body.Close()
			return errors.New("serwer zignorował Range")
		}
		out = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(rs.Body, n), rs.Body}
		return nil
	})
	return out, err
}

// Delete powtarza kasowanie, bo FileJump pozwala na kilka plików o tej samej
// nazwie (np. po zerwanym połączeniu), a WebDAV usuwa je po jednym.
func (f *filejump) Delete(ctx context.Context, blob, _ string) error {
	ctx, c := context.WithTimeout(ctx, 45*time.Second)
	defer c()
	for i := 0; ; i++ {
		rs, err := f.do(ctx, "DELETE", f.davURL(path.Join(f.root, blob)), nil, nil, 0)
		if errors.Is(err, ErrNotExist) && i > 0 {
			return nil
		}
		if err != nil {
			return err
		}
		rs.Body.Close()
		if i == 20 {
			return errors.New("plik wraca po usunięciu")
		}
	}
}

func (f *filejump) List(ctx context.Context, dir string) ([]string, error) {
	ctx, c := context.WithTimeout(ctx, 2*time.Minute)
	defer c()
	rs, err := f.do(ctx, "PROPFIND", f.davURL(path.Join(f.root, dir))+"/", map[string]string{"Depth": "1"}, nil, 0)
	if errors.Is(err, ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rs.Body.Close()
	var ms struct {
		R []struct {
			Href string    `xml:"href"`
			Col  *struct{} `xml:"propstat>prop>resourcetype>collection"`
		} `xml:"response"`
	}
	if err := xml.NewDecoder(rs.Body).Decode(&ms); err != nil {
		return nil, err
	}
	var o []string
	for _, r := range ms.R {
		if r.Col != nil || strings.HasSuffix(r.Href, "/") {
			continue
		}
		if u, err := url.PathUnescape(r.Href); err == nil {
			o = append(o, path.Base(u))
		}
	}
	return o, nil
}

func (f *filejump) Ping(ctx context.Context) (Usage, error) {
	if f.token == "" {
		_, err := f.List(ctx, "")
		return Usage{}, err
	}
	var o struct {
		Data Usage `json:"data"`
	}
	err := f.json(ctx, "GET", f.api+"/auth/usage", &o)
	return o.Data, err
}
