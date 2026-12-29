package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
)

type Cluster struct {
	ID      *Identity
	S       *store.Store
	E       *engine.Engine
	Name    string
	Key     []byte // klucz klastra, wydawany przy dołączaniu
	Version string
	Up      Updater // nil w testach
	// Static: dodatkowe adresy "host:port" znanych node'ów, np. przez VPN,
	// według ID albo nazwy. Mają pierwszeństwo przed adresem ogłoszonym.
	Static map[string]string

	ctx   context.Context
	wg    sync.WaitGroup
	mu    sync.Mutex
	peers map[string]*peer
	// guests: skarbce znajomych, osobno od serwerów; ostatnie połączenie jest najświeższe
	guests map[string][]*guestConn
	flips  map[string]time.Time // ostatnia zmiana zamiaru odejścia

	changed time.Time // ostatnia zmiana listy sąsiadów
	pullMu  sync.Mutex
	lastRef time.Time
	acked   chan struct{}        // zamykany, gdy któryś node coś potwierdzi
	warned  map[string]time.Time // kiedy ostatnio zgłoszono zapisy z przyszłości
}

// Updater przyjmuje podpisane paczki z nową wersją programu.
type Updater interface {
	http.Handler
	Platform() string // np. "linux-arm64"; "" = tylko ręcznie
	Fault() string    // dlaczego ostatnia próba się nie udała
}

// Build mówi, co działa na danym komputerze i czy da się to podnieść zdalnie.
type Build struct {
	Version  string `json:"version,omitempty"`
	Platform string `json:"platform,omitempty"`
	Fault    string `json:"fault,omitempty"`
}

type hello struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Build
	Seen   map[string]Build `json:"seen,omitempty"` // bezpośrednio połączeni, dla tych, którzy ich nie widzą
	Time   int64            `json:"time"`
	Peers  []string         `json:"peers"`
	Guests []string         `json:"guests,omitempty"` // skarbce połączone z tym node'em
	Vec    map[string]int64 `json:"vec"`
	Acks   bool             `json:"acks,omitempty"` // potwierdza przyjęte wpisy od razu
	Part   bool             `json:"part,omitempty"` // sam nie ma jeszcze całej bazy
}

// sess to jedno połączenie; "ctl" niesie metadane, "data" treść plików.
type sess struct {
	kind string
	y    *yamux.Session
	hc   *http.Client
}

type peer struct {
	id    string
	push  chan []store.Rec
	poke  chan struct{} // powitaj się teraz, coś się zmieniło
	stop  context.CancelFunc
	sess  []*sess
	hello hello
	rtt   time.Duration
	since time.Time
	addr  string
	clock clock
	acked int64 // do którego numeru ma nasz dziennik
	lag   bool  // nie zdążył potwierdzić; nie czekamy na niego, dopóki nie nadrobi
	nudge bool  // trwa przypominanie, że ma pobrać zmiany
	level bool  // od połączenia mamy już wszystko, co on
}

type clock int

const (
	unknown clock = iota
	same
	skewed
)

const maxSkew = 5 * time.Minute

// pullBatch wpisów trafia do bazy jednym zatwierdzeniem; na wolnym dysku liczy się ich mała liczba.
var pullBatch = 2000

func (c *Cluster) Start(ctx context.Context, lns ...net.Listener) {
	c.ctx = ctx
	c.peers, c.warned, c.acked = map[string]*peer{}, map[string]time.Time{}, make(chan struct{})
	c.changed = time.Now()
	for _, ln := range lns {
		c.spawn(func() { c.listen(ln) })
	}
	c.spawn(c.dialLoop)
}

func (c *Cluster) Wait()          { c.wg.Wait() }
func (c *Cluster) spawn(f func()) { c.wg.Add(1); go func() { defer c.wg.Done(); f() }() }

