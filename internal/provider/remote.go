package provider

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/textproto"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/jlaffaye/ftp"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// session to jedno połączenie z serwerem plików; wykonuje jedną operację naraz.
type session interface {
	put(name string, r io.Reader) error
	open(name string, off, n int64) (io.ReadCloser, error)
	size(name string) (int64, error)
	rename(from, to string) error
	remove(name string) error
	mkdir(name string) error
	list(dir string) ([]string, error)
	usage(dir string) (Usage, error)
	close()
}

// remote to wspólny sterownik FTP, SFTP i SMB: pula połączeń, zapis przez
// plik tymczasowy i sprawdzenie rozmiaru.
type remote struct {
	root string
	dial func(context.Context) (session, error)

	mu    sync.Mutex
	idle  []idleSession
	dirs  map[string]bool
	free  atomic.Int64
	known atomic.Bool
}

type idleSession struct {
	s session
	t *time.Timer
}

const (
	idleKeep = 45 * time.Second // krócej niż connTimeout
	minFree  = 512 << 20
)

func newRemote(typ, root string, p, sec map[string]string) (Driver, error) {
	host := strings.TrimSpace(p["host"])
	if host == "" {
		return nil, errors.New("podaj adres serwera")
	}
	port := map[string]string{"ftp": "21", "sftp": "22", "smb": "445"}[typ]
	if p["tls"] == "implicit" {
		port = "990"
	}
	if h, x, err := net.SplitHostPort(host); err == nil {
		host, port = h, x
	}
	root = strings.TrimPrefix(root, "./")
	if typ == "smb" {
		root = strings.Trim(root, "/")
	}
	if root = path.Clean(root); root == "." || root == "/" {
		return nil, errors.New("podaj własny folder dla junk-cloud")
	}
	d := &remote{root: root, dirs: map[string]bool{}}
	addr := net.JoinHostPort(strings.Trim(host, "[]"), port)
	switch typ {
	case "ftp":
		d.dial = func(ctx context.Context) (session, error) {
			return dialFTP(ctx, addr, host, p["user"], sec["password"], p["tls"], p["insecure"] == "true")
		}
	case "sftp":
		if p["hostkey"] == "" {
			return nil, errors.New("brak odcisku klucza serwera SFTP")
		}
		var auth []ssh.AuthMethod
		if k := sec["key"]; k != "" {
			s, err := ssh.ParsePrivateKey([]byte(strings.TrimSpace(k) + "\n"))
			if err != nil {
				return nil, errors.New("klucz prywatny SSH jest nieprawidłowy albo ma hasło")
			}
			auth = append(auth, ssh.PublicKeys(s))
		}
		if w := sec["password"]; w != "" {
			auth = append(auth, ssh.Password(w))
		}
		d.dial = func(ctx context.Context) (session, error) { return dialSFTP(ctx, addr, p["user"], p["hostkey"], auth) }
	case "smb":
		if p["share"] == "" {
			return nil, errors.New("podaj nazwę udziału")
		}
		d.dial = func(ctx context.Context) (session, error) {
			return dialSMB(ctx, addr, p["share"], p["domain"], p["user"], sec["password"])
		}
	}
	return d, nil
}

func (d *remote) take() session {
	d.mu.Lock()
	defer d.mu.Unlock()
	for len(d.idle) > 0 {
		x := d.idle[len(d.idle)-1]
		d.idle = d.idle[:len(d.idle)-1]
		if x.t.Stop() {
			return x.s
		}
	}
	return nil
}

func (d *remote) give(s session) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.idle = append(d.idle, idleSession{s, time.AfterFunc(idleKeep, func() {
		d.mu.Lock()
		for i, x := range d.idle {
			if x.s == s {
				d.idle = append(d.idle[:i], d.idle[i+1:]...)
				break
			}
		}
		d.mu.Unlock()
		s.close()
	})})
}

