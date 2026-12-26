package panel

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"junkcloud/internal/dns"
	"junkcloud/internal/guard"
	"junkcloud/internal/nodes"
	"junkcloud/internal/store"
)

// Front to publiczne wejście serwera: własny HTTPS na 443 i zaufane proxy.
type Front interface {
	SetHTTPS(domain string) error // "" wyłącza
	SetProxies([]string) error
	State() (domain string, proxies []string, err string)
}

const (
	metaDNS = "cloudflare" // token DNS, zaszyfrowany i wspólny dla sieci
	dnsAAD  = "meta/cloudflare"
)

type dnsToken struct {
	Zone  string `json:"zone"`
	Token []byte `json:"token"`
}

func (p *Panel) dns() (dns.Cloudflare, string, bool) {
	var t dnsToken
	var s string
	if p.S.Get("meta", metaDNS, &t) != nil || p.E.Unseal(t.Token, dnsAAD, &s) != nil {
		return dns.Cloudflare{}, "", false
	}
	return dns.Cloudflare{Token: s, Base: p.dnsBase}, t.Zone, true
}

// ownDomain sprawdza domenę serwera. Musi leżeć pod domeną wspólnej strony:
// tylko tam przeglądarka wysyła ciasteczko logowania.
func (p *Panel) ownDomain(d string) (string, error) {
	a, err := nodes.Clean(store.Addr{Domain: d})
	if err != nil {
		return "", bad(err.Error())
	}
	if a.Domain == "" {
		return "", bad("Podaj domenę.")
	}
	if h := p.siteHost(); h != "" && !strings.HasSuffix(a.Domain, "."+h) {
		return "", bad("Domena serwera musi kończyć się na ." + h + ".")
	}
	as, err := store.All[store.Addr](p.S, store.KAddr)
	if err != nil {
		return "", err
	}
	for id, x := range as {
		var n store.Node
		if id != p.S.Node && x.Domain == a.Domain && p.S.Get(store.KNode, id, &n) == nil && !n.Revoked {
			return "", bad("Tej domeny używa już serwer " + n.Name + ".")
		}
	}
	return a.Domain, nil
}

