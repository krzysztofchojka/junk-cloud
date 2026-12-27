// Package smb udostępnia buckety jako dyski sieciowe Samby (SMB 2.0.2 i 2.1).
//
// Tylko tyle protokołu, ile trzeba Eksploratorowi, Finderowi i smbclient:
// logowanie NTLMv2, obowiązkowe podpisy, pliki i foldery. Treść nie jest
// szyfrowana, więc serwer przyjmuje wyłącznie połączenia z sieci prywatnej
// (LAN lub VPN).
package smb

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/files"
	"junkcloud/internal/nodes"
)

const (
	maxConns = 128
	maxIO    = 1 << 20
	inflight = 16 // zapytań naraz z jednego połączenia
)

const (
	stOK          = 0
	stPending     = 0x00000103
	stNoMore      = 0x80000006
	stOverflow    = 0x80000005
	stFail        = 0xC0000001
	stInfoClass   = 0xC0000003
	stLength      = 0xC0000004
	stInvalid     = 0xC000000D
	stNoSuchFile  = 0xC000000F
	stBadRequest  = 0xC0000010
	stEOF         = 0xC0000011
	stMore        = 0xC0000016
	stDenied      = 0xC0000022
	stNameInvalid = 0xC0000033
	stNotFound    = 0xC0000034
	stCollision   = 0xC0000035
	stLogon       = 0xC000006D
	stFull        = 0xC000007F
	stIsDir       = 0xC00000BA
	stUnsupported = 0xC00000BB
	stBadShare    = 0xC00000CC
	stNotEmpty    = 0xC0000101
	stNotDir      = 0xC0000103
	stClosed      = 0xC0000128
	stTree        = 0xC00000C9
	stSession     = 0xC0000203
	stNoDFS       = 0xC000019C
	stIO          = 0xC0000185
)

type Server struct {
	e    *engine.Engine
	tmp  string
	guid []byte
	sem  chan struct{}
	name string

	mu    sync.Mutex
	nodes map[string]*node // otwarte pliki: bucket/klucz
}

// New przygotowuje serwer; tmp to folder na pliki w trakcie zapisu.
func New(e *engine.Engine, tmp string) (*Server, error) {
	if err := os.RemoveAll(tmp); err != nil { // resztki po poprzednim uruchomieniu
		return nil, err
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, err
	}
	return &Server{e: e, tmp: tmp, guid: crypt.Random(16), sem: make(chan struct{}, maxConns), name: "JUNKCLOUD", nodes: map[string]*node{}}, nil
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer context.AfterFunc(ctx, func() { ln.Close() })()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return err
		}
		h, _, _ := net.SplitHostPort(c.RemoteAddr().String())
		if nodes.Scope(h) == nodes.Public {
			c.Close()
			continue
		}
		select {
		case s.sem <- struct{}{}:
			go func() { defer func() { <-s.sem }(); s.conn(ctx, c) }()
		default:
			c.Close()
		}
	}
}

type session struct {
	id    uint64
	fs    *files.FS
	key   []byte
	login *login // w trakcie logowania
}

type login struct{ neg, chal, nonce, mechs []byte }

type tree struct {
	bucket string // "" = IPC$
	id     uint32
	sess   *session
}

type conn struct {
	s   *Server
	ctx context.Context
	c   net.Conn
	wmu sync.Mutex

	mu      sync.Mutex
	dialect uint16
	client  []byte // NEGOTIATE klienta: możliwości, GUID, tryb, dialekty
	sess    map[uint64]*session
	trees   map[uint32]*tree
	open    map[uint64]*handle
	last    uint64
}