// with wykonuje f na połączeniu z puli. Stare połączenie mógł zerwać serwer,
// więc wtedy próbuje raz na nowym. keep=true: f przejmuje połączenie.
func (d *remote) with(ctx context.Context, f func(session) (keep bool, err error)) error {
	for {
		s := d.take()
		reused := s != nil
		if s == nil {
			var err error
			if s, err = d.dial(ctx); err != nil {
				return err
			}
		}
		stop := context.AfterFunc(ctx, s.close)
		keep, err := f(s)
		alive := stop()
		if err == nil || errors.Is(err, ErrNotExist) {
			if !alive {
				return errors.Join(ctx.Err(), err)
			}
			if !keep {
				d.give(s)
			}
			return err
		}
		s.close()
		if !reused || ctx.Err() != nil {
			return err
		}
	}
}

func (d *remote) do(ctx context.Context, f func(session) error) error {
	return d.with(ctx, func(s session) (bool, error) { return false, f(s) })
}

func (d *remote) mkdirs(s session, dir string) error {
	d.mu.Lock()
	ok := d.dirs[dir]
	d.mu.Unlock()
	if ok || dir == "." || dir == "/" {
		return nil
	}
	if err := d.mkdirs(s, path.Dir(dir)); err != nil {
		return err
	}
	if err := s.mkdir(dir); err != nil {
		if _, e := s.list(dir); e != nil { // błąd jest zwykły, gdy folder już istnieje
			return fmt.Errorf("tworzenie folderu %s: %w", dir, err)
		}
	}
	d.mu.Lock()
	d.dirs[dir] = true
	d.mu.Unlock()
	return nil
}

func (d *remote) Put(ctx context.Context, blob string, size int64, body Body) (string, error) {
	if d.known.Load() && d.free.Load()-size < minFree {
		return "", ErrFull
	}
	full := path.Join(d.root, blob)
	err := d.do(ctx, func(s session) error {
		if err := d.mkdirs(s, path.Dir(full)); err != nil {
			return err
		}
		r, err := body()
		if err != nil {
			return err
		}
		defer r.Close()
		// Kawałek ma losową nazwę, więc stała nazwa tymczasowa nie koliduje,
		// a nieudana próba zostanie nadpisana.
		tmp := full + ".part"
		if err := s.put(tmp, r); err != nil {
			d.mu.Lock()
			clear(d.dirs) // ktoś mógł usunąć foldery
			d.mu.Unlock()
			return notExistIsErr(err)
		}
		if n, err := s.size(tmp); err != nil {
			return notExistIsErr(err)
		} else if n != size {
			return fmt.Errorf("serwer zapisał %d z %d bajtów", n, size)
		}
		if err := s.rename(tmp, full); err != nil {
			s.remove(full) // część serwerów nie nadpisuje przy zmianie nazwy
			return notExistIsErr(s.rename(tmp, full))
		}
		return nil
	})
	if err == nil {
		d.free.Add(-size)
	}
	return "", err
}

func notExistIsErr(err error) error {
	if errors.Is(err, ErrNotExist) {
		return errors.New("serwer zgubił plik w trakcie zapisu")
	}
	return err
}

// missing odróżnia brak pliku od zniknięcia całego dysku (np. odmontowanego).
func (d *remote) missing(ctx context.Context) error {
	return d.do(ctx, func(s session) error {
		if _, err := s.list(d.root); err != nil {
			return errors.New("na serwerze nie ma folderu junk-cloud (odłączony dysk?)")
		}
		return ErrNotExist
	})
}

func (d *remote) Get(ctx context.Context, blob, _ string, off, n int64) (io.ReadCloser, error) {
	var out io.ReadCloser
	err := d.with(ctx, func(s session) (bool, error) {
		r, err := s.open(path.Join(d.root, blob), off, n)
		if err != nil {
			return false, err
		}
		out = &pooled{r: r, left: n, d: d, s: s, stop: context.AfterFunc(ctx, s.close)}
		return true, nil
	})
	if errors.Is(err, ErrNotExist) {
		err = d.missing(ctx)
	}
	return out, err
}

// pooled oddaje połączenie do puli dopiero po zamknięciu pliku.
type pooled struct {
	r    io.ReadCloser
	left int64
	d    *remote
	s    session
	stop func() bool
	bad  bool
	once sync.Once
}

func (p *pooled) Read(b []byte) (int, error) {
	if p.left <= 0 {
		return 0, io.EOF
	}
	n, err := p.r.Read(b[:min(int64(len(b)), p.left)])
	p.left -= int64(n)
	if err != nil && err != io.EOF {
		p.bad = true
	}
	return n, err
}

