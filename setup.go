package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/config"
	"junkcloud/internal/gate"
	"junkcloud/internal/nodes"
	"junkcloud/internal/panel"
	"junkcloud/internal/store"
)

// Kreator: tymczasowa strona HTTPS z jednorazowym kodem w adresie. Najpierw
// zakłada node (nowa sieć albo dołączenie), a potem pokazuje przez siebie panel
// tego serwera, który zwykle słucha jeszcze tylko na 127.0.0.1.
type wizard struct {
	cfg, data string
	code      string
	mu        sync.Mutex // jedno zakładanie naraz
	end       chan struct{}
	once      sync.Once
}

const setupFor = 3 * time.Hour

var nodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

func setup(cfg, data, addr string) error {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	cert, err := gate.SelfSigned(filepath.Join(data, "setup_cert.pem"))
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	var k [16]byte
	rand.Read(k[:])
	z := &wizard{cfg: cfg, data: data, code: hex.EncodeToString(k[:]), end: make(chan struct{})}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	fp := sha256.Sum256(cert.Certificate[0])
	fmt.Printf("\nOtwórz w przeglądarce jeden z adresów:\n\n")
	ips := append(localIPs(), ipInfo{IP: "127.0.0.1"})
	for _, i := range ips {
		fmt.Printf("  https://%s/?k=%s\n", net.JoinHostPort(i.IP, port), z.code)
	}
	fmt.Printf(`
Przeglądarka ostrzeże o certyfikacie, bo jest tymczasowy. Jego odcisk SHA-256:
  %X

Strona się nie otwiera? Port %s blokuje zapora. Nie musisz go otwierać, na
swoim komputerze uruchom:  ssh -L %s:127.0.0.1:%s UŻYTKOWNIK@TEN-SERWER
i otwórz adres z 127.0.0.1. Kreator sam się wyłączy po 3 godzinach.

`, fp[:], port, port, port)
	srv := &http.Server{Handler: z, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: log.New(io.Discard, "", 0),
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert}}}
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err = <-errc:
	case <-z.end:
		fmt.Println("Kreator zakończony.")
	case <-time.After(setupFor):
		fmt.Println("Kreator wyłączył się po 3 godzinach. Uruchom go ponownie: sudo ./install.sh setup")
	}
	ctx, f := context.WithTimeout(context.Background(), 3*time.Second)
	defer f()
	srv.Shutdown(ctx)
	return err
}

type ipInfo struct {
	IP    string `json:"ip"`
	Iface string `json:"iface"`
	Scope string `json:"scope"`
	VPN   bool   `json:"vpn"`
}

// localIPs: adresy kart sieciowych, bez kontenerów i maszyn wirtualnych.
func localIPs() (o []ipInfo) {
	l, _ := net.Interfaces()
	for _, i := range l {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || regexp.MustCompile(`^(docker|br-|veth|virbr|lxc|cni|flannel)`).MatchString(i.Name) {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			p, err := netip.ParsePrefix(a.String())
			if err != nil || !p.Addr().Is4() {
				continue
			}
			ip := p.Addr().String()
			o = append(o, ipInfo{ip, i.Name, nodes.Scope(ip), regexp.MustCompile(`^(wg|u?tun|tap|tailscale|zt)`).MatchString(i.Name)})
		}
	}
	return o
}

func (z *wizard) ready() bool {
	_, err := os.Stat(filepath.Join(z.data, "secret.json"))
	return err == nil
}

