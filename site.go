package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"junkcloud/internal/nodes"
	"junkcloud/internal/panel"
)

//go:embed deploy/cloudflare/worker.js
var workerJS []byte

// directory pobiera publiczną listę serwerów; path to /nodes.json (strona na
// Cloudflare) albo /-/v1/nodes (dowolny serwer).
func directory(base, path string) (d nodes.Directory, err error) {
	ctx, f := context.WithTimeout(context.Background(), 15*time.Second)
	defer f()
	r, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
	if err != nil {
		return d, err
	}
	rs, err := http.DefaultClient.Do(r)
	if err != nil {
		return d, err
	}
	defer rs.Body.Close()
	if rs.StatusCode != 200 {
		return d, fmt.Errorf("%s%s: HTTP %d", base, path, rs.StatusCode)
	}
	return d, json.NewDecoder(io.LimitReader(rs.Body, 1<<20)).Decode(&d)
}

// site zapisuje w folderze out stronę panelu gotową dla Cloudflare Workers.
// from to adres S3 dowolnego działającego serwera: stamtąd pochodzi lista
// serwerów wbudowana w stronę.
func site(from, out string) error {
	from = strings.TrimRight(from, "/")
	d, err := directory(from, "/-/v1/nodes")
	if err != nil {
		return fmt.Errorf("lista serwerów: %w (czy [panel] site jest ustawione?)", err)
	}
	u, err := url.Parse(d.Site)
	if err != nil || u.Hostname() == "" {
		return errors.New("serwer nie podał adresu strony; ustaw [panel] site")
	}
	host := u.Hostname()
	ready := 0
	for _, n := range d.Nodes {
		x, _ := url.Parse(n.S3)
		switch {
		case n.API == "":
			fmt.Printf("  %-16s pominie go panel: nie ma ustawionego [panel] site\n", n.Name)
		case x == nil || !strings.HasSuffix(x.Hostname(), "."+host):
			return fmt.Errorf("serwer %s ma adres %s, a musi być w poddomenie %s, inaczej przeglądarka nie wyśle tam ciasteczka logowania", n.Name, n.S3, host)
		default:
			fmt.Printf("  %-16s %s\n", n.Name, n.API)
			ready++
		}
	}
	if ready == 0 {
		return errors.New("żaden serwer nie wystawia API panelu")
	}
	seed, err := json.Marshal(d)
	if err != nil {
		return err
	}
	files := panel.Site(seed, host, map[string][]byte{"api.md": apiDoc, "junkcloud.js": jsClient})
	conf := map[string]any{
		"name":               "junk-cloud-panel",
		"main":               "worker.js",
		"compatibility_date": "2026-12-01",
		"workers_dev":        false,
		"preview_urls":       false,
		"routes":             []any{map[string]any{"pattern": u.Host, "custom_domain": true}},
		"triggers":           map[string]any{"crons": []string{"*/5 * * * *"}},
		"kv_namespaces":      []any{map[string]any{"binding": "NODES"}},
		"assets": map[string]any{"directory": "./public", "binding": "ASSETS", "not_found_handling": "404-page",
			"run_worker_first": []string{"/nodes.json", "/-/*", "/s/*"}},
	}
	// Z istniejącego wrangler.json (ma identyfikator KV dopisany przy wdrożeniu
	// i zmiany właściciela) odświeżamy tylko to, od czego zależy worker.js.
	if b, err := os.ReadFile(filepath.Join(out, "wrangler.json")); err == nil {
		old := map[string]any{}
		if err := json.Unmarshal(b, &old); err != nil {
			return fmt.Errorf("wrangler.json: %w", err)
		}
		old["assets"] = conf["assets"]
		conf = old
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfg, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return err
	}
	// Tylko własny podfolder: resztę zostawiamy.
	if err := os.RemoveAll(filepath.Join(out, "public")); err != nil {
		return err
	}
	all := map[string][]byte{"worker.js": workerJS, "seed.json": seed, "wrangler.json": cfg}
	for n, b := range files {
		all["public/"+n] = b
	}
	for n, b := range all {
		p := filepath.Join(out, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("Strona %s zapisana w %s\n", d.Site, out)
	return nil
}