func (p *pooled) Close() error {
	p.once.Do(func() {
		if err := p.r.Close(); err != nil {
			p.bad = true
		}
		if !p.stop() || p.bad {
			p.s.close()
			return
		}
		p.d.give(p.s)
	})
	return nil
}

func (d *remote) Delete(ctx context.Context, blob, _ string) error {
	err := d.do(ctx, func(s session) error { return s.remove(path.Join(d.root, blob)) })
	if errors.Is(err, ErrNotExist) {
		return d.missing(ctx)
	}
	return err
}

func (d *remote) List(ctx context.Context, dir string) (o []string, err error) {
	err = d.do(ctx, func(s session) error {
		l, err := s.list(path.Join(d.root, dir))
		o = nil
		for _, n := range l {
			if !strings.HasSuffix(n, ".part") {
				o = append(o, n)
			}
		}
		return err
	})
	if errors.Is(err, ErrNotExist) {
		err = nil
	}
	return o, err
}

func (d *remote) Ping(ctx context.Context) (u Usage, err error) {
	err = d.do(ctx, func(s session) error {
		if err := d.mkdirs(s, d.root); err != nil {
			return err
		}
		if _, err := s.list(d.root); err != nil {
			return notExistIsErr(fmt.Errorf("folder junk-cloud: %w", err))
		}
		u, _ = s.usage(d.root) // nie każdy serwer to podaje
		return nil
	})
	if err != nil {
		d.mu.Lock()
		clear(d.dirs)
		d.mu.Unlock()
	} else if u.Limit > 0 {
		d.free.Store(u.Limit - u.Used)
		d.known.Store(true)
	}
	return u, err
}

const connTimeout = 90 * time.Second

// activeConn zrywa połączenie, na którym nic się nie dzieje.
type activeConn struct{ net.Conn }

func (c activeConn) Read(b []byte) (int, error) {
	c.SetDeadline(time.Now().Add(connTimeout))
	return c.Conn.Read(b)
}

func (c activeConn) Write(b []byte) (int, error) {
	c.SetDeadline(time.Now().Add(connTimeout))
	return c.Conn.Write(b)
}

func dialTCP(ctx context.Context, addr string) (net.Conn, error) {
	c, err := (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return activeConn{c}, nil
}

// ---- FTP ----

type ftpSession struct {
	c     *ftp.ServerConn
	home  string // folder po zalogowaniu; względem niego są ścieżki bez "/"
	mu    sync.Mutex
	conns []net.Conn
}

func dialFTP(ctx context.Context, addr, host, user, pass, mode string, insecure bool) (session, error) {
	s := &ftpSession{}
	tc := &tls.Config{ServerName: host, InsecureSkipVerify: insecure, MinVersion: tls.VersionTLS12, ClientSessionCache: tls.NewLRUClientSessionCache(4)}
	first := true
	dial := func(_, a string) (net.Conn, error) {
		cx := context.Background()
		if first {
			cx = ctx
		}
		c, err := dialTCP(cx, a)
		if err != nil {
			return nil, err
		}
		// Przy jawnym TLS połączenie sterujące szyfruje sama biblioteka.
		if mode == "implicit" || (mode == "explicit" && !first) {
			c = tls.Client(c, tc)
		}
		first = false
		s.mu.Lock()
		if len(s.conns) > 1 {
			s.conns = s.conns[:1] // poprzednie połączenie danych jest już zamknięte
		}
		s.conns = append(s.conns, c)
		s.mu.Unlock()
		return c, nil
	}
	o := []ftp.DialOption{ftp.DialWithDialFunc(dial), ftp.DialWithShutTimeout(30 * time.Second)}
	if mode == "explicit" {
		o = append(o, ftp.DialWithExplicitTLS(tc))
	}
	c, err := ftp.Dial(addr, o...)
	if err != nil {
		s.closeAll()
		return nil, err
	}
	s.c = c
	if err := c.Login(user, pass); err != nil {
		s.close()
		return nil, fmt.Errorf("logowanie FTP: %w", err)
	}
	if s.home, err = c.CurrentDir(); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func ftperr(err error) error {
	var e *textproto.Error
	if errors.As(err, &e) && e.Code == ftp.StatusFileUnavailable {
		return fmt.Errorf("%w: %s", ErrNotExist, e.Msg)
	}
	return err
}

// abs: pełna ścieżka, bo listowanie zmienia bieżący folder.
func (s *ftpSession) abs(n string) string {
	if strings.HasPrefix(n, "/") {
		return n
	}
	return path.Join("/", s.home, n)
}

func (s *ftpSession) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.Close()
	}
}
func (s *ftpSession) close()                          { s.closeAll() }
func (s *ftpSession) put(n string, r io.Reader) error { return ftperr(s.c.Stor(s.abs(n), r)) }
func (s *ftpSession) size(n string) (int64, error) {
	x, err := s.c.FileSize(s.abs(n))
	return x, ftperr(err)
}
func (s *ftpSession) rename(a, b string) error    { return ftperr(s.c.Rename(s.abs(a), s.abs(b))) }
func (s *ftpSession) remove(n string) error       { return ftperr(s.c.Delete(s.abs(n))) }
func (s *ftpSession) mkdir(n string) error        { return ftperr(s.c.MakeDir(s.abs(n))) }
func (s *ftpSession) usage(string) (Usage, error) { return Usage{}, nil }
func (s *ftpSession) list(dir string) ([]string, error) {
	// Serwery różnie odpowiadają na listę nieistniejącego folderu, więc
	// najpierw trzeba do niego wejść.
	if err := s.c.ChangeDir(s.abs(dir)); err != nil {
		return nil, ftperr(err)
	}
	l, err := s.c.List("")
	var o []string
	for _, e := range l {
		if e.Type == ftp.EntryTypeFile {
			o = append(o, e.Name)
		}
	}
	return o, ftperr(err)
}

