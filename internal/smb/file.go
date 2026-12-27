package smb

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"junkcloud/internal/files"
)

var errFull = errors.New("brak miejsca na plik tymczasowy")

const keepFree = 1 << 30 // tyle wolnego miejsca zostaje na dysku serwera

// node to otwarty plik, wspólny dla wszystkich, którzy go otworzyli. Zapis
// zbiera się w pliku tymczasowym, bo programy piszą po kawałku i na wyrywki,
// a do bucketu trafia cały plik przy zamknięciu.
type node struct {
	mu    sync.Mutex
	path  string // /bucket/klucz
	refs  int
	size  int64
	mt    time.Time
	fresh bool // nie ma go jeszcze w buckecie
	dirty bool
	gone  bool
	spool *os.File
	rd    *files.ReaderAt
}

type handle struct {
	c     *conn
	tree  *tree
	fs    *files.FS
	path  string
	n     *node // nil = folder
	wrote bool
	del   bool

	mu   sync.Mutex
	ls   []entry
	have bool // lista już wczytana
	pos  int
}

type entry struct {
	name string
	size int64
	mt   time.Time
	dir  bool
}

func (s *Server) find(p string) *node {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodes[p]
}

// stat uwzględnia pliki otwarte, ale jeszcze niezapisane w buckecie.
func (s *Server) stat(ctx context.Context, f *files.FS, p string) (entry, error) {
	if n := s.find(p); n != nil {
		n.mu.Lock()
		defer n.mu.Unlock()
		if !n.gone {
			if !f.Can(p, false) {
				return entry{}, os.ErrPermission
			}
			return entry{path.Base(p), n.size, n.mt, false}, nil
		}
	}
	i, err := f.Stat(ctx, p)
	if err != nil {
		return entry{}, err
	}
	return entry{path.Base(p), i.Size(), i.ModTime(), i.IsDir()}, nil
}

func (s *Server) acquire(p string, e entry, fresh bool) *node {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nodes[p]
	if n == nil {
		n = &node{path: p, size: e.size, mt: e.mt, fresh: fresh, dirty: fresh}
		s.nodes[p] = n
	}
	n.refs++
	return n
}

// release oddaje plik; ostatni zamykający sprząta.
func (s *Server) release(n *node) (last bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n.refs--; n.refs > 0 {
		return false
	}
	if s.nodes[n.path] == n {
		delete(s.nodes, n.path)
	}
	if n.rd != nil {
		n.rd.Close()
	}
	if n.spool != nil {
		n.spool.Close()
	}
	return true
}

// edit przygotowuje plik tymczasowy z obecną treścią (keep) albo pusty.
func (n *node) edit(h *handle, keep bool) error {
	if n.spool != nil {
		return nil
	}
	f, err := os.CreateTemp(h.c.s.tmp, "s-*")
	if err != nil {
		return err
	}
	os.Remove(f.Name()) // zniknie sam razem z zamknięciem, także po awarii
	if keep && !n.fresh && n.size > 0 {
		if err := roomFor(h.c.s.tmp, n.size); err != nil {
			f.Close()
			return err
		}
		x, err := h.fs.OpenFile(h.c.ctx, n.path, os.O_RDONLY, 0)
		if err == nil {
			_, err = io.Copy(f, x)
			x.Close()
		}
		if err != nil {
			f.Close()
			return err
		}
	}
	n.spool = f
	if n.rd != nil {
		n.rd.Close()
		n.rd = nil
	}
	return nil
}

func roomFor(dir string, n int64) error {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err == nil && int64(s.Bavail)*int64(s.Bsize)-n < keepFree {
		return errFull
	}
	return nil
}