func (p *Panel) wizardRoutes() {
	handle(p, "GET /api/setup", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, _ none) (any, error) {
		ip, _ := dns.PublicIP(r.Context())
		var a store.Addr
		p.S.Get(store.KAddr, p.S.Node, &a)
		_, zone, has := p.dns()
		o := map[string]any{"ip": ip, "site": p.siteHost(), "addr": a, "dns": has, "zone": zone, "s3": p.Cfg.S3.Listen,
			"stranger": guard.Stranger(), "peers": len(p.C.Online())}
		if p.Front != nil {
			d, l, e := p.Front.State()
			o["https"], o["proxies"], o["https_err"] = d, l, e
		}
		return o, nil
	})
	handle(p, "POST /api/dns/token", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Token, Domain string }) (any, error) {
		in.Token = strings.TrimSpace(in.Token)
		if in.Token == "" {
			p.S.Event("warn", "sieć", "%s usunął(-ęła) token DNS", u.Name)
			return nil, p.S.Put(store.Write{Kind: "meta", Key: metaDNS})
		}
		d := p.siteHost()
		if d == "" {
			if d = strings.ToLower(strings.TrimSpace(in.Domain)); d == "" {
				return nil, bad("Najpierw wpisz domenę serwera.")
			}
		}
		z, err := dns.Cloudflare{Token: in.Token, Base: p.dnsBase}.Check(r.Context(), d)
		if err != nil {
			return nil, bad(err.Error())
		}
		p.S.Event("warn", "sieć", "%s zapisał(a) token DNS dla %s", u.Name, z.Name)
		return map[string]string{"zone": z.Name}, p.S.Put(store.Write{Kind: "meta", Key: metaDNS, Doc: dnsToken{z.Name, p.E.Seal(in.Token, dnsAAD)}})
	})
	handle(p, "POST /api/dns/set", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct {
		Domain, IP string
		Replace    bool
	}) (any, error) {
		d, err := p.ownDomain(in.Domain)
		if err != nil {
			return nil, err
		}
		c, _, ok := p.dns()
		if !ok {
			return nil, bad("Najpierw podaj token Cloudflare albo dodaj rekord ręcznie.")
		}
		err = c.Set(r.Context(), d, strings.TrimSpace(in.IP), in.Replace)
		var t dns.Taken
		if errors.As(err, &t) {
			return map[string]string{"taken": t.Content}, nil
		}
		if err != nil {
			return nil, bad(err.Error())
		}
		p.S.Event("info", "sieć", "%s skierował(a) %s na %s", u.Name, d, in.IP)
		return nil, nil
	})
	handle(p, "POST /api/setup/https", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Domain string }) (any, error) {
		if p.Front == nil {
			return nil, bad("Niedostępne.")
		}
		if in.Domain != "" {
			d, err := p.ownDomain(in.Domain)
			if err != nil {
				return nil, err
			}
			in.Domain = d
		}
		if err := p.Front.SetHTTPS(in.Domain); err != nil {
			return nil, bad(err.Error())
		}
		p.S.Event("info", "sieć", "%s zmienił(a) własny HTTPS: %q", u.Name, in.Domain)
		return nil, nil
	})
	handle(p, "POST /api/setup/proxy", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ IPs []string }) (any, error) {
		if p.Front == nil {
			return nil, bad("Niedostępne.")
		}
		for _, x := range in.IPs {
			if nodes.Scope(x) != nodes.Private {
				return nil, bad(x + ": zaufane proxy musi mieć adres z sieci prywatnej.")
			}
		}
		if err := p.Front.SetProxies(in.IPs); err != nil {
			return nil, bad(err.Error())
		}
		p.S.Event("warn", "sieć", "%s zmienił(a) zaufane proxy: %s", u.Name, strings.Join(in.IPs, ", "))
		return nil, nil
	})
	// check pyta inny serwer, co widzi pod domeną, i zapisuje działające adresy.
	handle(p, "POST /api/setup/check", "admin", func(w http.ResponseWriter, r *http.Request, u *store.User, in struct{ Domain, IP string }) (any, error) {
		d, err := p.ownDomain(in.Domain)
		if err != nil {
			return nil, err
		}
		ctx, f := context.WithTimeout(r.Context(), 40*time.Second)
		defer f()
		x, err := p.C.ProbeMe(ctx, d, in.IP, []int{443, 80})
		if err != nil {
			return nil, err
		}
		ok := strings.HasPrefix(x.Addr.S3, "https://")
		if ok {
			var a store.Addr
			p.S.Get(store.KAddr, p.S.Node, &a)
			n := x.Addr
			// Usługi, których sprawdzenie teraz nie objęło, zostają jak były.
			for _, y := range []struct{ to, from *string }{{&n.Panel, &a.Panel}, {&n.DAV, &a.DAV}, {&n.SFTP, &a.SFTP}, {&n.FTP, &a.FTP}} {
				if *y.to == "" && a.Domain == d {
					*y.to = *y.from
				}
			}
			if n != a {
				if err := p.S.Put(store.Write{Kind: store.KAddr, Key: p.S.Node, Doc: n}); err != nil {
					return nil, err
				}
				p.S.Event("info", "sieć", "serwer jest dostępny pod %s", n.S3)
			}
		}
		out := map[string]any{"ok": ok, "by": x.By, "addr": x.Addr, "notes": x.Notes, "error": x.Error, "open": x.Open, "stranger": guard.Stranger()}
		if p.Front != nil {
			_, _, e := p.Front.State()
			out["https_err"] = e
		}
		return out, nil
	})
	// ready: czy baza po dołączeniu zdążyła już pobrać konta.
	handle(p, "GET /api/ready", "", func(w http.ResponseWriter, r *http.Request, _ *store.User, _ none) (any, error) {
		us, err := store.All[store.User](p.S, store.KUser)
		return map[string]bool{"ready": len(us) > 0}, err
	})
}

// inviteAddrs to adresy, pod którymi nowy serwer znajdzie ten: VPN i 443.
func (p *Panel) inviteAddrs() []string { return slices.Clip(p.C.MyAddrs()) }
