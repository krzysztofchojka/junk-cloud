// Package dns zakłada rekordy domen serwerów w Cloudflare.
package dns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"junkcloud/internal/nodes"
)

type Cloudflare struct {
	Token string
	Base  string // puste = prawdziwe API
}

// Taken: pod nazwą jest już inny rekord; nadpisanie wymaga zgody.
type Taken struct{ Name, Content string }

func (t Taken) Error() string { return fmt.Sprintf("%s ma już rekord %s", t.Name, t.Content) }

func (c Cloudflare) call(ctx context.Context, method, path string, in, out any) error {
	base := c.Base
	if base == "" {
		base = "https://api.cloudflare.com/client/v4"
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ctx, f := context.WithTimeout(ctx, 15*time.Second)
	defer f()
	r, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+c.Token)
	r.Header.Set("Content-Type", "application/json")
	rs, err := http.DefaultClient.Do(r)
	if err != nil {
		return fmt.Errorf("Cloudflare nie odpowiada: %w", err)
	}
	defer rs.Body.Close()
	var a struct {
		Success bool
		Errors  []struct {
			Code    int
			Message string
		}
		Result json.RawMessage
	}
	if err := json.NewDecoder(io.LimitReader(rs.Body, 4<<20)).Decode(&a); err != nil {
		return fmt.Errorf("Cloudflare: HTTP %d", rs.StatusCode)
	}
	if !a.Success {
		switch rs.StatusCode {
		case 400, 401:
			if method == "GET" {
				return errors.New("Cloudflare nie zna tego tokenu. Sprawdź, czy skopiował się cały.")
			}
		case 403:
			return errors.New("token nie ma uprawnienia Zone → DNS → Edit dla tej domeny")
		}
		m := []string{}
		for _, e := range a.Errors {
			m = append(m, e.Message)
		}
		return fmt.Errorf("Cloudflare: %s (HTTP %d)", strings.Join(m, "; "), rs.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(a.Result, out)
}

type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Zone znajduje strefę, w której leży nazwa: najdłuższą pasującą.
func (c Cloudflare) Zone(ctx context.Context, name string) (z Zone, err error) {
	for n := name; strings.Contains(n, "."); _, n, _ = strings.Cut(n, ".") {
		var l []Zone
		if err := c.call(ctx, "GET", "/zones?name="+url.QueryEscape(n), nil, &l); err != nil {
			return z, err
		}
		if len(l) > 0 {
			return l[0], nil
		}
	}
	return z, fmt.Errorf("token nie widzi w Cloudflare domeny, do której należy %s", name)
}

type Record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
}

// Check potwierdza, że token widzi strefę i jej rekordy.
func (c Cloudflare) Check(ctx context.Context, name string) (Zone, error) {
	z, err := c.Zone(ctx, name)
	if err == nil {
		err = c.call(ctx, "GET", "/zones/"+z.ID+"/dns_records?per_page=1", nil, nil)
	}
	return z, err
}

// Set kieruje nazwę na publiczny adres IP, bez pośrednika Cloudflare: ten
// ogranicza wielkość plików i psuje pomiar opóźnienia. Cudzego rekordu nie
// zmienia bez replace.
func (c Cloudflare) Set(ctx context.Context, name, ip string, replace bool) error {
	a, err := netip.ParseAddr(ip)
	if err != nil || nodes.Scope(ip) != nodes.Public {
		return fmt.Errorf("%q to nie jest publiczny adres IP", ip)
	}
	kind := "A"
	if a.Is6() {
		kind = "AAAA"
	}
	z, err := c.Zone(ctx, name)
	if err != nil {
		return err
	}
	var l []Record
	if err := c.call(ctx, "GET", "/zones/"+z.ID+"/dns_records?per_page=100&name="+url.QueryEscape(name), nil, &l); err != nil {
		return err
	}
	want := Record{Type: kind, Name: name, Content: ip, TTL: 1, Comment: "junk-cloud"}
	var same []Record
	for _, r := range l {
		switch r.Type {
		case "CNAME":
			return fmt.Errorf("%s ma w Cloudflare rekord CNAME (%s). Usuń go ręcznie albo wybierz inną nazwę.", name, r.Content)
		case "A", "AAAA":
			// Stary adres drugiego rodzaju kierowałby część ruchu gdzie indziej.
			if r.Type != kind && !replace {
				return Taken{name, r.Type + " " + r.Content}
			}
			same = append(same, r)
		}
	}
	id := ""
	for _, r := range same {
		if r.Type == kind && r.Content == ip {
			id = r.ID
			if !r.Proxied && len(same) == 1 {
				return nil
			}
		}
	}
	if len(same) > 0 && !replace && (id == "" || len(same) > 1) {
		return Taken{name, same[0].Type + " " + same[0].Content}
	}
	for _, r := range same {
		if id == "" && r.Type == kind {
			id = r.ID
		}
		if r.ID != id {
			if err := c.call(ctx, "DELETE", "/zones/"+z.ID+"/dns_records/"+r.ID, nil, nil); err != nil {
				return err
			}
		}
	}
	if id != "" {
		return c.call(ctx, "PUT", "/zones/"+z.ID+"/dns_records/"+id, want, nil)
	}
	return c.call(ctx, "POST", "/zones/"+z.ID+"/dns_records", want, nil)
}

// PublicIP mówi, z jakiego adresu IPv4 ten serwer wychodzi w internet.
func PublicIP(ctx context.Context) (string, error) {
	ctx, f := context.WithTimeout(ctx, 6*time.Second)
	defer f()
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	t.DialContext = dial4
	r, err := http.NewRequestWithContext(ctx, "GET", "https://cloudflare.com/cdn-cgi/trace", nil)
	if err != nil {
		return "", err
	}
	rs, err := (&http.Client{Transport: t}).Do(r)
	if err != nil {
		return "", err
	}
	defer rs.Body.Close()
	b, err := io.ReadAll(io.LimitReader(rs.Body, 4096))
	for l := range strings.SplitSeq(string(b), "\n") {
		if ip, ok := strings.CutPrefix(l, "ip="); ok && nodes.Scope(ip) == nodes.Public {
			return ip, nil
		}
	}
	return "", errors.Join(err, errors.New("nie udało się ustalić publicznego adresu"))
}