func (c *Cluster) nodes() map[string]store.Node {
	m, _ := store.All[store.Node](c.S, store.KNode)
	if m != nil && !c.S.Full() { // lista z zaproszenia, zanim dotrze ta z bazy
		var l []store.Node
		if b, err := c.S.LocalGet("nodes"); err == nil && json.Unmarshal(b, &l) == nil {
			for _, n := range l {
				if m[n.ID].Cert == "" || m[n.ID].Name == "" {
					m[n.ID] = n
				}
			}
		}
	}
	return m
}

func (c *Cluster) listen(ln net.Listener) {
	go func() { <-c.ctx.Done(); ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
			continue
		}
		go func() {
			if err := c.accept(conn); err != nil {
				conn.Close()
				log.Printf("sieć: połączenie z %s odrzucone: %v", conn.RemoteAddr(), err)
			}
		}()
	}
}

func (c *Cluster) accept(raw net.Conn) error {
	raw.SetDeadline(time.Now().Add(15 * time.Second))
	t := tls.Server(raw, c.ID.server())
	if err := t.HandshakeContext(c.ctx); err != nil {
		return err
	}
	fp, err := peerFP(t.ConnectionState())
	if err != nil {
		return err
	}
	var kind [4]byte
	if _, err := io.ReadFull(t, kind[:]); err != nil {
		return err
	}
	raw.SetDeadline(time.Time{})
	switch string(kind[:]) {
	case "join":
		return c.serveJoin(t, fp)
	case guestJoin:
		return c.serveGuestJoin(t, fp)
	case guestLink:
		return c.acceptGuest(t, fp, raw.RemoteAddr().String())
	}
	n, ok := c.nodes()[fp[:32]]
	if !ok || n.Revoked || n.Cert != fp {
		return errors.New("nieznany node")
	}
	y, err := yamux.Server(t, yconf())
	if err != nil {
		return err
	}
	c.attach(n.ID, strings.TrimSpace(string(kind[:])), y, raw.RemoteAddr().String())
	return nil
}

func yconf() *yamux.Config {
	y := yamux.DefaultConfig()
	y.MaxStreamWindowSize = 8 << 20 // przy 40 ms opóźnienia domyślne 256 KiB dławi transfer
	y.KeepAliveInterval = 10 * time.Second
	y.ConnectionWriteTimeout = 20 * time.Second
	y.AcceptBacklog = 1024
	y.LogOutput = io.Discard
	return y
}

func (c *Cluster) dialLoop() {
	for {
		c.dropGuests()
		c.checkClock()
		for id, n := range c.nodes() {
			if id == c.ID.ID {
				continue
			}
			if n.Revoked {
				c.kick(id)
				continue
			}
			addrs := c.addrs(n)
			if len(addrs) == 0 {
				continue
			}
			for _, k := range []string{"ctl ", "data"} {
				if c.session(id, strings.TrimSpace(k), true) != nil {
					continue
				}
				for _, a := range addrs {
					if err := c.dial(id, n.Cert, a, k); err == nil {
						break
					}
				}
			}
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (c *Cluster) addrs(n store.Node) []string {
	var o []string
	for _, k := range []string{n.ID, n.Name, n.Conf} { // w [cluster.peers] mogła zostać dawna nazwa
		if a := c.Static[k]; a != "" && !slices.Contains(o, a) {
			o = append(o, a)
		}
	}
	var a store.Addr
	c.S.Get(store.KAddr, n.ID, &a)
	return append(o, Addrs(n, a)...)
}

func (c *Cluster) dialTLS(ctx context.Context, fp, addr, kind string) (*tls.Conn, error) {
	ctx, f := context.WithTimeout(ctx, 10*time.Second)
	defer f()
	raw, err := dialRaw(ctx, addr)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, c.ID.client(fp))
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	if _, err := conn.Write([]byte(kind)); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *Cluster) dial(id, fp, addr, kind string) error {
	conn, err := c.dialTLS(c.ctx, fp, addr, kind)
	if err != nil {
		return err
	}
	y, err := yamux.Client(conn, yconf())
	if err != nil {
		conn.Close()
		return err
	}
	c.attach(id, strings.TrimSpace(kind), y, addr)
	return nil
}

func (c *Cluster) attach(id, kind string, y *yamux.Session, addr string) {
	s := newSess(kind, y)
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		y.Close()
		return
	}
	p := c.peers[id]
	if p == nil {
		ctx, stop := context.WithCancel(c.ctx)
		p = &peer{id: id, push: make(chan []store.Rec, 256), poke: make(chan struct{}, 1), stop: stop, since: time.Now(), addr: addr}
		c.peers[id] = p
		c.changed = time.Now()
		c.spawn(func() { c.peerLoop(ctx, p) })
		go c.announce(id)
	}
	p.sess = append(p.sess, s)
	c.mu.Unlock()
	c.spawn(func() {
		serveMux(c.ctx, y, c.handler(id))
		c.detach(p, s)
	})
}

func (c *Cluster) detach(p *peer, s *sess) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, x := range p.sess {
		if x == s {
			p.sess = append(p.sess[:i:i], p.sess[i+1:]...)
			break
		}
	}
	if len(p.sess) == 0 && c.peers[p.id] == p {
		p.stop()
		delete(c.peers, p.id)
		c.wake()
		c.changed = time.Now()
		if c.ctx.Err() == nil {
			go c.S.Event("warn", "sieć", "node %s rozłączony", c.nodeName(p.id))
			go c.announce(p.id)
		}
	}
}