func (s *Server) conn(ctx context.Context, nc net.Conn) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer nc.Close()
	defer context.AfterFunc(ctx, func() { nc.Close() })()
	c := &conn{s: s, ctx: ctx, c: nc, sess: map[uint64]*session{}, trees: map[uint32]*tree{}, open: map[uint64]*handle{}}
	var wg sync.WaitGroup
	defer func() {
		stop()
		wg.Wait()
		for _, h := range c.open { // urwane połączenie: niedokończony zapis przepada
			h.abandon()
		}
	}()
	slots := make(chan struct{}, inflight)
	start := time.Now()
	for {
		wait := 15 * time.Minute // klient sam odświeża połączenie, zanim to minie
		limit := maxIO + 64<<10
		if !c.logged() {
			wait, limit = time.Until(start.Add(30*time.Second)), 64<<10
		}
		nc.SetReadDeadline(time.Now().Add(wait))
		var h [4]byte
		if _, err := io.ReadFull(nc, h[:]); err != nil {
			return
		}
		n := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
		if h[0] == 0x85 { // podtrzymanie połączenia
			continue
		}
		if h[0] != 0 || n < 32 || n > limit {
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(nc, b); err != nil {
			return
		}
		if string(b[:4]) == "\xffSMB" {
			if !c.oldNegotiate(b) {
				return
			}
			continue
		}
		if n < 64 || string(b[:4]) != "\xfeSMB" {
			return
		}
		// Logowanie po kolei; reszta równolegle, żeby wolny dysk nie
		// zatrzymywał całego połączenia.
		if op := le.Uint16(b[12:]); op <= 2 || op == cmdTree {
			wg.Wait()
			if !c.packet(b) {
				return
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			if !c.packet(b) {
				nc.Close()
			}
		})
	}
}

func (c *conn) logged() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sess {
		if s.fs != nil {
			return true
		}
	}
	return false
}

func (c *conn) write(b []byte) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.c.SetWriteDeadline(time.Now().Add(2 * time.Minute))
	n := len(b)
	if _, err := (&net.Buffers{{0, byte(n >> 16), byte(n >> 8), byte(n)}, b}).WriteTo(c.c); err != nil {
		c.c.Close()
	}
}

const (
	cmdNegotiate = iota
	cmdSession
	cmdLogoff
	cmdTree
	cmdUntree
	cmdCreate
	cmdClose
	cmdFlush
	cmdRead
	cmdWrite
	cmdLock
	cmdIoctl
	cmdCancel
	cmdEcho
	cmdQueryDir
	cmdNotify
	cmdQueryInfo
	cmdSetInfo
	cmdOplock
)

const (
	flResponse = 1
	flAsync    = 2
	flRelated  = 4
	flSigned   = 8
)

// request to jedno polecenie; w pakiecie może być ich kilka pod rząd.
type request struct {
	b     []byte // nagłówek i treść
	cmd   uint16
	flags uint32
	sess  *session
	tree  *tree
	file  uint64 // uchwyt poprzedniego polecenia w łańcuchu
	rel   bool
}

func (r *request) body() []byte { return r.b[64:] }

func (r *request) header(status uint32) []byte {
	h := make([]byte, 64)
	copy(h, "\xfeSMB\x40\x00")
	copy(h[6:8], r.b[6:8])
	le.PutUint32(h[8:], status)
	le.PutUint16(h[12:], r.cmd)
	le.PutUint16(h[14:], min(max(1, le.Uint16(r.b[6:]), le.Uint16(r.b[14:])), 256))
	le.PutUint32(h[16:], flResponse|r.flags&flRelated)
	copy(h[24:48], r.b[24:48]) // MessageId, proces, TreeId, SessionId
	return h
}

func sign(key, m []byte) {
	le.PutUint32(m[16:], le.Uint32(m[16:])|flSigned)
	clear(m[48:64])
	h := hmac.New(sha256.New, key)
	h.Write(m)
	copy(m[48:64], h.Sum(nil))
}

func signed(key, m []byte) bool {
	h := hmac.New(sha256.New, key)
	h.Write(m[:48])
	h.Write(make([]byte, 16))
	h.Write(m[64:])
	return hmac.Equal(h.Sum(nil)[:16], m[48:64])
}

func fault() []byte { return []byte{9, 0, 0, 0, 0, 0, 0, 0, 0} }

