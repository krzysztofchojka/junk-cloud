// Package nodes ustala, pod jakimi adresami widać usługi każdego node'a.
package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

const (
	Public  = "public"  // domena albo publiczne IP
	Private = "private" // VPN lub sieć lokalna
	Local   = "local"   // tylko ten sam komputer
)

type URL struct {
	URL   string `json:"url"`
	Scope string `json:"scope"`
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// Scope ocenia adres IP lub nazwę hosta.
func Scope(host string) string {
	host = strings.Trim(host, "[]")
	if host == "localhost" {
		return Local
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return Public
	}
	switch ip = ip.Unmap(); {
	case ip.IsLoopback():
		return Local
	case ip.IsPrivate(), ip.IsLinkLocalUnicast(), cgnat.Contains(ip):
		return Private
	}
	return Public
}

// URLs zwraca adresy usług (s3, panel, webdav, sftp, smb), najlepszy pierwszy.
func URLs(n store.Node, a store.Addr) map[string][]URL {
	o := map[string][]URL{}
	if a.S3 == "" {
		a.S3 = strings.TrimRight(n.S3URL, "/")
	}
	web := func(tls bool) string {
		if tls {
			return "https://"
		}
		return "http://"
	}
	for _, x := range []struct{ name, set, listen, scheme string }{
		{"s3", a.S3, n.Svc.S3, web(n.Svc.S3TLS)},
		{"panel", a.Panel, n.Svc.Panel, web(n.Svc.PanelTLS)},
		{"webdav", a.DAV, n.Svc.DAV, web(n.Svc.DAVTLS)},
		{"sftp", a.SFTP, n.Svc.SFTP, "sftp://"},
		{"smb", "", n.Svc.SMB, "smb://"},
	} {
		by := map[string][]URL{}
		add := func(u string) {
			p, err := url.Parse(u)
			if err != nil {
				return
			}
			s := Scope(p.Hostname())
			for _, y := range by[s] {
				if y.URL == u {
					return
				}
			}
			by[s] = append(by[s], URL{u, s})
		}
		if x.name == "panel" && n.Svc.Site != "" {
			if api := API(n, a); api != "" {
				add(api)
			}
			if x.set == n.Svc.Site { // to wspólna strona, a nie ten serwer
				x.set = ""
			}
		}
		if x.set != "" {
			add(x.set)
		}
		if s := PublicS3(n, a); x.name == "webdav" && n.Svc.DAVWeb && s != "" {
			add(s + DAVPath)
		}
		for _, l := range strings.Split(x.listen, ",") {
			host, port, err := net.SplitHostPort(strings.TrimSpace(l))
			if err != nil {
				continue
			}
			if ip, err := netip.ParseAddr(host); host != "" && (err != nil || !ip.IsUnspecified()) {
				h := net.JoinHostPort(host, port)
				if x.name == "smb" {
					h = strings.TrimSuffix(h, ":445") // Finder i Eksplorator nie lubią zbędnego portu
				}
				add(x.scheme + h)
				continue
			}
			// 0.0.0.0: konkretny adres znamy tylko z ogłoszenia dla innych node'ów.
			for _, v := range strings.Split(n.Advertise, ",") {
				if h, _, err := net.SplitHostPort(strings.TrimSpace(v)); err == nil && h != "" {
					add(x.scheme + net.JoinHostPort(h, port))
				}
			}
			add(x.scheme + net.JoinHostPort("127.0.0.1", port))
			// SFTP na wszystkich adresach serwera, który ma domenę: szyfruje sam,
			// więc działa pod nią bez niczego więcej.
			if x.name == "sftp" && x.set == "" {
				if u, err := url.Parse(PublicS3(n, a)); err == nil && u.Hostname() != "" {
					add("sftp://" + net.JoinHostPort(u.Hostname(), port))
				}
			}
		}
		if l := append(append(by[Public], by[Private]...), by[Local]...); len(l) > 0 {
			o[x.name] = l
		}
	}
	return o
}

type pong struct {
	Service string `json:"service"`
	Node    string `json:"node"`
	Name    string `json:"name"`
}

// Ping odpowiada bez logowania, który to node. Klienci mierzą nim opóźnienie.
func Ping(s *store.Store, service string, w http.ResponseWriter) {
	var n store.Node
	s.Get(store.KNode, s.Node, &n)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(pong{service, s.Node, n.Name})
}

func ping(ctx context.Context, base, service, id string) error {
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer c.CloseIdleConnections()
	r, err := http.NewRequestWithContext(ctx, "GET", base+"/-/ping", nil)
	if err != nil {
		return err
	}
	rs, err := c.Do(r)
	if err != nil {
		return err
	}
	defer rs.Body.Close()
	var p pong
	if rs.StatusCode != 200 || json.NewDecoder(io.LimitReader(rs.Body, 4096)).Decode(&p) != nil || p.Node == "" {
		return errors.New("odpowiada coś innego niż junk-cloud")
	}
	if p.Node != id {
		return fmt.Errorf("odpowiada inny serwer: %s", p.Name)
	}
	if p.Service != service {
		return errors.New("odpowiada inna usługa")
	}
	return nil
}

var hostRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9]$`)

// Clean sprawdza i porządkuje adresy wpisane w panelu.
func Clean(a store.Addr) (store.Addr, error) {
	a.Domain = strings.ToLower(strings.TrimSpace(a.Domain))
	if a.Domain != "" && (len(a.Domain) > 253 || !hostRe.MatchString(a.Domain)) {
		return a, errors.New("domena ma mieć postać node2.example.com, bez https:// i portu")
	}
	for _, x := range []struct {
		v       *string
		name    string
		schemes string
	}{{&a.S3, "S3", "https http"}, {&a.Panel, "Panel", "https http"}, {&a.DAV, "WebDAV", "https http"}, {&a.SFTP, "SFTP", "sftp"}} {
		*x.v = strings.TrimRight(strings.TrimSpace(*x.v), "/")
		if *x.v == "" {
			continue
		}
		u, err := url.Parse(*x.v)
		if err != nil || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil || !strings.Contains(" "+x.schemes+" ", " "+u.Scheme+" ") {
			return a, fmt.Errorf("%s: podaj adres w postaci %s://host:port, bez ścieżki", x.name, strings.Fields(x.schemes)[0])
		}
	}
	return a, nil
}

// Detect sprawdza, które usługi node'a odpowiadają pod domeną.
func Detect(ctx context.Context, n store.Node, domain string) (store.Addr, map[string]string, error) {
	a, err := Clean(store.Addr{Domain: domain})
	if err != nil || a.Domain == "" {
		return a, nil, errors.Join(err, errIf(a.Domain == "", "podaj domenę"))
	}
	ctx, f := context.WithTimeout(ctx, 8*time.Second)
	defer f()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", a.Domain)
	if err != nil || len(ips) == 0 {
		return a, nil, fmt.Errorf("domena %s nie ma jeszcze rekordu DNS", a.Domain)
	}
	private := true
	for _, ip := range ips {
		private = private && Scope(ip.String()) != Public
	}
	notes := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	port := func(listen string) string {
		_, p, _ := net.SplitHostPort(strings.TrimSpace(strings.Split(listen, ",")[0]))
		return p
	}
	web := func(service, listen string, out *string) {
		if listen == "" {
			return
		}
		wg.Go(func() {
			h := net.JoinHostPort(a.Domain, port(listen))
			var first error
			for _, u := range []string{"https://" + a.Domain, "https://" + h, "http://" + h} {
				c, f := context.WithTimeout(ctx, 2500*time.Millisecond)
				err := ping(c, u, service, n.ID)
				f()
				if err == nil && strings.HasPrefix(u, "http:") && !private {
					err = errors.New("działa tylko bez szyfrowania; dodaj HTTPS")
					first = nil
				}
				if err == nil {
					*out = u
					return
				}
				if first == nil {
					first = err
				}
			}
			mu.Lock()
			notes[service] = short(first)
			mu.Unlock()
		})
	}
	web("s3", n.Svc.S3, &a.S3)
	web("panel", n.Svc.Panel, &a.Panel)
	web("webdav", n.Svc.DAV, &a.DAV)
	tcp := func(service, listen string, out *string, check func(string) error) {
		if listen == "" {
			return
		}
		wg.Go(func() {
			h := net.JoinHostPort(a.Domain, port(listen))
			if err := check(h); err != nil {
				mu.Lock()
				notes[service] = short(err)
				mu.Unlock()
				return
			}
			*out = service + "://" + h
		})
	}
	tcp("sftp", n.Svc.SFTP, &a.SFTP, func(h string) error {
		c, f := context.WithTimeout(ctx, 5*time.Second)
		defer f()
		fp, err := provider.HostKey(c, h)
		if err == nil && fp != n.Svc.SSHKey {
			err = errors.New("odpowiada inny serwer SSH")
		}
		return err
	})
	wg.Wait()
	return a, notes, nil
}

func errIf(b bool, m string) error {
	if b {
		return errors.New(m)
	}
	return nil
}

// short zamienia typowe błędy sieci na zrozumiałe zdania.
func short(err error) string {
	var ne net.Error
	m := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "brak odpowiedzi, pewnie zamknięty port"
	case strings.Contains(m, "connection refused"):
		return "nic nie słucha na tym porcie"
	case strings.Contains(m, "x509"), strings.Contains(m, "tls:"):
		return "zły certyfikat HTTPS"
	}
	return m
}

// Outside zostawia tylko adresy dostępne z internetu.
func Outside(l []URL) []URL {
	return slices.DeleteFunc(l, func(u URL) bool { return u.Scope != Public })
}
