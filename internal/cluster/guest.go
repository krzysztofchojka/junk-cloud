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
	"log"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/hashicorp/yamux"

	"junkcloud/internal/crypt"
	"junkcloud/internal/nodes"
	"junkcloud/internal/store"
)

// Gość (skarbiec) to cudzy komputer, który udostępnia sieci miejsce na dysku.
// Nie jest node'em: nie zna klucza klastra, nie dostaje bazy i nie może o nic
// zapytać poza listą publicznych adresów serwerów. Ma osobny rodzaj rekordu,
// zaproszenia i połączenia, więc nawet starsza wersja serwera go odrzuci,
// zamiast potraktować jak swojego.

const (
	guestJoin = "gjn "
	guestLink = "gst "
	// GuestType to typ dysku leżącego u gościa.
	GuestType   = "guest"
	guestPrefix = "jcg1."
	inviteFor   = 7 * 24 * time.Hour
)

// Peer to serwer, z którym łączy się gość.
type Peer struct {
	FP   string `json:"fp"`
	Addr string `json:"addr"`
}

type guestReq struct {
	Secret string `json:"secret"`
}

// GuestReply to wszystko, co gość dostaje przy dołączaniu.
type GuestReply struct {
	Error    string `json:"error,omitempty"`
	Name     string `json:"name"`     // nazwa dysku nadana przez właściciela
	Provider string `json:"provider"` // ID dysku
	Peers    []Peer `json:"peers"`
}

// GuestHello wysyła gość, a serwer odpowiada GuestNet.
type GuestHello struct {
	Build
	Leaving bool `json:"leaving"`
}

type GuestNet struct {
	Name  string   `json:"name"`
	Peers []Peer   `json:"peers"`
	Gone  []string `json:"gone"` // odłączone serwery: gość przestaje im ufać
}