func (z *wizard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const name = "jc_setup"
	same := func(s string) bool { return subtle.ConstantTimeCompare([]byte(s), []byte(z.code)) == 1 }
	if k := r.URL.Query().Get("k"); r.URL.Path == "/" && k != "" && same(k) {
		http.SetCookie(w, &http.Cookie{Name: name, Value: z.code, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
		// Nie 302: przeglądarka po wejściu z linku nie wysłałaby ciasteczka Strict.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Referrer-Policy", "no-referrer")
		io.WriteString(w, `<!doctype html><meta http-equiv="refresh" content="0;url=/"><a href="/">Dalej</a>`)
		return
	}
	if c, err := r.Cookie(name); err != nil || !same(c.Value) {
		http.Error(w, "Otwórz pełny adres z terminala, razem z kodem po ?k=", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/setup/info":
		h, _ := os.Hostname()
		h, _, _ = strings.Cut(h, ".")
		reply(w, 200, map[string]any{"host": h, "ips": localIPs(), "ready": z.ready(), "path": filepath.Join(z.data, "skarbiec")})
		return
	case "/setup/net":
		if r.Method != "POST" || r.Header.Get("X-JC") != "1" {
			reply(w, 403, map[string]string{"error": "Brak nagłówka kreatora."})
			return
		}
		out, err := z.found(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, out)
		return
	case "/setup/done":
		if r.Method == "POST" && r.Header.Get("X-JC") == "1" {
			reply(w, 200, map[string]bool{"ok": true})
			z.once.Do(func() { close(z.end) })
			return
		}
	}
	if !z.ready() {
		n := strings.TrimPrefix(r.URL.Path, "/")
		if n == "" {
			n = "setup.html"
		}
		panel.ServeAsset(w, r, n)
		return
	}
	z.proxy(w, r)
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

type founding struct {
	Name, Mode              string // Mode: "new" albo "join"
	Pass, Site              string // nowa sieć
	Where, User, Auth, Code string // dołączenie
	IPs                     []string
	// skarbiec znajomego
	Token, Path string
	Quota       int64
}

func (z *wizard) found(body io.Reader) (any, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.ready() {
		return nil, errors.New("ten serwer jest już założony")
	}
	var in founding
	if err := json.NewDecoder(body).Decode(&in); err != nil {
		return nil, err
	}
	if !nodeName.MatchString(in.Name) {
		return nil, errors.New("nazwa serwera: litery, cyfry, kropka, myślnik, najwyżej 32 znaki")
	}
	for _, x := range in.IPs {
		if ip := net.ParseIP(x); ip == nil || nodes.Scope(x) != nodes.Private {
			return nil, fmt.Errorf("%q to nie jest adres z sieci prywatnej", x)
		}
	}
	if in.Mode == "guest" {
		return map[string]bool{"ok": true}, createGuest(z.cfg, z.data, in)
	}
	if in.Mode == "new" {
		u := store.User{Name: "admin", Role: "admin"}
		if err := panel.SetPassword(&u, in.Pass); err != nil {
			return nil, err
		}
		site := ""
		if in.Site = strings.TrimPrefix(strings.TrimSpace(in.Site), "https://"); in.Site != "" {
			a, err := nodes.Clean(store.Addr{Domain: strings.TrimRight(in.Site, "/")})
			if err != nil {
				return nil, err
			}
			site = "https://" + a.Domain
		}
		return map[string]bool{"ok": true}, create(z.cfg, in.Name, z.data, site, in.IPs, nil, func(s *store.Store, _ *cluster.Identity) error {
			return s.Put(store.Write{Kind: store.KUser, Key: "admin", Doc: u})
		})
	}
	in.Where = strings.TrimSpace(in.Where)
	if cluster.IsGuestToken(in.Where) {
		return nil, errors.New("to zaproszenie do skarbca: wybierz „Udostępnij dysk znajomemu”")
	}
	toks, site := []string{in.Where}, ""
	if !strings.HasPrefix(in.Where, "jc1.") {
		base, err := panelURL(in.Where)
		if err != nil {
			return nil, err
		}
		r, err := askJoin(panels(base), struct{ User, Pass, Code string }{in.User, in.Auth, strings.TrimSpace(in.Code)})
		if err != nil {
			return nil, err
		}
		if len(r.Tokens) == 0 {
			if r.Need && in.Code == "" {
				return map[string]bool{"need_code": true}, nil
			}
			return nil, errors.New("nieoczekiwana odpowiedź panelu")
		}
		toks, site = r.Tokens, r.Site
	}
	_, err := enter(z.cfg, in.Name, z.data, site, in.IPs, false, toks)
	return map[string]bool{"ok": true}, err
}

// proxy pokazuje panel tego serwera.
func (z *wizard) proxy(w http.ResponseWriter, r *http.Request) {
	c, err := config.Load(z.cfg)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	to := ""
	for _, l := range strings.Split(c.Panel.Listen, ",") {
		if l = strings.TrimSpace(l); to == "" || strings.HasPrefix(l, "127.") {
			to = l
		}
	}
	u := &url.URL{Scheme: "http", Host: to}
	if c.Panel.TLSCert != "" {
		u.Scheme = "https"
	}
	p := httputil.ReverseProxy{ErrorLog: log.New(io.Discard, "", 0),
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}, // własny panel na tej maszynie
		Rewrite: func(q *httputil.ProxyRequest) {
			q.SetURL(u)
			q.Out.Host = q.In.Host
			ip, _, _ := net.SplitHostPort(q.In.RemoteAddr)
			q.Out.Header.Set("X-Real-IP", ip)
			q.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			reply(w, 503, map[string]string{"error": "Usługa jeszcze nie działa. Jeśli to trwa dłużej niż minutę, sprawdź: journalctl -u junk-cloud"})
		}}
	p.ServeHTTP(w, r)
}
