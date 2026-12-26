package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"junkcloud/internal/guard"
	"junkcloud/internal/store"
)

// front to publiczne wejście tego serwera ustawiane w kreatorze, bez edycji
// config.toml i bez restartu: własny HTTPS na 443 z certyfikatem Let's Encrypt
// i lista zaufanych proxy. Ustawienia leżą w bazie lokalnej (nie są wspólne).
type front struct {
	s       *store.Store
	h       http.Handler
	dir     string
	fixed   []string // [node] proxies z pliku
	mu      sync.Mutex
	srv     *http.Server
	set     frontSet
	lastErr string
}

var httpsAddr = ":443" // testy podstawiają inny

type frontSet struct {
	Domain  string   `json:"domain"`
	Proxies []string `json:"proxies"`
}

func (f *front) start() {
	if b, err := f.s.LocalGet("front"); err == nil {
		json.Unmarshal(b, &f.set)
	}
	f.trust()
	if f.set.Domain != "" {
		if err := f.open(f.set.Domain); err != nil {
			f.lastErr = err.Error()
			f.s.Event("error", "HTTPS", "%v", err)
		}
	}
}

func (f *front) trust() { guard.TrustProxies(append(append([]string{}, f.fixed...), f.set.Proxies...)) }

func (f *front) save() error {
	b, _ := json.Marshal(f.set)
	return f.s.LocalSet("front", b)
}

func (f *front) open(domain string) error {
	ln, err := net.Listen("tcp", httpsAddr)
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return errors.New("port 443 zajmuje już inny program, pewnie nginx, Apache albo Caddy. Wybierz „Mam już proxy”.")
	case errors.Is(err, syscall.EACCES):
		return errors.New("usługa nie ma prawa do portu 443. Uruchom ponownie instalator: sudo ./install.sh update")
	case err != nil:
		return err
	}
	m := &autocert.Manager{Prompt: autocert.AcceptTOS, HostPolicy: autocert.HostWhitelist(domain), Cache: autocert.DirCache(filepath.Join(f.dir, "acme"))}
	get := func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		c, err := m.GetCertificate(h)
		if err != nil && strings.EqualFold(h.ServerName, domain) {
			f.mu.Lock()
			if f.lastErr != err.Error() {
				log.Printf("certyfikat %s: %v", domain, err)
			}
			f.lastErr = err.Error()
			f.mu.Unlock()
		}
		return c, err
	}
	srv := &http.Server{Handler: f.h, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
		ErrorLog:  log.New(discard{}, "", 0), // skanery portów zalewałyby log błędami TLS
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: get, NextProtos: []string{"h2", "http/1.1", acme.ALPNProto}}}
	f.srv, f.lastErr = srv, ""
	go srv.ServeTLS(ln, "", "")
	log.Printf("HTTPS: :443 dla %s", domain)
	return nil
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

// SetHTTPS włącza własny HTTPS dla domeny albo go wyłącza ("").
func (f *front) SetHTTPS(domain string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if domain == f.set.Domain && (domain == "") == (f.srv == nil) {
		return nil
	}
	if f.srv != nil {
		f.srv.Close()
		f.srv = nil
	}
	old := f.set.Domain
	if domain != "" {
		if err := f.open(domain); err != nil {
			if old != "" && old != domain {
				f.open(old)
			}
			return err
		}
	}
	f.set.Domain = domain
	return f.save()
}

func (f *front) SetProxies(l []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range l {
		if net.ParseIP(x) == nil {
			return fmt.Errorf("%q to nie adres IP", x)
		}
	}
	f.set.Proxies = l
	f.trust()
	return f.save()
}

func (f *front) State() (domain string, proxies []string, err string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.set.Domain, append(append([]string{}, f.fixed...), f.set.Proxies...), f.lastErr
}

func (f *front) stop(ctx context.Context) {
	f.mu.Lock()
	srv := f.srv
	f.mu.Unlock() // trwające uzgadnianie TLS może czekać na ten zamek
	if srv != nil && srv.Shutdown(ctx) != nil {
		srv.Close()
	}
}