// packet obsługuje pakiet. false kończy połączenie.
func (c *conn) packet(b []byte) bool {
	defer func() {
		if p := recover(); p != nil { // zły pakiet nie może zatrzymać całego serwera
			log.Printf("smb: %v\n%s", p, debug.Stack())
			c.c.Close()
		}
	}()
	var out [][]byte
	var keys [][]byte
	var prev request
	prevSt := uint32(stOK)
	single := le.Uint32(b[20:]) == 0
	for {
		next := int(le.Uint32(b[20:]))
		m := b
		if next != 0 {
			if next < 64 || next%8 != 0 || next+64 > len(b) {
				return false
			}
			m, b = b[:next], b[next:]
			if string(b[:4]) != "\xfeSMB" {
				return false
			}
		}
		if len(m) < 66 {
			return false
		}
		r := &request{b: m, cmd: le.Uint16(m[12:]), flags: le.Uint32(m[16:])}
		if r.cmd == cmdCancel {
			return true
		}
		if r.rel = r.flags&flRelated != 0; r.rel {
			r.sess, r.tree, r.file = prev.sess, prev.tree, prev.file
		}
		var status uint32
		var body []byte
		async := uint64(0)
		if r.rel && prevSt != stOK && prevSt != stOverflow && prev.file == 0 {
			status = prevSt // nieudane otwarcie kończy cały łańcuch
		} else if status = c.accept(r); status == stOK {
			// Zapis na wolny dysk trwa: klient dostaje znak, żeby nie zerwał.
			var t *time.Timer
			var mu sync.Mutex
			if single && (r.cmd == cmdClose || r.cmd == cmdSetInfo || r.cmd == cmdRead) {
				t = time.AfterFunc(3*time.Second, func() {
					mu.Lock()
					defer mu.Unlock()
					if async == ^uint64(0) {
						return
					}
					async = le.Uint64(crypt.Random(8)) >> 1
					h := r.header(stPending)
					asAsync(h, async)
					h = append(h, fault()...)
					sign(r.sess.key, h)
					c.write(h)
				})
			}
			status, body = c.do(r)
			if t != nil {
				mu.Lock()
				t.Stop()
				if async == 0 {
					async = ^uint64(0)
				}
				mu.Unlock()
			}
		}
		if body == nil || status >= 0xC0000000 && status != stMore {
			body = fault()
		}
		h := r.header(status)
		if r.tree != nil {
			le.PutUint32(h[36:], r.tree.id)
		}
		var key []byte
		if r.sess != nil {
			le.PutUint64(h[40:], r.sess.id)
			if key = r.sess.key; r.cmd == cmdSession && status != stOK {
				key = nil
			}
		}
		if async != 0 && async != ^uint64(0) {
			asAsync(h, async)
			le.PutUint16(h[14:], 0) // kredyt poszedł już z pierwszą odpowiedzią
		}
		out, keys = append(out, append(h, body...)), append(keys, key)
		prev, prevSt = *r, status
		if next == 0 {
			break
		}
	}
	var all []byte
	for i, m := range out {
		if i < len(out)-1 {
			for len(m)%8 != 0 {
				m = append(m, 0)
			}
			le.PutUint32(m[20:], uint32(len(m)))
		}
		if keys[i] != nil {
			sign(keys[i], m)
		}
		all = append(all, m...)
	}
	c.write(all)
	return true
}

func asAsync(h []byte, id uint64) {
	le.PutUint32(h[16:], le.Uint32(h[16:])|flAsync)
	le.PutUint64(h[32:], id)
}

// accept znajduje sesję i udział i sprawdza podpis.
func (c *conn) accept(r *request) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.cmd == cmdNegotiate {
		return stOK
	}
	if c.dialect == 0 {
		return stInvalid
	}
	if !r.rel {
		r.sess = c.sess[le.Uint64(r.b[40:])]
	}
	if r.cmd == cmdSession {
		return stOK
	}
	if r.cmd == cmdEcho && r.sess == nil {
		return stOK
	}
	if r.sess == nil || r.sess.fs == nil {
		r.sess = nil
		return stSession
	}
	if r.flags&flSigned == 0 || !signed(r.sess.key, r.b) {
		return stDenied
	}
	switch r.cmd {
	case cmdLogoff, cmdTree, cmdEcho:
		return stOK
	}
	if !r.rel {
		r.tree = c.trees[le.Uint32(r.b[36:])]
	}
	if r.tree == nil || r.tree.sess != r.sess {
		r.tree = nil
		return stTree
	}
	return stOK
}

