package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

// bunny to strefa bunny.net Edge Storage (HTTP API).
type bunny struct {
	base, root, pass string
	hc               *http.Client
}

const bunnyHost = "storage.bunnycdn.com"

func newBunny(root string, p, sec map[string]string) (Driver, error) {
	host := strings.TrimRight(p["host"], "/")
	if host == "" {
		host = bunnyHost
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	root = strings.Trim(path.Clean("/"+root), "/")
	if p["zone"] == "" || sec["password"] == "" {
		return nil, errors.New("bunny.net wymaga nazwy strefy i jej hasła")
	}
	if root == "" {
		return nil, errors.New("bunny.net wymaga własnego folderu")
	}
	return &bunny{host + "/" + url.PathEscape(p["zone"]) + "/", root, sec["password"], &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 32, IdleConnTimeout: 60 * time.Second,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 2 * time.Minute,
	}}}, nil
}

func (b *bunny) do(ctx context.Context, m, name string, h map[string]string, body io.Reader, size int64) (*http.Response, error) {
	rq, err := http.NewRequestWithContext(ctx, m, b.base+path.Join(b.root, name)+map[bool]string{true: "/"}[strings.HasSuffix(name, "/")], body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		rq.ContentLength = size
	}
	rq.Header.Set("AccessKey", b.pass)
	for k, v := range h {
		rq.Header.Set(k, v)
	}
	rs, err := b.hc.Do(rq)
	if err != nil {
		return nil, err
	}
	if rs.StatusCode >= 400 {
		t, _ := io.ReadAll(io.LimitReader(rs.Body, 200))
		rs.Body.Close()
		switch rs.StatusCode {
		case http.StatusNotFound:
			return nil, ErrNotExist
		case http.StatusUnauthorized:
			return nil, errors.New("bunny.net odrzucił hasło strefy albo wybrano zły region")
		}
		return nil, fmt.Errorf("bunny.net HTTP %d: %s", rs.StatusCode, bytes.TrimSpace(t))
	}
	return rs, nil
}

func (b *bunny) Put(ctx context.Context, blob string, size int64, body Body) (string, error) {
	r, err := body()
	if err != nil {
		return "", err
	}
	h := sha256.New() // z sumą uszkodzona wysyłka zostanie odrzucona
	_, err = io.Copy(h, r)
	r.Close()
	if err != nil {
		return "", err
	}
	if r, err = body(); err != nil {
		return "", err
	}
	defer r.Close()
	rs, err := b.do(ctx, "PUT", blob, map[string]string{"Content-Type": "application/octet-stream", "Checksum": strings.ToUpper(hex.EncodeToString(h.Sum(nil)))}, r, size)
	if err != nil {
		return "", notExistIsError(err)
	}
	rs.Body.Close()
	return "", nil
}

func (b *bunny) Get(ctx context.Context, blob, _ string, off, n int64) (io.ReadCloser, error) {
	rs, err := b.do(ctx, "GET", blob, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+n-1)}, nil, 0)
	if err != nil {
		return nil, err
	}
	if rs.StatusCode != http.StatusPartialContent && off > 0 {
		rs.Body.Close()
		return nil, errors.New("bunny.net zignorował Range")
	}
	return section{io.LimitReader(rs.Body, n), rs.Body}, nil
}

func (b *bunny) Delete(ctx context.Context, blob, _ string) error {
	if strings.HasSuffix(blob, "/") || path.Clean(blob) == "." { // usunięcie folderu kasuje całą jego treść
		return errors.New("niedozwolona nazwa")
	}
	rs, err := b.do(ctx, "DELETE", blob, nil, nil, 0)
	if err == nil {
		rs.Body.Close()
	}
	return err
}

func (b *bunny) List(ctx context.Context, dir string) ([]string, error) {
	rs, err := b.do(ctx, "GET", dir+"/", map[string]string{"Accept": "application/json"}, nil, 0)
	if errors.Is(err, ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rs.Body.Close()
	var l []struct {
		ObjectName  string
		IsDirectory bool
	}
	if err := json.NewDecoder(rs.Body).Decode(&l); err != nil {
		return nil, err
	}
	var o []string
	for _, x := range l {
		if !x.IsDirectory {
			o = append(o, x.ObjectName)
		}
	}
	return o, nil
}

func (b *bunny) Ping(ctx context.Context) (Usage, error) {
	_, err := b.List(ctx, "ping")
	return Usage{}, err
}

// BunnyAPI to adres Core API; zmienna, bo testy go podmieniają.
var BunnyAPI = "https://api.bunny.net"

// BunnyZone odczytuje hasło i adres strefy kluczem API konta.
func BunnyZone(ctx context.Context, apiKey, zone string) (pass, host string, err error) {
	rq, err := http.NewRequestWithContext(ctx, "GET", BunnyAPI+"/storagezone", nil)
	if err != nil {
		return "", "", err
	}
	rq.Header.Set("AccessKey", apiKey)
	rq.Header.Set("Accept", "application/json")
	rs, err := http.DefaultClient.Do(rq)
	if err != nil {
		return "", "", err
	}
	defer rs.Body.Close()
	if rs.StatusCode != 200 {
		return "", "", fmt.Errorf("bunny.net nie przyjął klucza API konta (HTTP %d)", rs.StatusCode)
	}
	var l []struct{ Name, Password, StorageHostname string }
	if err := json.NewDecoder(io.LimitReader(rs.Body, 32<<20)).Decode(&l); err != nil {
		return "", "", err
	}
	var names []string
	for _, z := range l {
		if strings.EqualFold(z.Name, zone) {
			return z.Password, z.StorageHostname, nil
		}
		names = append(names, z.Name)
	}
	return "", "", fmt.Errorf("na koncie nie ma strefy %q; są: %s", zone, strings.Join(names, ", "))
}