// DiskReq to prośba skarbca o jego własne dyski: add | leave | stay.
type DiskReq struct {
	Op   string `json:"op"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type DiskReply struct {
	Error string `json:"error,omitempty"`
	Name  string `json:"name,omitempty"` // pełna nazwa w sieci
	Gone  bool   `json:"gone,omitempty"` // pusty dysk zniknął z sieci
}

type guestInvite struct {
	Hash    string `json:"h"`
	Expires int64  `json:"e"`
	Name    string `json:"n"`
	Guest   string `json:"g,omitempty"` // zaproszenie dla znanego już gościa
}

type guestConn struct {
	*sess
	addr  string
	since time.Time
	hello GuestHello

	greeted bool
}

// IsGuestToken rozpoznaje zaproszenie dla gościa.
func IsGuestToken(s string) bool { return strings.HasPrefix(s, guestPrefix) }

func parseGuestToken(s string) (Token, error) {
	if !IsGuestToken(s) {
		return Token{}, errors.New("to nie jest zaproszenie do skarbca")
	}
	return ParseToken("jc1." + strings.TrimPrefix(s, guestPrefix))
}

// InviteGuest tworzy jednorazowe zaproszenie, ważne tydzień. Daje tylko prawo
// do udostępnienia dysku o podanej nazwie. guest != "" łączy ponownie znanego.
func (c *Cluster) InviteGuest(addr, name, guest string) (string, error) {
	c.pullMu.Lock()
	defer c.pullMu.Unlock()
	s := crypt.ID()
	h := sha256.Sum256([]byte(s))
	l := append(c.guestInvites(), guestInvite{hex.EncodeToString(h[:]), time.Now().Add(inviteFor).UnixMilli(), name, guest})
	if len(l) > 20 {
		l = l[len(l)-20:]
	}
	b, _ := json.Marshal(l)
	t := Token{addr, c.ID.FP, s}.String()
	return guestPrefix + strings.TrimPrefix(t, "jc1."), c.S.LocalSet("guest-invites", b)
}

func (c *Cluster) guestInvites() (l []guestInvite) {
	if b, err := c.S.LocalGet("guest-invites"); err == nil {
		json.Unmarshal(b, &l)
	}
	return slices.DeleteFunc(l, func(i guestInvite) bool { return time.Now().UnixMilli() > i.Expires })
}

func (c *Cluster) serveGuestJoin(t *tls.Conn, fp string) error {
	defer t.Close()
	t.SetDeadline(time.Now().Add(20 * time.Second))
	var q guestReq
	if err := json.NewDecoder(io.LimitReader(t, 4<<10)).Decode(&q); err != nil {
		return err
	}
	deny := func(m string) error {
		json.NewEncoder(t).Encode(GuestReply{Error: m})
		c.S.Event("warn", "skarbiec", "odrzucone dołączenie z %s: %s", t.RemoteAddr(), m)
		return nil
	}
	c.pullMu.Lock()
	defer c.pullMu.Unlock()
	h := sha256.Sum256([]byte(q.Secret))
	l := c.guestInvites()
	i := slices.IndexFunc(l, func(i guestInvite) bool {
		return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h[:])), []byte(i.Hash)) == 1
	})
	if i < 0 {
		return deny("zaproszenie wygasło albo zostało już użyte")
	}
	inv, id := l[i], fp[:32]
	if _, ok := c.nodes()[id]; ok {
		return deny("ten komputer jest już serwerem sieci")
	}
	var g store.Guest
	known := c.S.Get(store.KGuest, id, &g) == nil
	if inv.Guest != "" && inv.Guest != id {
		return deny("to zaproszenie jest dla innego skarbca")
	}
	b, _ := json.Marshal(slices.Delete(l, i, i+1))
	if err := c.S.LocalSet("guest-invites", b); err != nil {
		return err
	}
	var ws []store.Write
	var p store.Provider
	if !known || c.S.Get(store.KProvider, g.Provider, &p) != nil {
		p = store.Provider{ID: crypt.ID(), Name: inv.Name, Type: GuestType, Node: id, Params: map[string]string{}}
		g = store.Guest{ID: id, Name: inv.Name, Provider: p.ID, Created: time.Now().UnixMilli()}
		ws = append(ws, store.Write{Kind: store.KProvider, Key: p.ID, Doc: p})
	}
	g.Cert, g.Revoked = fp, false
	if err := c.S.Put(append(ws, store.Write{Kind: store.KGuest, Key: id, Doc: g})...); err != nil {
		return err
	}
	c.S.Event("info", "skarbiec", "dołączył skarbiec %s", g.Name)
	return json.NewEncoder(t).Encode(GuestReply{Name: g.Name, Provider: g.Provider, Peers: c.guestNet().Peers})
}

// guestNet: gość poznaje tylko publiczne adresy, bez adresów VPN i nazw.
func (c *Cluster) guestNet() (g GuestNet) {
	as, _ := store.All[store.Addr](c.S, store.KAddr)
	for id, n := range c.nodes() {
		if n.Revoked {
			g.Gone = append(g.Gone, n.Cert)
		} else if a := nodes.PublicS3(n, as[id]); a != "" {
			g.Peers = append(g.Peers, Peer{n.Cert, a})
		}
	}
	return g
}

func (c *Cluster) guest(fp string) (g store.Guest, ok bool) {
	ok = c.S.Get(store.KGuest, fp[:32], &g) == nil && !g.Revoked && g.Cert == fp
	return
}

func (c *Cluster) acceptGuest(t *tls.Conn, fp, addr string) error {
	g, ok := c.guest(fp)
	if !ok {
		return errors.New("nieznany albo odłączony skarbiec")
	}
	y, err := yamux.Server(t, yconf())
	if err != nil {
		return err
	}
	x := &guestConn{sess: newSess("data", y), addr: addr, since: time.Now()}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return y.Close()
	}
	if c.guests == nil {
		c.guests = map[string][]*guestConn{}
	}
	l := append(c.guests[g.ID], x)
	var extra []*guestConn // uczciwy skarbiec ma jedno połączenie, po zerwaniu chwilowo dwa
	if n := len(l) - 3; n > 0 {
		extra, l = slices.Clone(l[:n]), slices.Clone(l[n:])
	}
	c.guests[g.ID] = l
	c.mu.Unlock()
	for _, o := range extra {
		o.y.Close()
	}
	go c.announce("")
	c.spawn(func() {
		serveMux(c.ctx, y, c.guestHandler(g.ID, x))
		c.mu.Lock()
		c.guests[g.ID] = slices.DeleteFunc(c.guests[g.ID], func(o *guestConn) bool { return o == x })
		if len(c.guests[g.ID]) == 0 {
			delete(c.guests, g.ID)
		}
		c.mu.Unlock()
		if c.ctx.Err() == nil {
			go c.announce("")
		}
	})
	return nil
}

// guestHandler to komplet tego, o co gość może zapytać. Nie dodawać tu niczego,
// co zdradza dane, nazwy albo ustawienia sieci.
func (c *Cluster) guestHandler(id string, x *guestConn) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /hello", func(w http.ResponseWriter, r *http.Request) {
		var q GuestHello
		if json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&q) != nil || len(q.Version)+len(q.Platform) > 80 {
			http.Error(w, "złe dane", 400)
			return
		}
		c.mu.Lock()
		first := !x.greeted
		x.hello, x.greeted = q, true
		c.mu.Unlock()
		var g store.Guest
		if c.S.Get(store.KGuest, id, &g) != nil || g.Revoked {
			http.Error(w, "odłączony", 403)
			return
		}
		if first {
			for _, p := range c.guestDisks(id) {
				go c.E.Wake(p.ID)
			}
		}
		if q.Leaving != g.Leaving && c.calm(id) {
			c.guestLeaving(g, q.Leaving)
		}
		n := c.guestNet()
		n.Name = g.Name
		json.NewEncoder(w).Encode(n)
	})
	m.HandleFunc("POST /disk", func(w http.ResponseWriter, r *http.Request) {
		var q DiskReq
		if json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&q) != nil {
			http.Error(w, "złe dane", 400)
			return
		}
		a, err := c.guestDisk(id, q)
		if err != nil {
			log.Printf("dysk skarbca: %v", err)
			a.Error = "serwer nie zapisał zmiany, spróbuj ponownie"
		}
		json.NewEncoder(w).Encode(a)
	})
	return m
}

const maxGuestDisks = 8

// guestDisks to dyski leżące na komputerze gościa.
func (c *Cluster) guestDisks(id string) (o []store.Provider) {
	ps, _ := store.All[store.Provider](c.S, store.KProvider)
	for _, p := range ps {
		if p.Type == GuestType && p.Node == id {
			o = append(o, p)
		}
	}
	return o
}

// guestDisk dodaje i wycofuje dyski gościa bez zaproszenia: jego klucz jest już
// znany, a nowy dysk i tak nic nie znaczy, dopóki ktoś nie doda go do bucketu.
// Odpowiedzi nie mogą zdradzać nazw ani niczego o cudzych dyskach.
func (c *Cluster) guestDisk(id string, q DiskReq) (a DiskReply, err error) {
	c.pullMu.Lock()
	defer c.pullMu.Unlock()
	var g store.Guest
	if err := c.S.Get(store.KGuest, id, &g); err != nil || g.Revoked {
		return DiskReply{Error: "ten skarbiec jest odłączony"}, nil
	}
	if b, err := hex.DecodeString(q.ID); err != nil || len(b) != 16 || q.ID != strings.ToLower(q.ID) {
		return DiskReply{Error: "złe dane"}, nil
	}
	var p store.Provider
	known := c.S.Get(store.KProvider, q.ID, &p) == nil
	if known && (p.Type != GuestType || p.Node != id) {
		return DiskReply{Error: "złe dane"}, nil
	}
	slow := DiskReply{Error: "za dużo zmian naraz, spróbuj za kilka sekund"}
	switch q.Op {
	case "add":
		if known { // powtórka po zerwanym połączeniu
			return DiskReply{Name: p.Name}, nil
		}
		n := strings.TrimSpace(q.Name)
		if n == "" || len([]rune(n)) > 30 || strings.ContainsFunc(n, unicode.IsControl) {
			return DiskReply{Error: "nazwa dysku: od 1 do 30 znaków"}, nil
		}
		mine := c.guestDisks(id)
		if len(mine) >= maxGuestDisks {
			return DiskReply{Error: fmt.Sprintf("jeden skarbiec może mieć najwyżej %d dysków", maxGuestDisks)}, nil
		}
		ps, err := store.All[store.Provider](c.S, store.KProvider)
		if err != nil {
			return a, err
		}
		us, err := store.All[store.User](c.S, store.KUser)
		if err != nil {
			return a, err
		}
		if !c.calm("disk/" + id) {
			return slow, nil
		}
		base := g.Name + ": " + n
		name := base
		for i := 2; slices.ContainsFunc(slices.Collect(maps.Values(ps)), func(x store.Provider) bool { return x.Name == name }); i++ {
			name = fmt.Sprintf("%s (%d)", base, i)
		}
		p = store.Provider{ID: q.ID, Name: name, Type: GuestType, Node: id, Params: map[string]string{}}
		if g.Leaving {
			p.State = "readonly"
		}
		ws := []store.Write{{Kind: store.KProvider, Key: p.ID, Doc: p}}
		// Kto ma ten skarbiec jako swój, od razu korzysta też z nowego dysku.
		for _, u := range us {
			if u.Role == store.Friend && slices.ContainsFunc(mine, func(m store.Provider) bool { x, _ := u.Grant(m.ID); return x.Own }) {
				u.Grants = append(slices.Clone(u.Grants), store.Grant{Provider: p.ID, Own: true})
				ws = append(ws, store.Write{Kind: store.KUser, Key: u.Name, Doc: u})
			}
		}
		if err := c.S.Put(ws...); err != nil {
			return a, err
		}
		c.S.Event("info", "skarbiec", "%s dodał dysk %s", g.Name, name)
		return DiskReply{Name: name}, nil
	case "leave":
		if !known { // usunięty wcześniej przez właściciela sieci
			return DiskReply{Gone: true}, nil
		}
		if len(c.guestDisks(id)) < 2 {
			return DiskReply{Error: "to ostatni dysk w sieci, użyj „Chcę zakończyć”"}, nil
		}
		busy, err := c.diskUsed(p)
		if err != nil {
			return a, err
		}
		if busy && p.State != "" {
			return DiskReply{Name: p.Name}, nil
		}
		if !c.calm("disk/" + id) {
			return slow, nil
		}
		if busy {
			p.State = "readonly"
			if err := c.S.Put(store.Write{Kind: store.KProvider, Key: p.ID, Doc: p}); err != nil {
				return a, err
			}
			c.S.Event("error", "skarbiec", "znajomy wycofuje dysk %s: usuń go z bucketów, a dane przeniosą się na inne", p.Name)
			return DiskReply{Name: p.Name}, nil
		}
		ws := []store.Write{{Kind: store.KProvider, Key: p.ID}}
		if w, ok := c.NextDisk(g, p.ID); ok {
			ws = append(ws, w)
		}
		if err := c.S.Put(ws...); err != nil {
			return a, err
		}
		c.S.Event("info", "skarbiec", "znajomy wycofał pusty dysk %s", p.Name)
		return DiskReply{Gone: true}, nil
	case "stay":
		if !known {
			return DiskReply{Error: "właściciel sieci usunął już ten dysk"}, nil
		}
		if p.State == "readonly" && !g.Leaving {
			if !c.calm("disk/" + id) {
				return slow, nil
			}
			p.State = ""
			if err := c.S.Put(store.Write{Kind: store.KProvider, Key: p.ID, Doc: p}); err != nil {
				return a, err
			}
			c.S.Event("info", "skarbiec", "dysk %s jednak zostaje", p.Name)
		}
		return DiskReply{Name: p.Name}, nil
	}
	return DiskReply{Error: "złe dane"}, nil
}

// NextDisk: gdy znika główny dysk gościa, jego miejsce zajmuje inny. ok = false,
// gdy nie ma czego zmieniać.
func (c *Cluster) NextDisk(g store.Guest, gone string) (w store.Write, ok bool) {
	if g.Provider != gone {
		return w, false
	}
	for _, p := range c.guestDisks(g.ID) {
		if p.ID != gone {
			g.Provider = p.ID
			return store.Write{Kind: store.KGuest, Key: g.ID, Doc: g}, true
		}
	}
	return w, false
}

func (c *Cluster) diskUsed(p store.Provider) (bool, error) {
	bs, err := store.All[store.Bucket](c.S, store.KBucket)
	if err != nil {
		return false, err
	}
	for _, b := range bs {
		for _, s := range b.Mirror {
			if slices.Contains(s, p.ID) {
				return true, nil
			}
		}
	}
	n, err := c.S.StoredOn(p.ID)
	return n.N > 0 && p.State != "dead", err
}

// calm: ciągłe przełączanie zamiaru odejścia nie zaleje bazy i dziennika.
// Pominięta zmiana wejdzie przy następnym powitaniu.
func (c *Cluster) calm(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flips == nil {
		c.flips = map[string]time.Time{}
	}
	if time.Since(c.flips[id]) < 8*time.Second {
		return false
	}
	c.flips[id] = time.Now()
	return true
}

// guestLeaving: znajomy zapowiada odejście, więc nic nowego tam nie trafia,
// a właściciel ma czas przenieść kopię.
func (c *Cluster) guestLeaving(g store.Guest, on bool) {
	c.pullMu.Lock()
	defer c.pullMu.Unlock()
	g.Leaving = on
	ws := []store.Write{{Kind: store.KGuest, Key: g.ID, Doc: g}}
	for _, p := range c.guestDisks(g.ID) {
		if p.State == "dead" {
			continue
		}
		if p.State = ""; on {
			p.State = "readonly"
		}
		ws = append(ws, store.Write{Kind: store.KProvider, Key: p.ID, Doc: p})
	}
	if c.S.Put(ws...) != nil {
		return
	}
	if on {
		c.S.Event("error", "skarbiec", "%s chce zakończyć współpracę: usuń jego dyski z bucketów, a dane przeniosą się na inne", g.Name)
	} else {
		c.S.Event("info", "skarbiec", "%s jednak zostaje", g.Name)
	}
}

// dropGuests zrywa połączenia odłączonych.
func (c *Cluster) dropGuests() {
	c.mu.Lock()
	var ids []string
	for id := range c.guests {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	for _, id := range ids {
		var g store.Guest
		if c.S.Get(store.KGuest, id, &g) == nil && !g.Revoked {
			continue
		}
		c.mu.Lock()
		l := slices.Clone(c.guests[id])
		c.mu.Unlock()
		for _, x := range l {
			x.y.Close()
		}
	}
}

func (c *Cluster) guestIDs() (o []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.guests {
		o = append(o, id)
	}
	return o
}

// GuestStatus to stan połączeń ze skarbcami; ID → stan.
func (c *Cluster) GuestStatus() map[string]PeerStatus {
	o := map[string]PeerStatus{}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.peers {
		for _, id := range p.hello.Guests {
			o[id] = PeerStatus{ID: id, Online: true, Via: p.id, Build: p.hello.Seen[id]}
		}
	}
	for id, l := range c.guests {
		x := l[len(l)-1]
		o[id] = PeerStatus{ID: id, Online: true, Addr: x.addr, Build: x.hello.Build, Since: x.since.UnixMilli()}
	}
	return o
}

func newSess(kind string, y *yamux.Session) *sess {
	s := &sess{kind: kind, y: y}
	s.hc = &http.Client{Transport: &http.Transport{
		DialContext:         func(context.Context, string, string) (net.Conn, error) { return y.Open() },
		MaxIdleConnsPerHost: 32, IdleConnTimeout: 30 * time.Second, DisableCompression: true,
	}}
	return s
}

func serveMux(ctx context.Context, y *yamux.Session, h http.Handler) {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		select {
		case <-ctx.Done():
			y.Close()
		case <-y.CloseChan():
		}
	}()
	srv.Serve(y)
	srv.Close()
	y.Close()
}

// ---- strona gościa ----

// JoinGuest wymienia zaproszenie na prawo do udostępniania dysku.
func JoinGuest(ctx context.Context, id *Identity, tok string) (*GuestReply, error) {
	t, err := parseGuestToken(strings.TrimSpace(tok))
	if err != nil {
		return nil, err
	}
	var conn *tls.Conn
	var errs []error
	for _, a := range strings.Split(t.Addr, ",") {
		if conn, err = (&Cluster{ID: id}).dialTLS(ctx, t.FP, a, guestJoin); err == nil {
			t.Addr = a
			break
		}
		errs = append(errs, fmt.Errorf("połączenie z %s: %w", a, err))
	}
	if err != nil {
		return nil, errors.Join(errs...)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	if err := json.NewEncoder(conn).Encode(guestReq{t.Secret}); err != nil {
		return nil, err
	}
	var r GuestReply
	if err := json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&r); err != nil {
		return nil, err
	}
	if r.Error != "" {
		return nil, errors.New(r.Error)
	}
	if len(r.Provider) != 32 {
		return nil, errors.New("nieoczekiwana odpowiedź serwera")
	}
	r.Peers = MergePeers([]Peer{{t.FP, t.Addr}}, GuestNet{Peers: r.Peers})
	return &r, nil
}

// MergePeers łączy znane serwery z nową listą i zapomina odłączone.
func MergePeers(old []Peer, n GuestNet) []Peer {
	var o []Peer
	for _, p := range append(slices.Clone(n.Peers), old...) {
		if len(p.FP) == 64 && p.Addr != "" && !slices.Contains(n.Gone, p.FP) && !slices.ContainsFunc(o, func(x Peer) bool { return x.FP == p.FP }) {
			o = append(o, p)
		}
	}
	slices.SortFunc(o, func(a, b Peer) int { return strings.Compare(a.FP, b.FP) })
	return o
}

// Guest utrzymuje połączenia wychodzące ze wszystkimi serwerami sieci.
type Guest struct {
	ID    *Identity
	Disk  http.Handler // operacje na dysku: /p/{dysk}/{op}
	Peers func() []Peer
	Hello func() GuestHello
	OnNet func(from string, n GuestNet)

	mu  sync.Mutex
	on  map[string]time.Time
	ses map[string]*sess
	err map[string]string
}

// AskDisk pyta pierwszy serwer, który odpowie. Powtórka na innym jest bezpieczna.
func (g *Guest) AskDisk(ctx context.Context, q DiskReq) (a DiskReply, err error) {
	g.mu.Lock()
	l := slices.Collect(maps.Values(g.ses))
	g.mu.Unlock()
	err = errors.New("brak połączenia z siecią, spróbuj za chwilę")
	b, _ := json.Marshal(q)
	for _, s := range l {
		x, f := context.WithTimeout(ctx, 15*time.Second)
		var rs *http.Response
		rq, _ := http.NewRequestWithContext(x, "POST", "http://node/disk", strings.NewReader(string(b)))
		if rs, err = s.hc.Do(rq); err == nil {
			switch rs.StatusCode {
			case 200:
				a = DiskReply{}
				err = json.NewDecoder(io.LimitReader(rs.Body, 64<<10)).Decode(&a)
			case 404:
				err = errors.New("serwer sieci ma starszą wersję programu; poproś właściciela o aktualizację")
			default:
				err = fmt.Errorf("serwer sieci odpowiedział HTTP %d", rs.StatusCode)
			}
			rs.Body.Close()
		}
		f()
		if err == nil {
			if a.Error != "" {
				return a, errors.New(a.Error)
			}
			return a, nil
		}
	}
	return a, err
}

// GuestLink to stan połączenia z jednym serwerem.
type GuestLink struct {
	Addr  string `json:"addr"`
	Since int64  `json:"since"` // 0 = brak połączenia
	Error string `json:"error,omitempty"`
}

func (g *Guest) Links() (o []GuestLink) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.Peers() {
		l := GuestLink{Addr: p.Addr, Error: g.err[p.FP]}
		if t, ok := g.on[p.FP]; ok {
			l.Since, l.Error = t.UnixMilli(), ""
		}
		o = append(o, l)
	}
	return o
}

func (g *Guest) Run(ctx context.Context) {
	g.mu.Lock()
	g.on, g.err, g.ses = map[string]time.Time{}, map[string]string{}, map[string]*sess{}
	g.mu.Unlock()
	busy := map[string]context.CancelFunc{}
	done := make(chan string)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		want := map[string]bool{}
		for _, p := range g.Peers() {
			if want[p.FP] = true; busy[p.FP] == nil {
				x, stop := context.WithCancel(ctx)
				busy[p.FP] = stop
				wg.Go(func() {
					err := g.link(x, p)
					stop()
					g.mu.Lock()
					delete(g.on, p.FP)
					delete(g.ses, p.FP)
					if g.err[p.FP] = "połączenie zerwane"; err != nil {
						g.err[p.FP] = err.Error()
					}
					g.mu.Unlock()
					select { // chwila przerwy przed kolejną próbą
					case <-ctx.Done():
						return
					case <-time.After(5 * time.Second):
					}
					select {
					case done <- p.FP:
					case <-ctx.Done():
					}
				})
			}
		}
		for fp, stop := range busy {
			if !want[fp] { // serwer odłączony od sieci
				stop()
			}
		}
		select {
		case <-ctx.Done():
			return
		case fp := <-done:
			delete(busy, fp)
		case <-time.After(5 * time.Second):
		}
	}
}

func (g *Guest) link(ctx context.Context, p Peer) error {
	conn, err := (&Cluster{ID: g.ID}).dialTLS(ctx, p.FP, p.Addr, guestLink)
	if err != nil {
		return err
	}
	y, err := yamux.Client(conn, yconf())
	if err != nil {
		conn.Close()
		return err
	}
	s := newSess("data", y)
	x, stop := context.WithCancel(ctx)
	defer stop()
	var failed error
	end := make(chan struct{})
	go func() {
		defer close(end)
		defer y.Close()
		for {
			if failed = g.greet(x, s, p); failed != nil {
				return
			}
			select {
			case <-x.Done():
				return
			case <-time.After(10 * time.Second):
			}
		}
	}()
	serveMux(x, y, g.Disk)
	stop()
	<-end
	return failed
}

func (g *Guest) greet(ctx context.Context, s *sess, p Peer) error {
	x, f := context.WithTimeout(ctx, 15*time.Second)
	defer f()
	b, _ := json.Marshal(g.Hello())
	rq, _ := http.NewRequestWithContext(x, "POST", "http://node/hello", strings.NewReader(string(b)))
	rs, err := s.hc.Do(rq)
	if err != nil {
		return err
	}
	defer rs.Body.Close()
	if rs.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", rs.StatusCode)
	}
	var n GuestNet
	if err := json.NewDecoder(io.LimitReader(rs.Body, 1<<20)).Decode(&n); err != nil {
		return err
	}
	g.mu.Lock()
	if _, ok := g.on[p.FP]; !ok {
		g.on[p.FP] = time.Now()
	}
	g.ses[p.FP] = s
	g.mu.Unlock()
	g.OnNet(p.FP, n)
	return nil
}