// commit zapisuje treść w buckecie jako nową wersję.
func (n *node) commit(h *handle) error {
	if !n.dirty || n.gone {
		return nil
	}
	var src io.Reader = strings.NewReader("")
	if n.spool != nil {
		src = io.NewSectionReader(n.spool, 0, n.size)
	}
	f, err := h.fs.OpenFile(files.WithSize(h.c.ctx, n.size), n.path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, src); err != nil {
		f.TransferError(err)
	}
	if e := f.Close(); e != nil {
		return e
	}
	if err == nil {
		n.dirty, n.fresh = false, false
	}
	return err
}

// name zamienia ścieżkę z Windows na naszą. Strumienie („plik:nazwa”) nie
// istnieją, a klienci radzą sobie bez nich.
func (t *tree) name(b []byte) (string, uint32) {
	s := strings.Trim(unutf(b), `\`)
	if !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) || strings.ContainsAny(s, `/:*?"<>|`) || strings.ContainsFunc(s, unicode.IsControl) {
		return "", stNameInvalid
	}
	if s == "" {
		return "/" + t.bucket, stOK
	}
	for x := range strings.SplitSeq(s, `\`) {
		if x == "" || x == "." || x == ".." {
			return "", stNameInvalid
		}
	}
	return "/" + t.bucket + "/" + strings.ReplaceAll(s, `\`, "/"), stOK
}

const (
	accWrite = 0x40000000 | 0x10000000 | 0x2 | 0x4 | 0x02000000
	accDel   = 0x00010000
)

func (c *conn) create(r *request, b []byte) (uint32, []byte) {
	nm, ok := part(r.b, int(le.Uint16(b[44:])), int(le.Uint16(b[46:])))
	if !ok {
		return stInvalid, nil
	}
	p, st := r.tree.name(nm)
	if st != stOK {
		return st, nil
	}
	access, disp, opt := le.Uint32(b[24:]), le.Uint32(b[36:]), le.Uint32(b[40:])
	h := &handle{c: c, tree: r.tree, fs: r.sess.fs, path: p}
	e, err := c.s.stat(c.ctx, h.fs, p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return status(err), nil
	}
	exists := err == nil
	action := uint32(1) // otwarty
	switch {
	case disp > 5:
		return stInvalid, nil
	case !exists && (disp == 1 || disp == 4):
		return stNotFound, nil
	case exists && disp == 2:
		return stCollision, nil
	case exists && e.dir && opt&0x40 != 0:
		return stIsDir, nil
	case exists && !e.dir && opt&1 != 0:
		return stNotDir, nil
	case exists && e.dir && (disp == 0 || disp == 4 || disp == 5):
		return stCollision, nil
	}
	wipe := exists && !e.dir && (disp == 0 || disp == 4 || disp == 5)
	if (!exists || wipe) && !h.fs.Can(p, true) {
		return stDenied, nil
	}
	if opt&0x1000 != 0 && !h.fs.CanDelete(p) {
		return stDenied, nil
	}
	// Prawo do zapisu, którego klucz nie ma, wychodzi od razu, a nie po
	// wysłaniu całego pliku. „Tyle, ile wolno” (0x02000000) to nie żądanie.
	if exists && !e.dir && access&(accWrite&^0x02000000) != 0 && !h.fs.Can(p, true) {
		return stDenied, nil
	}
	if exists && access&accDel != 0 && access&0x02000000 == 0 && opt&0x1000 == 0 && !h.fs.CanDelete(p) && !h.fs.Can(p, true) {
		return stDenied, nil
	}
	if !exists {
		// Folder nadrzędny musi istnieć, inaczej literówka tworzyłaby drzewo.
		if up, err := c.s.stat(c.ctx, h.fs, path.Dir(p)); err != nil || !up.dir {
			return 0xC000003A, nil
		}
		action = 2
		e = entry{path.Base(p), 0, time.Now(), opt&1 != 0}
		if e.dir {
			if err := h.fs.Mkdir(c.ctx, p, 0); err != nil {
				return status(err), nil
			}
		}
	}
	if !e.dir {
		h.n = c.s.acquire(p, e, !exists)
		if wipe {
			h.n.mu.Lock()
			err := h.n.edit(h, false)
			if err == nil {
				err = h.n.spool.Truncate(0)
			}
			h.n.size, h.n.dirty, h.n.mt = 0, true, time.Now()
			h.n.mu.Unlock()
			if err != nil {
				c.s.release(h.n)
				return status(err), nil
			}
			action, e.size = 3, 0
		}
		h.wrote = !exists || wipe
	}
	h.del = opt&0x1000 != 0
	c.mu.Lock()
	if len(c.open) >= 4096 {
		c.mu.Unlock()
		h.abandon()
		return stFail, nil
	}
	c.last++
	id := c.last
	c.open[id] = h
	c.mu.Unlock()
	r.file = id
	o := make([]byte, 88)
	le.PutUint16(o, 89)
	le.PutUint32(o[4:], action)
	putTimes(o[8:], e.mt)
	le.PutUint64(o[40:], alloc(e.size))
	le.PutUint64(o[48:], uint64(e.size))
	le.PutUint32(o[56:], attrs(e))
	le.PutUint64(o[64:], id)
	le.PutUint64(o[72:], id)
	return stOK, append(o, 0)
}

func attrs(e entry) uint32 {
	if e.dir {
		return 0x10
	}
	return 0x20
}

func alloc(n int64) uint64 { return uint64((n + 4095) &^ 4095) }

func putTimes(b []byte, t time.Time) {
	for i := 0; i < 32; i += 8 {
		le.PutUint64(b[i:], filetime(t))
	}
}

func (h *handle) stat() (entry, error) {
	if h.n != nil {
		h.n.mu.Lock()
		defer h.n.mu.Unlock()
		return entry{path.Base(h.path), h.n.size, h.n.mt, false}, nil
	}
	return h.c.s.stat(h.c.ctx, h.fs, h.path)
}

func (c *conn) close(h *handle, id uint64, b []byte) (uint32, []byte) {
	c.mu.Lock()
	if c.open[id] != h {
		c.mu.Unlock()
		return stClosed, nil
	}
	delete(c.open, id)
	c.mu.Unlock()
	e, _ := h.stat()
	err := h.finish()
	if err != nil {
		log.Printf("smb: zapis %s: %v", h.path, err)
		return status(err), nil
	}
	o := make([]byte, 60)
	le.PutUint16(o, 60)
	if le.Uint16(b[2:])&1 != 0 {
		le.PutUint16(o[2:], 1)
		putTimes(o[8:], e.mt)
		le.PutUint64(o[40:], alloc(e.size))
		le.PutUint64(o[48:], uint64(e.size))
		le.PutUint32(o[56:], attrs(e))
	}
	return stOK, o
}

func (h *handle) finish() (err error) {
	if h.n == nil {
		if h.del {
			return h.fs.Remove(h.c.ctx, h.path, true)
		}
		return nil
	}
	n := h.n
	n.mu.Lock()
	defer n.mu.Unlock()
	defer h.c.s.release(n)
	if h.del && !n.gone {
		n.gone = true
		h.c.s.mu.Lock()
		if h.c.s.nodes[n.path] == n { // pod tą nazwą można od razu utworzyć nowy
			delete(h.c.s.nodes, n.path)
		}
		h.c.s.mu.Unlock()
		if !n.fresh {
			return h.fs.Remove(h.c.ctx, n.path, false)
		}
		return nil
	}
	if h.wrote {
		return n.commit(h)
	}
	return nil
}

// abandon zamyka uchwyt po zerwaniu: nic się nie zapisuje ani nie kasuje.
func (h *handle) abandon() {
	if h.n != nil {
		h.n.mu.Lock()
		h.c.s.release(h.n)
		h.n.mu.Unlock()
	}
}

func (h *handle) read(b []byte) (uint32, []byte) {
	if h.n == nil {
		return stBadRequest, nil
	}
	n, off := int64(le.Uint32(b[4:])), int64(le.Uint64(b[8:]))
	if n > maxIO || off < 0 {
		return stInvalid, nil
	}
	f := h.n
	f.mu.Lock()
	defer f.mu.Unlock()
	if !h.fs.CanRead(h.path) {
		return stDenied, nil
	}
	if off >= f.size && n > 0 {
		return stEOF, nil
	}
	n = min(n, f.size-off)
	o := make([]byte, 16+n)
	le.PutUint16(o, 17)
	o[2] = 80
	le.PutUint32(o[4:], uint32(n))
	var err error
	switch {
	case n == 0:
		return stOK, append(o, 0)
	case f.spool != nil:
		_, err = f.spool.ReadAt(o[16:], off)
	default:
		if f.rd == nil {
			x, e := h.fs.OpenFile(h.c.ctx, f.path, os.O_RDONLY, 0)
			if e != nil {
				return status(e), nil
			}
			f.rd = files.NewReaderAt(x, f.size)
		}
		_, err = f.rd.ReadAt(o[16:], off)
	}
	if err != nil && err != io.EOF {
		return status(err), nil
	}
	return stOK, o
}

// resize i write zmieniają plik tymczasowy. Dziura w środku czyta się jako zera.
func (h *handle) resize(n int64) error {
	f := h.n
	if !h.fs.Can(h.path, true) {
		return os.ErrPermission
	}
	if err := f.edit(h, n > 0); err != nil {
		return err
	}
	if n > f.size {
		if err := roomFor(h.c.s.tmp, n-f.size); err != nil {
			return err
		}
	}
	if err := f.spool.Truncate(n); err != nil {
		return err
	}
	f.size, f.dirty, f.mt, h.wrote = n, true, time.Now(), true
	return nil
}

func (h *handle) write(m, b []byte) (uint32, []byte) {
	if h.n == nil {
		return stBadRequest, nil
	}
	d, ok := part(m, int(le.Uint16(b[2:])), int(le.Uint32(b[4:])))
	off := int64(le.Uint64(b[8:]))
	if !ok || off < 0 || off > 1<<50 || len(d) > maxIO {
		return stInvalid, nil
	}
	f := h.n
	f.mu.Lock()
	defer f.mu.Unlock()
	if !h.fs.Can(h.path, true) {
		return stDenied, nil
	}
	if err := f.edit(h, true); err != nil {
		return status(err), nil
	}
	if err := roomFor(h.c.s.tmp, int64(len(d))); err != nil {
		return stFull, nil
	}
	if _, err := f.spool.WriteAt(d, off); err != nil {
		return stFull, nil
	}
	f.size, f.dirty, f.mt, h.wrote = max(f.size, off+int64(len(d))), true, time.Now(), true
	o := make([]byte, 16)
	le.PutUint16(o, 17)
	le.PutUint32(o[4:], uint32(len(d)))
	return stOK, append(o, 0)
}

// match porównuje nazwę ze wzorcem Windows (* i ?), bez wielkości liter.
func match(pat, name string) bool {
	p, s := []rune(strings.ToLower(pat)), []rune(strings.ToLower(name))
	i, j, star, mark := 0, 0, -1, 0
	for j < len(s) {
		switch {
		case i < len(p) && (p[i] == '*' || p[i] == '<'):
			star, mark = i, j
			i++
		case i < len(p) && (p[i] == '?' || p[i] == '>' || p[i] == s[j] || p[i] == '"' && s[j] == '.'):
			i, j = i+1, j+1
		case star >= 0:
			mark++
			i, j = star+1, mark
		default:
			return false
		}
	}
	for i < len(p) && strings.ContainsRune(`*<>"`, p[i]) {
		i++
	}
	return i == len(p)
}