// announce mówi pozostałym, że lista sąsiadów się zmieniła.
func (c *Cluster) announce(except string) {
	for _, id := range c.direct() {
		if id != except {
			x, f := context.WithTimeout(c.ctx, 5*time.Second)
			if rs, err := c.call(x, id, "ctl", "POST", "/poke", nil, 0); err == nil {
				rs.Body.Close()
			}
			f()
		}
	}
}

func (c *Cluster) kick(id string) {
	c.mu.Lock()
	p := c.peers[id]
	var ss []*sess
	if p != nil {
		ss = append(ss, p.sess...)
	}
	c.mu.Unlock()
	for _, s := range ss {
		s.y.Close()
	}
}

// myName: nazwa nadana w panelu, a przed pierwszym zapisem ta z ustawień.
func (c *Cluster) myName() string {
	var n store.Node
	if c.S.Get(store.KNode, c.ID.ID, &n) == nil && n.Name != "" {
		return n.Name
	}
	return c.Name
}

func (c *Cluster) nodeName(id string) string {
	var n store.Node
	if c.S.Get(store.KNode, id, &n) == nil && n.Name != "" {
		return n.Name
	}
	return id[:min(8, len(id))]
}

// session znajduje połączenie danego rodzaju; bez strict wystarczy dowolne.
func (c *Cluster) session(id, kind string, strict bool) *sess {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.peers[id]
	if p == nil {
		l := c.guests[id]
		for i := len(l) - 1; i >= 0; i-- {
			if !l[i].y.IsClosed() {
				return l[i].sess
			}
		}
		return nil
	}
	var any *sess
	for _, s := range p.sess {
		if s.y.IsClosed() {
			continue
		}
		if s.kind == kind {
			return s
		}
		any = s
	}
	if strict {
		return nil
	}
	return any
}

func (c *Cluster) direct() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var o []string
	for id := range c.peers {
		o = append(o, id)
	}
	return o
}

// Online: połączeni bezpośrednio oraz osiągalni przez pośrednika.
func (c *Cluster) Online() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := map[string]bool{}
	for id, p := range c.peers {
		m[id] = true
		for _, x := range p.hello.Peers {
			if x != c.ID.ID {
				m[x] = true
			}
		}
	}
	var o []string
	for id := range m {
		o = append(o, id)
	}
	return o
}

const settle = 45 * time.Second

// lagging: z kimś połączonym jeszcze się nie wyrównaliśmy. Jego nowych kopii nie
// znamy, więc wyglądałyby na braki. Zepsuty zegar wstrzymuje to na stałe, więc się nie liczy.
func (c *Cluster) lagging() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.peers {
		if !p.level && p.clock != skewed {
			return true
		}
	}
	return false
}

