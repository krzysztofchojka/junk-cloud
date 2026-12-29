package s3api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/nodes"
	"junkcloud/internal/store"
)

// Własne API pod /-/, obok S3. Bucket nie może się tak nazywać, więc nic nie
// zasłania.

var (
	errPlain = &apiErr{403, "InsecureTransport", "Hasło w Basic wymaga HTTPS; bez niego podpisz zapytanie (AWS SigV4)"}
	errAnon  = &apiErr{401, "AccessDenied", "Podaj klucz S3: Basic albo podpis AWS SigV4"}
)

// safe: zapytanie przyszło przez HTTPS albo z sieci prywatnej.
func safe(r *http.Request) bool {
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		return p == "https"
	}
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	// Zapytanie do domeny z 127.0.0.1 przysłało proxy, które nie powiedziało,
	// czy klient miał HTTPS.
	return r.TLS != nil || nodes.Scope(h) == nodes.Private || onHost(r)
}

// onHost: klient działa na tym samym komputerze i łączy się bez proxy.
func onHost(r *http.Request) bool {
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return nodes.Scope(h) == nodes.Local && nodes.Scope(host) == nodes.Local
}

// login przyjmuje podpis S3 (także link podpisany) albo Basic.
func (s *Server) login(r *http.Request) (*store.S3Key, *sigInfo, error) {
	id, pass, basic := r.BasicAuth()
	var sig *sigInfo
	if !basic {
		var ae *apiErr
		if sig, ae = parseSig(r); ae != nil {
			return nil, nil, ae
		}
		id = sig.keyID
	}
	k, err := Key(s.E, id)
	if err != nil {
		return nil, nil, errKey
	}
	var secret string
	if err := s.E.Unseal(k.Secret, SecretAAD(k.ID), &secret); err != nil {
		return nil, nil, err
	}
	if basic {
		if subtle.ConstantTimeCompare([]byte(secret), []byte(pass)) != 1 {
			return nil, nil, errKey
		}
	} else if !sig.verify(r, secret) {
		return nil, nil, errSig
	}
	if !k.For("s3") {
		return nil, nil, &apiErr{403, "AccessDenied", "To dostęp do usługi " + k.Kind + ", nie do S3. Utwórz w panelu dostęp S3."}
	}
	if !Active(k) {
		return nil, nil, &apiErr{403, "AccessDenied", "Klucz wygasł albo jest wstrzymany"}
	}
	return k, sig, nil
}

// panel przekazuje /-/panel/ do panelu. Pliki HTML z bucketów mają ten sam
// host, ale CSP "sandbox" (objectOp) odcina je od ciasteczek i API panelu.
func (s *Server) panel(w http.ResponseWriter, r *http.Request) bool {
	const dir = nodes.PanelPath
	switch {
	case r.URL.Path+"/" == dir:
		http.Redirect(w, r, dir, http.StatusFound)
	case !strings.HasPrefix(r.URL.Path, dir):
		return false
	case !safe(r):
		http.Error(w, "Panel działa tylko przez HTTPS.", http.StatusForbidden)
	default:
		http.StripPrefix(strings.TrimSuffix(dir, "/"), s.Panel).ServeHTTP(w, r)
	}
	return true
}

