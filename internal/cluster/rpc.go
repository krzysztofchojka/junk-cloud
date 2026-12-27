package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

// ackHeader: do którego numeru odbiorca ma już dziennik nadawcy.
const ackHeader = "X-JC-Have"

// handler obsługuje żądania uwierzytelnionego node'a.
func (c *Cluster) handler(from string) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(c.me()) })
	m.HandleFunc("POST /poke", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		if p := c.peers[from]; p != nil {
			select {
			case p.poke <- struct{}{}:
			default:
			}
		}
		c.mu.Unlock()
	})
	m.HandleFunc("POST /push", func(w http.ResponseWriter, r *http.Request) {
		var recs []store.Rec
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<20)).Decode(&recs); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		ok, fresh, err := c.S.ApplyPush(recs)
		if errors.Is(err, store.ErrFuture) {
			c.future(recs[0].Node)
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set(ackHeader, strconv.FormatInt(c.S.Have(from), 10))
		if fresh {
			c.Broadcast(recs, from) // dla node'ów, których nadawca nie widzi
		}
		if !ok {
			last := recs[len(recs)-1]
			go c.pullIfBehind(c.ctx, from, map[string]int64{last.Node: last.Seq})
		}
	})
	m.HandleFunc("POST /since", func(w http.ResponseWriter, r *http.Request) {
		have := map[string]int64{}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&have); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		e := json.NewEncoder(w)
		vec, err := c.S.Since(r.Context(), have, func(x store.Rec) error { return e.Encode(x) })
		if err == nil { // brak wektora na końcu = odbiorca odrzuci całość
			e.Encode(map[string]any{"vec": vec})
		}
	})
	m.HandleFunc("GET /chunk/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if len(id) != 32 {
			http.NotFound(w, r)
			return
		}
		f, n, err := c.E.ServeSealed(id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		io.Copy(w, f)
	})
	m.HandleFunc("/p/{id}/{op}", c.serveProvider)
	if c.Up != nil {
		m.Handle("POST /update", c.Up)
	}
	m.HandleFunc("POST /probe", func(w http.ResponseWriter, r *http.Request) { c.serveProbe(from, w, r) })
	m.HandleFunc("/relay/{id}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		s := c.session(id, "data", false)
		if s == nil || strings.HasPrefix(r.PathValue("rest"), "relay/") {
			http.Error(w, "node nieosiągalny", http.StatusBadGateway)
			return
		}
		u := "http://node/" + r.PathValue("rest")
		if r.URL.RawQuery != "" {
			u += "?" + r.URL.RawQuery
		}
		rq, err := http.NewRequestWithContext(r.Context(), r.Method, u, r.Body)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		rq.ContentLength = r.ContentLength
		rs, err := s.hc.Do(rq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer rs.Body.Close()
		if rs.ContentLength >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(rs.ContentLength, 10))
		}
		w.WriteHeader(rs.StatusCode)
		io.Copy(w, rs.Body)
	})
	return m
}

func fail(w http.ResponseWriter, err error) {
	code := 502
	switch {
	case errors.Is(err, provider.ErrNotExist):
		code = http.StatusNotFound
	case errors.Is(err, provider.ErrFull):
		code = http.StatusInsufficientStorage
	}
	http.Error(w, err.Error(), code)
}

func (c *Cluster) serveProvider(w http.ResponseWriter, r *http.Request) {
	p, err := c.E.LocalDriver(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	blob := q.Get("blob")
	switch r.PathValue("op") {
	case "put":
		// Ciało jest jednorazowe; ponowienie robi nadawca.
		used := false
		_, err = p.Put(r.Context(), blob, r.ContentLength, func() (io.ReadCloser, error) {
			if used {
				return nil, errors.New("ponowienie wymaga nowego żądania")
			}
			used = true
			return r.Body, nil
		})
	case "get":
		off, _ := strconv.ParseInt(q.Get("off"), 10, 64)
		n, _ := strconv.ParseInt(q.Get("n"), 10, 64)
		var b io.ReadCloser
		if b, err = p.Get(r.Context(), blob, "", off, n); err == nil {
			defer b.Close()
			if _, err := io.Copy(w, b); err != nil {
				panic(http.ErrAbortHandler) // zerwij, żeby ucięcie było widoczne
			}
			return
		}
	case "delete":
		err = p.Delete(r.Context(), blob, "")
	case "list":
		var l []string
		if l, err = p.List(r.Context(), blob); err == nil {
			json.NewEncoder(w).Encode(l)
			return
		}
	case "ping":
		if err = p.Ping(r.Context()); err == nil {
			json.NewEncoder(w).Encode(p.Health().Usage)
			return
		}
	default:
		err = provider.ErrNotExist
	}
	if err != nil {
		fail(w, err)
	}
}

// remote to dysk lokalny innego node'a.
type remote struct {
	c        *Cluster
	node, id string
}

func (c *Cluster) Driver(node, id string) provider.Driver { return &remote{c, node, id} }

func (r *remote) call(ctx context.Context, m, op, blob, extra string, body io.Reader, size int64) (*http.Response, error) {
	return r.c.call(ctx, r.node, "data", m, "/p/"+r.id+"/"+op+"?blob="+url.QueryEscape(blob)+extra, body, size)
}

func (r *remote) Put(ctx context.Context, blob string, size int64, body provider.Body) (string, error) {
	b, err := body()
	if err != nil {
		return "", err
	}
	defer b.Close()
	rs, err := r.call(ctx, "PUT", "put", blob, "", b, size)
	if err != nil {
		return "", err
	}
	return "", rs.Body.Close()
}

func (r *remote) Get(ctx context.Context, blob, _ string, off, n int64) (io.ReadCloser, error) {
	rs, err := r.call(ctx, "GET", "get", blob, fmt.Sprintf("&off=%d&n=%d", off, n), nil, 0)
	if err != nil {
		return nil, err
	}
	// Druga strona może być cudza: nie przyjmujemy więcej, niż prosiliśmy.
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(rs.Body, n), rs.Body}, nil
}