// levelled: mamy wszystko, co miał p przy powitaniu.
func (c *Cluster) levelled(p *peer, h hello) {
	c.mu.Lock()
	was := p.level
	p.level = true
	c.mu.Unlock()
	if !c.S.Full() && !h.Part {
		if err := c.S.SetFull(); err != nil {
			log.Print("sieć: ", err)
			return
		}
		c.S.Event("info", "sieć", "pobrano całą bazę z %s", h.Name)
		was = false
	}
	if !was {
		c.E.Kick()
	}
}

func (c *Cluster) Settled() bool {
	if !c.S.Full() || c.lagging() {
		return false
	}
	on := map[string]bool{c.ID.ID: true}
	for _, id := range c.Online() {
		on[id] = true
	}
	for id, n := range c.nodes() {
		if !n.Revoked && !on[id] {
			c.mu.Lock()
			defer c.mu.Unlock()
			return time.Since(c.changed) > settle
		}
	}
	return true
}

func (c *Cluster) via(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	best, rtt := "", time.Duration(1<<62)
	for pid, p := range c.peers {
		if p.rtt < rtt && (slices.Contains(p.hello.Peers, id) || slices.Contains(p.hello.Guests, id)) {
			best, rtt = pid, p.rtt
		}
	}
	return best
}

// call wysyła żądanie do node'a, w razie potrzeby przez pośrednika.
func (c *Cluster) call(ctx context.Context, id, kind, method, path string, body io.Reader, size int64) (*http.Response, error) {
	to := id
	if c.session(id, kind, false) == nil {
		if to = c.via(id); to == "" {
			return nil, provider.ErrOffline
		}
		path = "/relay/" + id + path
	}
	s := c.session(to, kind, false)
	if s == nil {
		return nil, provider.ErrOffline
	}
	rq, err := http.NewRequestWithContext(ctx, method, "http://node"+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		rq.ContentLength = size
	}
	rs, err := s.hc.Do(rq)
	if err != nil {
		return nil, err
	}
	if rs.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(rs.Body, 500))
		rs.Body.Close()
		switch rs.StatusCode {
		case http.StatusNotFound:
			return nil, provider.ErrNotExist
		case http.StatusInsufficientStorage:
			return nil, provider.ErrFull
		}
		return nil, fmt.Errorf("node %s: %s", c.nodeName(id), bytes.TrimSpace(b))
	}
	return rs, nil
}

func (c *Cluster) me() hello {
	v, _ := c.S.Vector()
	return hello{ID: c.ID.ID, Name: c.myName(), Build: c.Build(), Seen: c.seen(), Time: time.Now().UnixMilli(), Peers: c.direct(), Guests: c.guestIDs(), Vec: v, Acks: true, Part: !c.S.Full()}
}

// peerLoop: powitanie co 10 s, wyrównywanie baz i wypychanie zmian na żywo.
func (c *Cluster) peerLoop(ctx context.Context, p *peer) {
	first := true
	greet := func() {
		x, f := context.WithTimeout(ctx, 8*time.Second)
		defer f()
		t := time.Now()
		rs, err := c.call(x, p.id, "ctl", "GET", "/hello", nil, 0)
		if err != nil {
			return
		}
		rtt := time.Since(t)
		var h hello
		err = json.NewDecoder(io.LimitReader(rs.Body, 1<<20)).Decode(&h)
		rs.Body.Close()
		if err != nil {
			return
		}
		skew := time.Since(time.UnixMilli(h.Time)).Abs()
		c.mu.Lock()
		was := p.clock
		p.hello, p.rtt, p.clock = h, rtt, same
		if skew > maxSkew {
			p.clock = skewed
		}
		now := p.clock
		c.mu.Unlock()
		c.ack(p, h.Vec[c.ID.ID])
		c.checkClock()
		if now == skewed {
			if was != skewed {
				c.S.Event("error", "sieć", "zegar node'a %s różni się o %s, synchronizacja wstrzymana", h.Name, skew.Round(time.Second))
			}
			return
		}
		if was == skewed {
			c.S.Event("info", "sieć", "zegar node'a %s znów się zgadza", h.Name)
		}
		if first {
			first = false
			c.S.Event("info", "sieć", "połączono z %s (%d ms)", h.Name, rtt.Milliseconds())
			c.E.Kick()
		}
		if err := c.pullIfBehind(ctx, p.id, h.Vec); err != nil && ctx.Err() == nil {
			c.S.Event("warn", "sieć", "synchronizacja z %s: %v", h.Name, err)
		} else if err == nil {
			c.levelled(p, h)
		}
	}
	greet()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			greet()
		case <-p.poke:
			greet()
		case r := <-p.push:
			// Doklej to, co już czeka, o ile to ciąg dalszy tego samego dziennika.
			var next []store.Rec
			for more := true; more && len(r) < 1000; {
				select {
				case n := <-p.push:
					if n[0].Node == r[0].Node && n[0].Seq == r[len(r)-1].Seq+1 {
						r = append(r[:len(r):len(r)], n...)
					} else {
						next, more = n, false
					}
				default:
					more = false
				}
			}
			c.send(ctx, p, r)
			if next != nil {
				c.send(ctx, p, next)
			}
		}
	}
}