// Extra obsługuje adresy /-/…; service to nazwa usługi, która je wystawia.
func (s *Server) Extra(service string, w http.ResponseWriter, r *http.Request) {
	cors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(204)
		return
	}
	switch r.URL.Path {
	case "/-/health":
		if !s.E.S.Full() {
			http.Error(w, engine.ErrPart.Error(), http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
		return
	case "/-/ping":
		nodes.Ping(s.E.S, service, w)
		return
	case "/-/v1/nodes":
		if s.Site == "" || r.Method != http.MethodGet {
			break
		}
		d, err := nodes.List(s.E.S, s.E.Peers.Online(), s.Site)
		if err != nil {
			http.Error(w, "Błąd wewnętrzny", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=30")
		json.NewEncoder(w).Encode(d)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	err := func() error {
		if r.Method != http.MethodGet {
			return &apiErr{405, "MethodNotAllowed", "To API obsługuje tylko GET"}
		}
		if _, _, basic := r.BasicAuth(); basic && !safe(r) {
			return errPlain
		} else if !basic && r.Header.Get("Authorization") == "" && r.URL.Query().Get("X-Amz-Signature") == "" {
			return errAnon
		}
		k, _, err := s.login(r)
		if err != nil {
			return err
		}
		switch r.URL.Path {
		case "/-/v1/endpoints":
			return s.endpoints(w, r, k)
		case "/-/v1/speed":
			return s.speed(w, r)
		}
		return &apiErr{404, "NotFound", "Nie ma takiego adresu API"}
	}()
	if err == nil {
		return
	}
	var a *apiErr
	if !errors.As(err, &a) {
		a = &apiErr{500, "InternalError", "Błąd wewnętrzny"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.Status)
	json.NewEncoder(w).Encode(map[string]string{"code": a.Code, "error": a.Msg})
}

type Endpoint struct {
	Node     string `json:"node"`
	Name     string `json:"name"`
	Location string `json:"location,omitempty"`
	This     bool   `json:"this"` // node, który odpowiada na to zapytanie
	// LocalPercent: jaka część bucketu leży na dyskach tego node'a.
	LocalPercent *int                   `json:"local_percent,omitempty"`
	URLs         map[string][]nodes.URL `json:"urls"`
}

func (s *Server) endpoints(w http.ResponseWriter, r *http.Request, k *store.S3Key) error {
	bn := r.URL.Query().Get("bucket")
	var share []string
	var local map[string]int64
	var total int64
	if bn != "" {
		if !Allowed(k, bn) {
			return errDenied
		}
		b, err := s.E.Bucket(bn)
		if err != nil {
			return errNoBucket
		}
		share = b.Share
		if local, total, err = s.localBytes(bn); err != nil {
			return err
		}
	}
	ns, err := store.All[store.Node](s.E.S, store.KNode)
	if err != nil {
		return err
	}
	as, err := store.All[store.Addr](s.E.S, store.KAddr)
	if err != nil {
		return err
	}
	on := append(s.E.Peers.Online(), s.E.S.Node)
	same := onHost(r) // tylko wtedy 127.0.0.1 ma sens
	out := []Endpoint{}
	for id, n := range ns {
		if n.Revoked || !slices.Contains(on, id) {
			continue
		}
		e := Endpoint{Node: id, Name: n.Name, Location: n.Location, This: id == s.E.S.Node, URLs: map[string][]nodes.URL{}}
		for svc, l := range nodes.URLs(n, as[id]) {
			if svc == "panel" || svc != "s3" && !slices.Contains(share, svc) {
				continue
			}
			l = slices.DeleteFunc(l, func(u nodes.URL) bool { return u.Scope == nodes.Local && !(same && e.This) })
			if k.Friend { // adresy z sieci właściciela nie są dla niego
				l = nodes.Outside(l)
			}
			if len(l) > 0 {
				e.URLs[svc] = l
			}
		}
		if len(e.URLs) == 0 {
			continue
		}
		if bn != "" {
			p := 0
			if total > 0 {
				p = int(math.Floor(float64(local[id]) / float64(total) * 100))
			}
			e.LocalPercent = &p
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.LocalPercent != nil && *a.LocalPercent != *b.LocalPercent {
			return *a.LocalPercent > *b.LocalPercent
		}
		if a.This != b.This {
			return a.This
		}
		return a.Name < b.Name
	})
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{"bucket": bn, "endpoints": out})
}

// localBytes liczy, ile bajtów bucketu leży na dyskach każdego node'a.
func (s *Server) localBytes(b string) (map[string]int64, int64, error) {
	ps, e1 := store.All[store.Provider](s.E.S, store.KProvider)
	sets, e2 := s.E.S.Cover(b)
	if err := errors.Join(e1, e2); err != nil {
		return nil, 0, err
	}
	disks := map[string][]string{}
	for id, p := range ps {
		if p.Node != "" && p.State != "dead" {
			disks[p.Node] = append(disks[p.Node], id)
		}
	}
	by, total := map[string]int64{}, int64(0)
	for _, c := range sets {
		total += c.Bytes
		for n, l := range disks {
			if c.On(l) {
				by[n] += c.Bytes
			}
		}
	}
	return by, total, nil
}

const maxSpeed = 32 << 20

var noise = crypt.Random(1 << 20) // nie daje się skompresować po drodze

func (s *Server) speed(w http.ResponseWriter, r *http.Request) error {
	n := 4 << 20
	if v := r.URL.Query().Get("size"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > maxSpeed {
			return &apiErr{400, "InvalidArgument", "size to liczba bajtów od 1 do 33554432"}
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(n))
	for n > 0 {
		b := noise[:min(n, len(noise))]
		if _, err := w.Write(b); err != nil {
			return nil // klient się rozłączył
		}
		n -= len(b)
	}
	return nil
}

// cors pozwala stronom w przeglądarce czytać odpowiedzi. Bezpieczne, bo dostęp
// daje wyłącznie podpis lub hasło w zapytaniu, nigdy ciasteczko.
func cors(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, PUT, POST, DELETE")
	h.Set("Access-Control-Allow-Headers", "*, Authorization")
	h.Set("Access-Control-Expose-Headers", "*")
	h.Set("Access-Control-Max-Age", "3600")
}