func (r *remote) Delete(ctx context.Context, blob, _ string) error {
	rs, err := r.call(ctx, "POST", "delete", blob, "", nil, 0)
	if err != nil {
		return err
	}
	return rs.Body.Close()
}

func (r *remote) List(ctx context.Context, dir string) (l []string, err error) {
	rs, err := r.call(ctx, "GET", "list", dir, "", nil, 0)
	if err != nil {
		return nil, err
	}
	defer rs.Body.Close()
	return l, json.NewDecoder(io.LimitReader(rs.Body, 64<<20)).Decode(&l)
}

func (r *remote) Ping(ctx context.Context) (u provider.Usage, err error) {
	rs, err := r.call(ctx, "GET", "ping", "", "", nil, 0)
	if err != nil {
		return u, err
	}
	defer rs.Body.Close()
	return u, json.NewDecoder(io.LimitReader(rs.Body, 4<<10)).Decode(&u)
}

type joinReq struct {
	Secret string     `json:"secret"`
	Node   store.Node `json:"node"`
}

type JoinReply struct {
	Error string       `json:"error,omitempty"`
	Key   []byte       `json:"key"`
	Nodes []store.Node `json:"nodes"`
	Local net.IP       `json:"-"` // nasz adres w sieci, przez którą poszło połączenie
}

type invite struct {
	Hash    string `json:"h"`
	Expires int64  `json:"e"`
}

// Invite tworzy jednorazowy token. addr to adres sieci widoczny dla nowego node'a.
func (c *Cluster) Invite(addr string) (string, error) {
	s := crypt.ID()
	h := sha256.Sum256([]byte(s))
	b, _ := json.Marshal(invite{hex.EncodeToString(h[:]), time.Now().Add(time.Hour).UnixMilli()})
	return Token{addr, c.ID.FP, s}.String(), c.S.LocalSet("invite", b)
}

func (c *Cluster) serveJoin(t *tls.Conn, fp string) error {
	defer t.Close()
	t.SetDeadline(time.Now().Add(20 * time.Second))
	var q joinReq
	if err := json.NewDecoder(io.LimitReader(t, 64<<10)).Decode(&q); err != nil {
		return err
	}
	deny := func(m string) error {
		json.NewEncoder(t).Encode(JoinReply{Error: m})
		c.S.Event("warn", "sieć", "odrzucone dołączenie z %s: %s", t.RemoteAddr(), m)
		return nil
	}
	c.pullMu.Lock() // jeden na raz, żeby token nie zadziałał dwukrotnie
	defer c.pullMu.Unlock()
	var i invite
	b, err := c.S.LocalGet("invite")
	if err != nil || json.Unmarshal(b, &i) != nil || time.Now().UnixMilli() > i.Expires {
		return deny("brak ważnego zaproszenia")
	}
	h := sha256.Sum256([]byte(q.Secret))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h[:])), []byte(i.Hash)) != 1 {
		return deny("zły token")
	}
	for id, n := range c.nodes() {
		if n.Name == q.Node.Name && id != fp[:32] {
			return deny("nazwa node'a jest już zajęta")
		}
	}
	if err := c.S.LocalSet("invite", []byte("{}")); err != nil {
		return err
	}
	n := q.Node
	n.ID, n.Cert, n.Revoked = fp[:32], fp, false
	if err := c.S.Put(store.Write{Kind: store.KNode, Key: n.ID, Doc: n}); err != nil {
		return err
	}
	c.S.Event("info", "sieć", "nowy node: %s", n.Name)
	r := JoinReply{Key: c.Key}
	for _, x := range c.nodes() {
		r.Nodes = append(r.Nodes, x)
	}
	return json.NewEncoder(t).Encode(r)
}

// Join wysyła zaproszenie i odbiera klucz klastra oraz listę node'ów.
func Join(ctx context.Context, id *Identity, tok string, me store.Node) (*JoinReply, *Token, error) {
	t, err := ParseToken(tok)
	if err != nil {
		return nil, nil, err
	}
	var conn *tls.Conn
	var errs []error
	for _, a := range strings.Split(t.Addr, ",") {
		if conn, err = (&Cluster{ID: id}).dialTLS(ctx, t.FP, a, "join"); err == nil {
			t.Addr = a // ten zadziałał, więc zostanie zapamiętany
			break
		}
		errs = append(errs, fmt.Errorf("połączenie z %s: %w", a, err))
	}
	if err != nil {
		return nil, nil, errors.Join(errs...)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	if err := json.NewEncoder(conn).Encode(joinReq{t.Secret, me}); err != nil {
		return nil, nil, err
	}
	var r JoinReply
	if err := json.NewDecoder(io.LimitReader(conn, 4<<20)).Decode(&r); err != nil {
		return nil, nil, err
	}
	if r.Error != "" {
		return nil, nil, errors.New(r.Error)
	}
	if a, ok := conn.LocalAddr().(*net.TCPAddr); ok {
		r.Local = a.IP
	}
	return &r, &t, nil
}