type ftpBody struct {
	r    *ftp.Response
	left int64
	size int64
}

func (b *ftpBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}

// Close po przerwanym pobieraniu: serwer może odpowiedzieć błędem, a wtedy
// połączenie jest porzucane zamiast wracać do puli.
func (b *ftpBody) Close() error {
	if b.left > 0 || b.size > 0 {
		b.r.SetDeadline(time.Now())
		b.r.Close()
		return errors.New("pobieranie przerwane")
	}
	return b.r.Close()
}

func (s *ftpSession) open(n string, off, cnt int64) (io.ReadCloser, error) {
	sz, err := s.c.FileSize(s.abs(n))
	if err != nil {
		return nil, ftperr(err)
	}
	r, err := s.c.RetrFrom(s.abs(n), uint64(off))
	if err != nil {
		return nil, ftperr(err)
	}
	return &ftpBody{r: r, left: min(cnt, sz-off), size: max(0, sz-off-cnt)}, nil
}

// ---- SFTP ----

type sftpSession struct {
	c  *sftp.Client
	sc *ssh.Client
}

// HostKey pobiera odcisk klucza serwera SSH (przy dodawaniu dysku).
func HostKey(ctx context.Context, host string) (string, error) {
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(strings.Trim(host, "[]"), "22")
	}
	c, err := dialTCP(ctx, host)
	if err != nil {
		return "", err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	var fp string
	done := errors.New("mam klucz")
	_, _, _, err = ssh.NewClientConn(c, host, &ssh.ClientConfig{User: "x", HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
		fp = ssh.FingerprintSHA256(k)
		return done
	}})
	if fp == "" {
		return "", err
	}
	return fp, nil
}

func dialSFTP(ctx context.Context, addr, user, fp string, auth []ssh.AuthMethod) (session, error) {
	c, err := dialTCP(ctx, addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	sc, ch, rq, err := ssh.NewClientConn(c, addr, &ssh.ClientConfig{User: user, Auth: auth, HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error {
		if got := ssh.FingerprintSHA256(k); got != fp {
			return fmt.Errorf("serwer SFTP ma inny klucz niż przy dodawaniu (%s)", got)
		}
		return nil
	}})
	if err != nil {
		c.Close()
		return nil, err
	}
	cl := ssh.NewClient(sc, ch, rq)
	f, err := sftp.NewClient(cl, sftp.UseConcurrentWrites(true))
	if err != nil {
		cl.Close()
		return nil, err
	}
	return &sftpSession{f, cl}, nil
}

func fserr(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %v", ErrNotExist, err)
	}
	return err
}