// checkClock porównuje zegar z zegarami sąsiadów i mówi o tym bazie.
func (c *Cluster) checkClock() {
	c.mu.Lock()
	ok := len(c.peers) > 0
	for _, p := range c.peers {
		ok = ok && p.clock == same
	}
	c.mu.Unlock()
	if n, err := c.S.Trust(ok); err != nil {
		c.S.Event("error", "sieć", "poprawianie czasu zapisów: %v", err)
	} else if n > 0 {
		c.S.Event("warn", "sieć", "zegar był przestawiony w przyszłość: %d zapisów dostało bieżący czas", n)
	}
}

// ClockOK: żaden sąsiad nie ma innego czasu.
func (c *Cluster) ClockOK() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.peers {
		if p.clock == skewed {
			return false
		}
	}
	return true
}

// future zgłasza, najwyżej raz na godzinę, zapisy odrzucone z powodu zegara autora.
func (c *Cluster) future(node string) {
	c.mu.Lock()
	quiet := time.Since(c.warned[node]) < time.Hour
	if !quiet {
		c.warned[node] = time.Now()
	}
	c.mu.Unlock()
	if !quiet {
		c.S.Event("error", "sieć", "zapisy node'a %s są z przyszłości, odrzucam: popraw tam zegar", c.nodeName(node))
	}
}

func (c *Cluster) wake() { close(c.acked); c.acked = make(chan struct{}) }

// ack odnotowuje, do którego numeru sąsiad ma nasz dziennik.
func (c *Cluster) ack(p *peer, seq int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq > p.acked {
		p.acked, p.lag = seq, false
		c.wake()
	}
}

const confirmWait = 3 * time.Second

// Confirm czeka, aż dotychczasowe własne wpisy ma choć jeden inny node. Gdy
// żaden nie odpowiada, nie blokuje zapisu: jeden działający serwer ma wystarczyć.
func (c *Cluster) Confirm(ctx context.Context) {
	seq := c.S.Seq()
	end := time.NewTimer(confirmWait)
	defer end.Stop()
	for {
		c.mu.Lock()
		var on []*peer
		for _, p := range c.peers {
			if p.acked >= seq {
				c.mu.Unlock()
				return
			}
			if p.hello.Acks && p.clock == same && !p.lag {
				on = append(on, p)
			}
		}
		acked := c.acked
		c.mu.Unlock()
		if len(on) == 0 {
			return
		}
		select {
		case <-acked:
		case <-ctx.Done():
			return
		case <-end.C:
			c.mu.Lock()
			for _, p := range on {
				p.lag = true
			}
			c.mu.Unlock()
			c.S.Event("warn", "sieć", "żaden serwer nie potwierdził zapisu w %s; do czasu nadrobienia nie czekam na potwierdzenia", confirmWait)
			return
		}
	}
}