func (c *conn) do(r *request) (uint32, []byte) {
	b := r.body()
	need := map[uint16]int{cmdNegotiate: 36, cmdSession: 24, cmdLogoff: 4, cmdTree: 8, cmdUntree: 4, cmdCreate: 56, cmdClose: 24, cmdFlush: 24, cmdRead: 48,
		cmdWrite: 48, cmdLock: 48, cmdIoctl: 56, cmdEcho: 4, cmdQueryDir: 32, cmdNotify: 32, cmdQueryInfo: 40, cmdSetInfo: 32}[r.cmd]
	if need == 0 {
		return stUnsupported, nil
	}
	if len(b) < need {
		return stInvalid, nil
	}
	switch r.cmd {
	case cmdNegotiate:
		return c.negotiate(b)
	case cmdSession:
		return c.session(r, b)
	case cmdLogoff:
		c.drop(func(t *tree) bool { return t.sess == r.sess })
		c.mu.Lock()
		delete(c.sess, r.sess.id)
		c.mu.Unlock()
		return stOK, []byte{4, 0, 0, 0}
	case cmdTree:
		return c.connect(r, b)
	case cmdUntree:
		c.drop(func(t *tree) bool { return t == r.tree })
		return stOK, []byte{4, 0, 0, 0}
	case cmdEcho:
		return stOK, []byte{4, 0, 0, 0}
	case cmdIoctl:
		return c.ioctl(b)
	case cmdNotify:
		return stUnsupported, nil
	}
	if r.tree.bucket == "" { // IPC$: nie ma tam żadnych plików
		if r.cmd == cmdCreate {
			return stNotFound, nil
		}
		return stClosed, nil
	}
	if r.cmd == cmdCreate {
		return c.create(r, b)
	}
	at := map[uint16]int{cmdClose: 8, cmdFlush: 8, cmdRead: 16, cmdWrite: 16, cmdLock: 8, cmdQueryDir: 8, cmdQueryInfo: 24, cmdSetInfo: 16}[r.cmd]
	id := le.Uint64(b[at+8:])
	if r.rel && id == ^uint64(0) {
		id = r.file
	}
	r.file = id
	c.mu.Lock()
	h := c.open[id]
	c.mu.Unlock()
	if h == nil || h.tree != r.tree {
		return stClosed, nil
	}
	switch r.cmd {
	case cmdClose:
		return c.close(h, id, b)
	case cmdFlush: // treść trafia do bucketu przy zamknięciu pliku
		return stOK, []byte{4, 0, 0, 0}
	case cmdRead:
		return h.read(b)
	case cmdWrite:
		return h.write(r.b, b)
	case cmdLock: // blokad między komputerami nie ma
		return stOK, []byte{4, 0, 0, 0}
	case cmdQueryDir:
		return h.list(r.b, b)
	case cmdQueryInfo:
		return h.query(b)
	}
	return h.set(r.b, b)
}

func (c *conn) drop(f func(*tree) bool) {
	c.mu.Lock()
	var hs []*handle
	for id, t := range c.trees {
		if !f(t) {
			continue
		}
		delete(c.trees, id)
		for i, h := range c.open {
			if h.tree == t {
				hs = append(hs, h)
				delete(c.open, i)
			}
		}
	}
	c.mu.Unlock()
	for _, h := range hs {
		h.abandon()
	}
}