func names(l []fs.FileInfo) []string {
	var o []string
	for _, i := range l {
		if i.Mode().IsRegular() {
			o = append(o, i.Name())
		}
	}
	return o
}

func (s *sftpSession) close()                       { s.sc.Close() }
func (s *sftpSession) rename(a, b string) error     { return fserr(s.c.PosixRename(a, b)) }
func (s *sftpSession) remove(n string) error        { return fserr(s.c.Remove(n)) }
func (s *sftpSession) mkdir(n string) error         { return fserr(s.c.Mkdir(n)) }
func (s *sftpSession) size(n string) (int64, error) { i, err := s.c.Stat(n); return infoSize(i, err) }

func infoSize(i fs.FileInfo, err error) (int64, error) {
	if err != nil {
		return 0, fserr(err)
	}
	return i.Size(), nil
}

func (s *sftpSession) list(d string) ([]string, error) {
	l, err := s.c.ReadDir(d)
	return names(l), fserr(err)
}

func (s *sftpSession) usage(d string) (Usage, error) {
	v, err := s.c.StatVFS(d)
	if err != nil {
		return Usage{}, err
	}
	b := v.Frsize
	return Usage{Used: int64((v.Blocks - v.Bavail) * b), Limit: int64(v.Blocks * b)}, nil
}

func (s *sftpSession) put(n string, r io.Reader) error {
	f, err := s.c.Create(n)
	if err != nil {
		return fserr(err)
	}
	_, err = f.ReadFromWithConcurrency(r, 32)
	return fserr(errors.Join(err, f.Close()))
}

func (s *sftpSession) open(n string, off, cnt int64) (io.ReadCloser, error) {
	f, err := s.c.Open(n)
	if err != nil {
		return nil, fserr(err)
	}
	// Duże porcje: biblioteka pobiera je wieloma zapytaniami naraz.
	return section{bufio.NewReaderSize(io.NewSectionReader(f, off, cnt), 1<<20), f}, nil
}

// ---- SMB ----

type smbSession struct {
	c  net.Conn
	ss *smb2.Session
	s  *smb2.Share
}

func dialSMB(ctx context.Context, addr, share, domain, user, pass string) (session, error) {
	c, err := dialTCP(ctx, addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	ss, err := (&smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: user, Password: pass, Domain: domain}}).DialConn(ctx, c, addr)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("logowanie SMB: %w", err)
	}
	// Sesja żyje dłużej niż zapytanie, które ją otworzyło.
	ss = ss.WithContext(context.Background())
	s, err := ss.Mount(share)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("udział %s: %w", share, err)
	}
	return &smbSession{c, ss, s}, nil
}

func win(p string) string { return strings.ReplaceAll(p, "/", `\`) }

func (s *smbSession) close()                   { s.c.Close() }
func (s *smbSession) rename(a, b string) error { return fserr(s.s.Rename(win(a), win(b))) }
func (s *smbSession) remove(n string) error    { return fserr(s.s.Remove(win(n))) }
func (s *smbSession) mkdir(n string) error     { return fserr(s.s.Mkdir(win(n), 0o700)) }
func (s *smbSession) size(n string) (int64, error) {
	i, err := s.s.Stat(win(n))
	return infoSize(i, err)
}

func (s *smbSession) list(d string) ([]string, error) {
	l, err := s.s.ReadDir(win(d))
	return names(l), fserr(err)
}

func (s *smbSession) usage(d string) (Usage, error) {
	v, err := s.s.Statfs(win(d))
	if err != nil {
		return Usage{}, err
	}
	b := int64(v.BlockSize()) // biblioteka podaje tu cały klaster
	t := int64(v.TotalBlockCount()) * b
	return Usage{Used: t - int64(v.AvailableBlockCount())*b, Limit: t}, nil
}

func (s *smbSession) put(n string, r io.Reader) error {
	f, err := s.s.Create(win(n))
	if err != nil {
		return fserr(err)
	}
	_, err = f.ReadFrom(r)
	return fserr(errors.Join(err, f.Sync(), f.Close()))
}

func (s *smbSession) open(n string, off, cnt int64) (io.ReadCloser, error) {
	f, err := s.s.Open(win(n))
	if err != nil {
		return nil, fserr(err)
	}
	return section{bufio.NewReaderSize(io.NewSectionReader(f, off, cnt), 1<<20), f}, nil
}