// remind każe sąsiadowi pobrać brakujące zmiany, po czym sprawdza, co już ma.
func (c *Cluster) remind(p *peer) {
	c.mu.Lock()
	busy := p.nudge
	p.nudge = true
	c.mu.Unlock()
	if busy {
		return
	}
	x, f := context.WithTimeout(c.ctx, 5*time.Second)
	defer f()
	if rs, err := c.call(x, p.id, "ctl", "POST", "/poke", nil, 0); err == nil {
		rs.Body.Close()
	}
	select {
	case <-c.ctx.Done():
	case <-time.After(500 * time.Millisecond):
	}
	c.mu.Lock()
	p.nudge = false
	c.mu.Unlock()
	select {
	case p.poke <- struct{}{}:
	default:
	}
}

func (c *Cluster) send(ctx context.Context, p *peer, r []store.Rec) {
	b, _ := json.Marshal(r)
	x, f := context.WithTimeout(ctx, 15*time.Second)
	defer f()
	if rs, err := c.call(x, p.id, "ctl", "POST", "/push", bytes.NewReader(b), int64(len(b))); err == nil {
		rs.Body.Close()
		have, err := strconv.ParseInt(rs.Header.Get(ackHeader), 10, 64)
		if err != nil {
			return // starsza wersja programu
		}
		c.ack(p, have)
		if last := r[len(r)-1]; last.Node == c.ID.ID && have < last.Seq {
			go c.remind(p)
		}
	} // błąd nic nie psuje: braki wyrówna powitanie
}

// Broadcast rozsyła zmiany; pełna kolejka oznacza dogonienie przez pull.
func (c *Cluster) Broadcast(r []store.Rec, except string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, p := range c.peers {
		if id != except {
			select {
			case p.push <- r:
			default:
				go c.remind(p)
			}
		}
	}
}

func (c *Cluster) pullIfBehind(ctx context.Context, id string, theirs map[string]int64) error {
	c.pullMu.Lock()
	defer c.pullMu.Unlock()
	mine, err := c.S.Vector()
	if err != nil {
		return err
	}
	behind := false
	for n, q := range theirs {
		behind = behind || q > mine[n]
	}
	if !behind {
		return nil
	}
	b, _ := json.Marshal(mine)
	rs, err := c.call(ctx, id, "data", "POST", "/since", bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	defer rs.Body.Close()
	d := json.NewDecoder(rs.Body)
	var batch []store.Rec
	cut := map[string]int64{} // autor z zepsutym zegarem → ostatni dobry numer
	// Dziennik każdego autora przychodzi po kolei, więc po każdej porcji wiadomo,
	// dokąd już sięga. Zerwane pobieranie ruszy potem od tego miejsca.
	at := map[string]int64{}
	for {
		var l struct {
			store.Rec
			Vec map[string]int64 `json:"vec"`
		}
		if err := d.Decode(&l); err != nil {
			return fmt.Errorf("przerwane pobieranie bazy: %w", err)
		}
		if l.Vec != nil {
			for n, q := range cut {
				l.Vec[n] = min(l.Vec[n], q)
			}
			return c.S.ApplyRemote(batch, l.Vec)
		}
		if _, bad := cut[l.Node]; bad {
			continue // dziennik autora przyjmujemy tylko bez luk
		}
		if c.S.Future(l.Rec) {
			cut[l.Node] = l.Seq - 1
			c.future(l.Node)
			continue
		}
		if l.Seq <= at[l.Node] {
			return errors.New("dziennik nie po kolei")
		}
		at[l.Node] = l.Seq
		if batch = append(batch, l.Rec); len(batch) >= pullBatch {
			if err := c.S.ApplyRemote(batch, at); err != nil {
				return err
			}
			batch, at = nil, map[string]int64{l.Node: l.Seq}
		}
	}
}

// Refresh pyta wszystkich o nowości (przed odpowiedzią "nie ma takiego pliku").
func (c *Cluster) Refresh(ctx context.Context) {
	c.mu.Lock()
	if time.Since(c.lastRef) < 500*time.Millisecond {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	t := time.Now()
	ctx, f := context.WithTimeout(ctx, 4*time.Second)
	defer f()
	var wg sync.WaitGroup
	for _, id := range c.Online() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rs, err := c.call(ctx, id, "ctl", "GET", "/hello", nil, 0)
			if err != nil {
				return
			}
			var h hello
			err = json.NewDecoder(io.LimitReader(rs.Body, 1<<20)).Decode(&h)
			rs.Body.Close()
			if err == nil {
				c.pullIfBehind(ctx, id, h.Vec)
			}
		}()
	}
	wg.Wait()
	if ctx.Err() == nil {
		c.mu.Lock()
		c.lastRef = t
		c.mu.Unlock()
	}
}