// oldNegotiate: klient zaczyna od SMB1 i pyta, czy umiemy nowsze.
func (c *conn) oldNegotiate(b []byte) bool {
	c.mu.Lock()
	fresh := c.dialect == 0
	c.mu.Unlock()
	d := uint16(0)
	if s := string(b); strings.Contains(s, "SMB 2.???\x00") {
		d = 0x02FF
	} else if strings.Contains(s, "SMB 2.002\x00") {
		d = 0x0202
	}
	if d == 0 || !fresh {
		return false
	}
	if d == 0x0202 {
		c.mu.Lock()
		c.dialect = d
		c.mu.Unlock()
	}
	r := &request{b: make([]byte, 64)}
	c.write(append(r.header(stOK), c.greeting(d)...))
	return true
}

func (c *conn) greeting(d uint16) []byte {
	blob := hello()
	b := make([]byte, 64)
	le.PutUint16(b, 65)
	le.PutUint16(b[2:], 3) // podpisy obowiązkowe
	le.PutUint16(b[4:], d)
	copy(b[8:], c.s.guid)
	size := uint32(64 << 10)
	if d >= 0x0210 {
		size = maxIO
		le.PutUint32(b[24:], 4) // duże zapytania
	}
	for i := 28; i < 40; i += 4 {
		le.PutUint32(b[i:], size)
	}
	le.PutUint64(b[40:], filetime(time.Now()))
	le.PutUint16(b[56:], 128)
	le.PutUint16(b[58:], uint16(len(blob)))
	return append(b, blob...)
}