func (h *handle) entries(pat string) error {
	f, err := h.fs.OpenFile(h.c.ctx, h.path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	is, err := f.Readdir(-1)
	f.Close()
	if err != nil {
		return err
	}
	by := map[string]entry{}
	for _, i := range is {
		if strings.ContainsAny(i.Name(), `\:*?"<>|`) {
			continue // takiej nazwy klient i tak nie otworzy
		}
		by[i.Name()] = entry{i.Name(), i.Size(), i.ModTime(), i.IsDir()}
	}
	h.c.s.mu.Lock()
	var open []*node
	for p, n := range h.c.s.nodes {
		if path.Dir(p) == h.path {
			open = append(open, n)
		}
	}
	h.c.s.mu.Unlock()
	for _, n := range open {
		n.mu.Lock()
		if nm := path.Base(n.path); !n.gone && path.Dir(n.path) == h.path && h.fs.Can(n.path, false) {
			by[nm] = entry{nm, n.size, n.mt, false}
		}
		n.mu.Unlock()
	}
	h.ls = nil
	for _, e := range by {
		if match(pat, e.name) {
			h.ls = append(h.ls, e)
		}
	}
	sort.Slice(h.ls, func(i, j int) bool { return h.ls[i].name < h.ls[j].name })
	if match(pat, ".") && strings.ContainsAny(pat, "*<") {
		h.ls = append([]entry{{".", 0, time.Unix(0, 0), true}, {"..", 0, time.Unix(0, 0), true}}, h.ls...)
	}
	return nil
}

func inode(p string) uint64 { x := fnv.New64a(); x.Write([]byte(p)); return x.Sum64() }

func (h *handle) list(m, b []byte) (uint32, []byte) {
	if h.n != nil {
		return stInvalid, nil
	}
	class, flags := b[2], b[3]
	pb, ok := part(m, int(le.Uint16(b[24:])), int(le.Uint16(b[26:])))
	room := min(int(le.Uint32(b[28:])), maxIO)
	if !ok {
		return stInvalid, nil
	}
	// Stałe pola przed nazwą dla każdego rodzaju listy.
	fixed := map[byte]int{1: 64, 2: 68, 3: 94, 12: 12, 37: 104, 38: 80}[class]
	if fixed == 0 {
		return stInfoClass, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	first := !h.have || flags&0x11 != 0
	if first {
		pat := unutf(pb)
		if pat == "" {
			pat = "*"
		}
		if err := h.entries(pat); err != nil {
			return status(err), nil
		}
		h.have, h.pos = true, 0
	}
	if h.pos >= len(h.ls) {
		if first {
			return stNoSuchFile, nil
		}
		return stNoMore, nil
	}
	o := make([]byte, 8)
	last := -1
	for h.pos < len(h.ls) {
		e := h.ls[h.pos]
		nm := utf(e.name)
		at := (len(o) - 8 + 7) &^ 7
		if at+fixed+len(nm) > room {
			break
		}
		if last >= 0 {
			le.PutUint32(o[8+last:], uint32(at-last))
		}
		o = append(o, make([]byte, 8+at+fixed-len(o))...)
		x := o[8+at:]
		le.PutUint32(x[4:], uint32(h.pos))
		if class == 12 {
			le.PutUint32(x[8:], uint32(len(nm)))
		} else {
			putTimes(x[8:], e.mt)
			le.PutUint64(x[40:], uint64(e.size))
			le.PutUint64(x[48:], alloc(e.size))
			le.PutUint32(x[56:], attrs(e))
			le.PutUint32(x[60:], uint32(len(nm)))
			if class == 37 {
				le.PutUint64(x[96:], inode(h.path+"/"+e.name))
			} else if class == 38 {
				le.PutUint64(x[72:], inode(h.path+"/"+e.name))
			}
		}
		o = append(o, nm...)
		last = at
		h.pos++
		if flags&2 != 0 {
			break
		}
	}
	if last < 0 {
		return stLength, nil
	}
	le.PutUint16(o, 9)
	le.PutUint16(o[2:], 72)
	le.PutUint32(o[4:], uint32(len(o)-8))
	return stOK, o
}

func (h *handle) query(b []byte) (uint32, []byte) {
	typ, class, room := b[2], b[3], int(le.Uint32(b[4:]))
	e, err := h.stat()
	if err != nil {
		return status(err), nil
	}
	var o []byte
	u32 := func(v ...uint32) {
		for _, x := range v {
			o = le.AppendUint32(o, x)
		}
	}
	u64 := func(v ...uint64) {
		for _, x := range v {
			o = le.AppendUint64(o, x)
		}
	}
	name := func(s string) {
		n := utf(s)
		u32(uint32(len(n)))
		o = append(o, n...)
	}
	basic := func() { o = append(o, make([]byte, 32)...); putTimes(o[len(o)-32:], e.mt); u32(attrs(e), 0) }
	flag := func(b bool) byte {
		if b {
			return 1
		}
		return 0
	}
	standard := func() {
		u64(alloc(e.size), uint64(e.size))
		u32(1)
		o = append(o, flag(h.del), flag(e.dir), 0, 0)
	}
	full := strings.ReplaceAll(strings.TrimPrefix(h.path, "/"+h.tree.bucket), "/", `\`)
	if full == "" {
		full = `\`
	}
	switch {
	case typ == 1 && class == 4:
		basic()
	case typ == 1 && class == 5:
		standard()
	case typ == 1 && class == 6:
		u64(inode(h.path))
	case typ == 1 && class == 7:
		u32(0)
	case typ == 1 && class == 8:
		u32(0x1f01ff)
	case typ == 1 && class == 14:
		u64(0)
	case typ == 1 && (class == 16 || class == 17):
		u32(0)
	case typ == 1 && class == 18:
		basic()
		standard()
		u64(inode(h.path))
		u32(0, 0x1f01ff)
		u64(0)
		u32(0, 0)
		name(full)
	case typ == 1 && class == 21: // nie ma krótkich nazw 8.3
		return stNotFound, nil
	case typ == 1 && class == 22: // jedyny strumień: treść
		if e.dir {
			return stOK, info(nil)
		}
		n := utf("::$DATA")
		u32(0, uint32(len(n)))
		u64(uint64(e.size), alloc(e.size))
		o = append(o, n...)
	case typ == 1 && class == 34:
		o = make([]byte, 32)
		putTimes(o, e.mt)
		u64(alloc(e.size), uint64(e.size))
		u32(attrs(e), 0)
	case typ == 1 && class == 35:
		u32(attrs(e), 0)
	case typ == 1 && class == 48:
		name(strings.TrimPrefix(full, `\`))
	case typ == 2 && class == 1:
		n := utf(h.tree.bucket)
		u64(filetime(time.Unix(0, 0)))
		u32(uint32(inode(h.tree.bucket)), uint32(len(n)))
		o = append(append(o, 0, 0), n...)
	case typ == 2 && (class == 3 || class == 7):
		total, free := h.fs.Space(h.tree.bucket)
		if u64(uint64(total)/4096, uint64(free)/4096); class == 7 {
			u64(uint64(free) / 4096)
		}
		u32(8, 512)
	case typ == 2 && class == 4:
		u32(7, 0x20)
	case typ == 2 && class == 5:
		u32(0x7, 255) // rozróżnia i zachowuje wielkość liter, nazwy w Unicode
		name("NTFS")
	case typ == 2 && class == 8:
		o = make([]byte, 64)
	case typ == 2 && class == 11:
		u32(512, 4096, 4096, 4096, 3, 0, 0)
	case typ == 3: // uprawnienia ustala klucz, nie plik
		o = append(o, 1, 0, 4, 0x80)
		o = append(o, make([]byte, 16)...)
	default:
		return stInfoClass, nil
	}
	if len(o) > room {
		if typ == 3 || room < 8 {
			return stLength, nil
		}
		return stOverflow, info(o[:room])
	}
	return stOK, info(o)
}

func info(d []byte) []byte {
	o := make([]byte, 8, 9+len(d))
	le.PutUint16(o, 9)
	le.PutUint16(o[2:], 72)
	le.PutUint32(o[4:], uint32(len(d)))
	if len(d) == 0 {
		return append(o, 0)
	}
	return append(o, d...)
}

func (h *handle) set(m, b []byte) (uint32, []byte) {
	typ, class := b[2], b[3]
	d, ok := part(m, int(le.Uint16(b[8:])), int(le.Uint32(b[4:])))
	if !ok {
		return stInvalid, nil
	}
	done := []byte{2, 0}
	if typ == 3 {
		return stOK, done // praw plików nie ma; część programów próbuje je skopiować
	}
	if typ != 1 {
		return stUnsupported, nil
	}
	short := func(n int) bool { return len(d) < n }
	switch class {
	case 4, 14, 15, 16: // czasy i atrybuty ustala junk-cloud
		return stOK, done
	case 13, 64:
		if short(1) {
			return stLength, nil
		}
		if d[0]&1 != 0 {
			if st := h.deletable(); st != stOK {
				return st, nil
			}
		}
		h.del = d[0]&1 != 0
		return stOK, done
	case 19, 20:
		if short(8) || h.n == nil {
			return stInvalid, nil
		}
		n := int64(le.Uint64(d))
		if n < 0 || n > 1<<50 {
			return stInvalid, nil
		}
		h.n.mu.Lock()
		defer h.n.mu.Unlock()
		if class == 19 && n >= h.n.size { // rezerwacja miejsca nie zmienia wielkości
			return stOK, done
		}
		if n == h.n.size {
			return stOK, done
		}
		return status(h.resize(n)), done
	case 10, 65:
		if short(20) {
			return stLength, nil
		}
		nm, ok := part(d, 20, int(le.Uint32(d[16:])))
		if !ok {
			return stInvalid, nil
		}
		to, st := h.tree.name(nm)
		if st != stOK {
			return st, nil
		}
		return h.rename(to, d[0]&1 != 0), done
	}
	return stUnsupported, nil
}

func (h *handle) deletable() uint32 {
	if !h.fs.CanDelete(h.path) || h.path == "/"+h.tree.bucket {
		return stDenied
	}
	if h.n == nil {
		x := &handle{c: h.c, tree: h.tree, fs: h.fs, path: h.path}
		if err := x.entries("*"); err != nil {
			return status(err)
		}
		if len(x.ls) > 2 {
			return stNotEmpty
		}
	}
	return stOK
}

func (h *handle) rename(to string, replace bool) uint32 {
	s := h.c.s
	if to == h.path {
		return stOK
	}
	if e, err := s.stat(h.c.ctx, h.fs, to); err == nil {
		if !replace || e.dir {
			return stCollision
		}
		if s.find(to) != nil {
			return stDenied // ktoś ma go otwartego
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return status(err)
	}
	if h.n == nil {
		s.mu.Lock()
		for p := range s.nodes {
			if strings.HasPrefix(p, h.path+"/") {
				s.mu.Unlock()
				return stDenied
			}
		}
		s.mu.Unlock()
		if err := h.fs.Rename(h.c.ctx, h.path, to); err != nil {
			return status(err)
		}
		h.path = to
		return stOK
	}
	n := h.n
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.commit(h); err != nil { // najpierw treść pod starą nazwą
		return status(err)
	}
	if err := h.fs.Rename(h.c.ctx, n.path, to); err != nil {
		return status(err)
	}
	s.mu.Lock()
	if s.nodes[n.path] == n {
		delete(s.nodes, n.path)
	}
	n.path = to
	s.nodes[to] = n
	s.mu.Unlock()
	h.path = to
	return stOK
}