// FetchChunk szuka kawałka w cache innych node'ów; wygrywa pierwszy.
func (c *Cluster) FetchChunk(ctx context.Context, chunk string, size int64) (io.ReadCloser, error) {
	on := c.Online()
	type res struct {
		r      io.ReadCloser
		cancel context.CancelFunc
	}
	ch := make(chan res, len(on))
	for _, id := range on {
		go func() {
			x, cancel := context.WithCancel(ctx)
			rs, err := c.call(x, id, "data", "GET", "/chunk/"+chunk, nil, 0)
			if err != nil {
				cancel()
				ch <- res{}
				return
			}
			if rs.ContentLength != size {
				rs.Body.Close()
				cancel()
				ch <- res{}
				return
			}
			ch <- res{rs.Body, cancel}
		}()
	}
	for i := range on {
		if r := <-ch; r.r != nil {
			go func() { // pozostałe odpowiedzi trzeba zamknąć
				for range len(on) - i - 1 {
					if x := <-ch; x.r != nil {
						x.r.Close()
						x.cancel()
					}
				}
			}()
			return &cancelBody{r.r, r.cancel}, nil
		}
	}
	return nil, provider.ErrNotExist
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }

type PeerStatus struct {
	ID     string `json:"id"`
	Online bool   `json:"online"`
	Via    string `json:"via,omitempty"`
	RTT    int64  `json:"rtt_ms"`
	Addr   string `json:"addr,omitempty"`
	Build
	Since  int64 `json:"since,omitempty"`
	Behind int64 `json:"behind"` // ilu wpisów jeszcze nie ma od nas
}

func (c *Cluster) Status() map[string]PeerStatus {
	v, _ := c.S.Vector()
	on := c.Online()
	o := map[string]PeerStatus{}
	c.mu.Lock()
	for id, p := range c.peers {
		s := PeerStatus{ID: id, Online: true, RTT: p.rtt.Milliseconds(), Addr: p.addr, Build: p.hello.Build, Since: p.since.UnixMilli()}
		for n, q := range v {
			if d := q - p.hello.Vec[n]; d > 0 && p.hello.Vec != nil {
				s.Behind += d
			}
		}
		o[id] = s
	}
	c.mu.Unlock()
	for _, id := range on {
		if _, ok := o[id]; !ok {
			via := c.via(id)
			c.mu.Lock()
			s := PeerStatus{ID: id, Online: true, Via: via}
			if p := c.peers[via]; p != nil {
				s.Build = p.hello.Seen[id]
			}
			c.mu.Unlock()
			o[id] = s
		}
	}
	return o
}

// Build opisuje ten komputer.
func (c *Cluster) Build() Build {
	b := Build{Version: c.Version}
	if c.Up != nil {
		b.Platform, b.Fault = c.Up.Platform(), c.Up.Fault()
	}
	return b
}

func (c *Cluster) seen() map[string]Build {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := map[string]Build{}
	for id, p := range c.peers {
		o[id] = p.hello.Build
	}
	for id, l := range c.guests {
		if n := len(l); n > 0 {
			o[id] = l[n-1].hello.Build
		}
	}
	return o
}

// SendUpdate przekazuje paczkę do serwera albo skarbca, w razie potrzeby przez
// pośrednika. Odbiorca sam sprawdza podpis.
func (c *Cluster) SendUpdate(ctx context.Context, id string, bundle []byte) error {
	rs, err := c.call(ctx, id, "data", "POST", "/update", bytes.NewReader(bundle), int64(len(bundle)))
	if err != nil {
		return err
	}
	return rs.Body.Close()
}