func (c *conn) negotiate(b []byte) (uint32, []byte) {
	n := int(le.Uint16(b[2:]))
	if len(b) < 36+2*n {
		return stInvalid, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dialect != 0 {
		c.c.Close()
		return stInvalid, nil
	}
	best := uint16(0)
	for i := range n {
		if d := le.Uint16(b[36+2*i:]); d == 0x0202 || d == 0x0210 {
			best = max(best, d)
		}
	}
	if best == 0 {
		return stUnsupported, nil
	}
	c.dialect = best
	c.client = append([]byte(nil), b[8:28]...)
	c.client = append(append(c.client, b[4:6]...), b[2:4]...)
	c.client = append(c.client, b[36:36+2*n]...)
	return stOK, c.greeting(best)
}

func part(b []byte, off, n int) ([]byte, bool) {
	if off < 0 || n < 0 || off+n > len(b) {
		return nil, false
	}
	return b[off : off+n], true
}

func (c *conn) session(r *request, b []byte) (uint32, []byte) {
	blob, ok := part(r.b, int(le.Uint16(b[12:])), int(le.Uint16(b[14:])))
	if !ok {
		return stInvalid, nil
	}
	reply := func(st uint32, tok []byte) (uint32, []byte) {
		o := make([]byte, 8)
		le.PutUint16(o, 9)
		le.PutUint16(o[4:], 72)
		le.PutUint16(o[6:], uint16(len(tok)))
		return st, append(o, tok...)
	}
	fail := func(ss *session) (uint32, []byte) {
		c.mu.Lock()
		if ss != nil && ss.fs == nil {
			delete(c.sess, ss.id)
		}
		c.mu.Unlock()
		r.sess = nil
		time.Sleep(time.Second)
		return stLogon, nil
	}
	sp, err := unwrap(blob)
	if err != nil {
		return fail(r.sess)
	}
	ss := r.sess
	if ss == nil {
		if le.Uint64(r.b[40:]) != 0 {
			return stSession, nil
		}
		ss = &session{login: &login{mechs: sp.mechs}}
		c.mu.Lock()
		if len(c.sess) >= 16 {
			c.mu.Unlock()
			return stFail, nil
		}
		for ss.id == 0 || c.sess[ss.id] != nil {
			ss.id = le.Uint64(crypt.Random(8)) >> 1
		}
		c.sess[ss.id] = ss
		c.mu.Unlock()
		r.sess = ss
	}
	if ss.login == nil { // ponowne logowanie w trwającej sesji
		ss.login = &login{mechs: sp.mechs}
	}
	l := ss.login
	if sp.token == nil && l.nonce == nil { // klient woli inny sposób: poproś o NTLM
		return reply(stMore, wrap(negMore, true, nil, nil))
	}
	if l.nonce == nil {
		msg, nonce, err := challenge(sp.token, c.s.name)
		if err != nil {
			return fail(ss)
		}
		l.neg, l.chal, l.nonce = sp.token, msg, nonce
		if sp.raw {
			return reply(stMore, msg)
		}
		return reply(stMore, wrap(negMore, true, msg, nil))
	}
	a, err := parseAuth(sp.token)
	if err != nil {
		return fail(ss)
	}
	var key []byte
	fs, err := files.LoginBy(c.s.e, "smb", c.c.RemoteAddr().String(), strings.ToUpper(a.user), func(sec string) bool {
		k, ok := a.check(sec, l.nonce, l.neg, l.chal)
		key = k
		return ok
	})
	if err != nil {
		return fail(ss)
	}
	var mic []byte
	if sp.mic != nil {
		if !hmac.Equal(sp.mic, mechMIC(key, a.flags, l.mechs, false)) {
			return fail(ss)
		}
		mic = mechMIC(key, a.flags, l.mechs, true)
	}
	c.mu.Lock()
	if ss.fs == nil {
		ss.fs, ss.key = fs, key
	} else if !ss.fs.Same(fs) {
		c.mu.Unlock()
		return stDenied, nil
	}
	ss.login = nil
	c.mu.Unlock()
	if sp.raw {
		return reply(stOK, nil)
	}
	return reply(stOK, wrap(negDone, false, nil, mic))
}

func (c *conn) connect(r *request, b []byte) (uint32, []byte) {
	p, ok := part(r.b, int(le.Uint16(b[4:])), int(le.Uint16(b[6:])))
	if !ok {
		return stInvalid, nil
	}
	name := unutf(p)
	name = strings.ToLower(name[strings.LastIndexByte(name, '\\')+1:])
	t := &tree{sess: r.sess}
	o := []byte{16, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 1, 0x1f, 0}
	if name == "ipc$" {
		o[2] = 2
	} else {
		t.bucket = name
		if _, err := r.sess.fs.Stat(c.ctx, "/"+name); err != nil || name == "" {
			return stBadShare, nil
		}
		le.PutUint32(o[4:], 0x30) // bez zapisywania plików do użytku offline
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.trees) >= 64 {
		return stFail, nil
	}
	c.last++
	t.id = uint32(c.last)
	c.trees[t.id] = t
	r.tree = t
	return stOK, o
}

func (c *conn) ioctl(b []byte) (uint32, []byte) {
	switch le.Uint32(b[4:]) {
	case 0x00140204: // VALIDATE_NEGOTIATE_INFO: nikt po drodze nie obniżył wersji
		off, n := int(le.Uint32(b[24:]))-64, int(le.Uint32(b[28:]))
		in, ok := part(b, off, n)
		c.mu.Lock()
		same := ok && c.client != nil && hmac.Equal(in, c.client)
		d := c.dialect
		c.mu.Unlock()
		if !same {
			c.c.Close()
			return stDenied, nil
		}
		o := make([]byte, 48+24)
		le.PutUint16(o, 49)
		copy(o[4:24], b[4:24])
		le.PutUint32(o[24:], 112)
		le.PutUint32(o[32:], 112)
		le.PutUint32(o[36:], 24)
		if d >= 0x0210 {
			le.PutUint32(o[48:], 4)
		}
		copy(o[52:], c.s.guid)
		le.PutUint16(o[68:], 3)
		le.PutUint16(o[70:], d)
		return stOK, o
	case 0x00060194, 0x000601B0:
		return stNoDFS, nil
	}
	return stUnsupported, nil
}

// status tłumaczy błąd plików na kod SMB.
func status(err error) uint32 {
	switch {
	case err == nil:
		return stOK
	case errors.Is(err, os.ErrNotExist):
		return stNotFound
	case errors.Is(err, os.ErrPermission):
		return stDenied
	case errors.Is(err, os.ErrExist):
		return stCollision
	case errors.Is(err, errFull), files.NoRoom(err):
		return stFull
	}
	return stIO
}
