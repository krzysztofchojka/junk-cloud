package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/nodes"
	"junkcloud/internal/store"
)

func join(cfg, name, data, extra string) error {
	if name == "" {
		return errors.New("podaj -name")
	}
	if _, err := os.Stat(filepath.Join(data, "secret.json")); err == nil {
		return fmt.Errorf("w %s jest już node", data)
	}
	var ips []string
	for _, a := range strings.Split(extra, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		if ip := net.ParseIP(a); ip == nil || ip.IsUnspecified() || ip.IsLoopback() {
			return fmt.Errorf("-listen: %q to nie adres IP tego serwera", a)
		}
		ips = append(ips, a)
	}
	where, err := line("Adres panelu dowolnego serwera (np. https://cloud.example.com) albo token: ")
	if err != nil {
		return err
	}
	toks, site := []string{where}, ""
	if !strings.HasPrefix(where, "jc1.") {
		if toks, site, err = askPanel(where); err != nil {
			return err
		}
	}
	ips, err = enter(cfg, name, data, site, ips, true, toks)
	if err != nil {
		return err
	}
	fmt.Println("Dołączono do sieci. Konta, dyski sieciowe, buckety i klucze pobiorą się same po starcie usługi.")
	if len(ips) > 0 {
		fmt.Printf("Panel tego serwera: http://%s\n", net.JoinHostPort(ips[0], "7772"))
	} else {
		fmt.Println("Usługi słuchają tylko na 127.0.0.1; adresy zmienisz w", cfg)
	}
	return nil
}

// enter dołącza do sieci jednym z tokenów i zakłada node. auto dopisuje adres
// w VPN lub sieci lokalnej, przez który poszło połączenie. Zwraca adresy usług.
func enter(cfg, name, data, site string, ips []string, auto bool, toks []string) ([]string, error) {
	sec := &secrets{Seed: cluster.NewKey()}
	id, err := cluster.LoadIdentity(sec.Seed)
	if err != nil {
		return nil, err
	}
	var r *cluster.JoinReply
	var t *cluster.Token
	var errs []error
	for _, tok := range toks { // ten sam token, różne adresy zapraszającego
		if r, t, err = cluster.Join(context.Background(), id, tok, store.Node{Name: name}); err == nil {
			break
		}
		errs = append(errs, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w\nNowy serwer musi widzieć tamten: przez jego domenę z HTTPS albo przez VPN", errors.Join(errs...))
	}
	sec.Key = r.Key
	for _, n := range r.Nodes { // przy tokenie: wspólna strona panelu jak u reszty
		if site == "" {
			site = n.Svc.Site
		}
	}
	// Adres w VPN albo sieci lokalnej, z którego widać resztę, od razu trafia do
	// ustawień. Publicznego nie wpisujemy: S3 i panel nie mają jeszcze HTTPS.
	if auto && r.Local != nil && nodes.Scope(r.Local.String()) == nodes.Private && !r.Local.IsLinkLocalUnicast() {
		l := []string{r.Local.String()}
		for _, a := range ips {
			if a != l[0] {
				l = append(l, a)
			}
		}
		ips = l
	}
	err = create(cfg, name, data, site, ips, sec, func(s *store.Store, _ *cluster.Identity) error {
		// Adres zapraszającego zostaje lokalnie, zanim dotrze reszta bazy.
		b, err := json.Marshal(r.Nodes) // żeby od razu przyjąć połączenia od wszystkich
		if err != nil {
			return err
		}
		return errors.Join(s.LocalSet("nodes", b), s.LocalSet("full", []byte("0")), s.LocalSet("bootstrap", []byte(t.FP+" "+t.Addr)))
	})
	if err != nil {
		return nil, err
	}
	return ips, nil
}

// panelURL uzupełnia adres i nie pozwala wysłać hasła otwartym tekstem w internet.
func panelURL(s string) (string, error) {
	if !strings.Contains(s, "://") {
		h, _, err := net.SplitHostPort(s)
		if err != nil {
			h = s
		}
		if nodes.Scope(h) == nodes.Public {
			s = "https://" + s
		} else {
			s = "http://" + s
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("to nie jest adres panelu ani token")
	}
	if u.Scheme == "http" && nodes.Scope(u.Hostname()) == nodes.Public {
		return "", errors.New("hasło poszłoby otwartym tekstem: użyj https:// albo adresu IP w VPN")
	}
	return u.Scheme + "://" + u.Host, nil
}

// panels zwraca adresy, pod którymi szukać API panelu. Wspólna strona na
// Cloudflare sama API nie ma, ale zna serwery, które je mają. Bez niej podaje
// się adres serwera: publiczny (panel jest wtedy pod /-/panel/) albo port panelu.
func panels(base string) []string {
	var o []string
	for _, path := range []string{"/nodes.json", "/-/v1/nodes"} {
		d, err := directory(base, path)
		if err != nil {
			continue
		}
		for _, n := range d.Nodes {
			if u, err := url.Parse(n.API); err == nil && u.Scheme == "https" {
				o = append(o, n.API)
			}
		}
		if len(o) > 0 {
			return o
		}
	}
	return []string{base + "/", base + "/-/panel/"}
}

type joinAnswer struct {
	Error  string   `json:"error"`
	Need   bool     `json:"need_code"`
	Tokens []string `json:"tokens"`
	Site   string   `json:"site"`
}

// askJoin prosi kolejne serwery o zaproszenie. Następny pyta tylko wtedy, gdy
// poprzedni nie działa albo sam nie przyjmuje połączeń (HTTP 400).
func askJoin(urls []string, in any) (r joinAnswer, err error) {
	c := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	b, _ := json.Marshal(in)
	var said error // odpowiedź samego panelu mówi więcej niż błąd następnego adresu
	defer func() {
		if err != nil && said != nil {
			err = said
		}
	}()
	for _, u := range urls {
		var q *http.Request
		if q, err = http.NewRequest("POST", u+"api/join", bytes.NewReader(b)); err != nil {
			return r, err
		}
		q.Header.Set("X-JC", "1")
		q.Header.Set("Content-Type", "application/json")
		var rs *http.Response
		if rs, err = c.Do(q); err != nil {
			continue
		}
		r = joinAnswer{}
		e := json.NewDecoder(io.LimitReader(rs.Body, 1<<20)).Decode(&r)
		rs.Body.Close()
		switch {
		case e != nil:
			err = fmt.Errorf("pod %s nie odpowiada panel junk-cloud (HTTP %d)", u, rs.StatusCode)
		case r.Error != "" && rs.StatusCode == 400:
			err = errors.New(r.Error)
			said = err
		case r.Error != "":
			return r, errors.New(r.Error)
		default:
			return r, nil
		}
	}
	return r, err
}

func askPanel(where string) (toks []string, site string, err error) {
	base, err := panelURL(where)
	if err != nil {
		return nil, "", err
	}
	urls := panels(base)
	var in struct{ User, Pass, Code string }
	if in.User, err = line("Konto administratora: "); err != nil {
		return nil, "", err
	}
	if in.Pass, err = ask("Hasło: "); err != nil {
		return nil, "", err
	}
	for range 2 {
		r, err := askJoin(urls, in)
		switch {
		case err != nil:
			return nil, "", err
		case len(r.Tokens) > 0:
			return r.Tokens, r.Site, nil
		case !r.Need || in.Code != "":
			return nil, "", errors.New("nieoczekiwana odpowiedź panelu")
		}
		if in.Code, err = line("Kod 2FA: "); err != nil {
			return nil, "", err
		}
	}
	return nil, "", errors.New("panel nie przyjął kodu 2FA")
}
