// Package gate to serwery SFTP i FTP dla bucketów wystawionych w panelu.
package gate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"junkcloud/internal/engine"
	"junkcloud/internal/files"
)

const maxConns = 256

type SFTP struct {
	E   *engine.Engine
	cfg *ssh.ServerConfig
	FP  string // odcisk klucza serwera
	sem chan struct{}
}

// NewSFTP wczytuje klucz serwera, a przy pierwszym starcie go tworzy.
func NewSFTP(e *engine.Engine, keyFile string) (*SFTP, error) {
	b, err := os.ReadFile(keyFile)
	if errors.Is(err, fs.ErrNotExist) {
		_, k, e := ed25519.GenerateKey(rand.Reader)
		if e != nil {
			return nil, e
		}
		p, e := ssh.MarshalPrivateKey(k, "junk-cloud")
		if e != nil {
			return nil, e
		}
		b = pem.EncodeToMemory(p)
		err = os.WriteFile(keyFile, b, 0o600)
	}
	if err != nil {
		return nil, err
	}
	k, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return nil, err
	}
	s := &SFTP{E: e, FP: ssh.FingerprintSHA256(k.PublicKey()), sem: make(chan struct{}, maxConns)}
	s.cfg = &ssh.ServerConfig{MaxAuthTries: 4, ServerVersion: "SSH-2.0-junk-cloud"}
	s.cfg.AddHostKey(k)
	return s, nil
}

func (s *SFTP) Serve(ctx context.Context, ln net.Listener) error {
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
		select {
		case s.sem <- struct{}{}:
			go func() { defer func() { <-s.sem }(); s.conn(ctx, c) }()
		default:
			c.Close()
		}
	}
}

func (s *SFTP) conn(ctx context.Context, c net.Conn) {
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	var view *files.FS
	cfg := *s.cfg
	cfg.PasswordCallback = func(m ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
		f, err := files.Login(s.E, "sftp", m.RemoteAddr().String(), m.User(), string(pass))
		if err != nil {
			time.Sleep(time.Second)
			return nil, err
		}
		view = f
		return nil, nil
	}
	c.SetDeadline(time.Now().Add(30 * time.Second))
	sc, chans, reqs, err := ssh.NewServerConn(c, &cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	c.SetDeadline(time.Time{})
	// Pytanie o życie zamyka połączenia, po których klient zniknął bez słowa.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
			t := time.AfterFunc(30*time.Second, func() { c.Close() })
			_, _, err := sc.SendRequest("keepalive@openssh.com", true, nil)
			t.Stop()
			if err != nil {
				return
			}
		}
	}()
	go ssh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	defer wg.Wait()
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "tylko SFTP")
			continue
		}
		ch, rq, err := nc.Accept()
		if err != nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer ch.Close()
			for r := range rq {
				// Tylko podsystem sftp: żadnej powłoki ani poleceń.
				ok := r.Type == "subsystem" && len(r.Payload) > 4 && string(r.Payload[4:]) == "sftp"
				r.Reply(ok, nil)
				if ok {
					go ssh.DiscardRequests(rq)
					h := &sftpFS{ctx, view}
					srv := sftp.NewRequestServer(ch, sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h}, sftp.WithStartDirectory(view.Home()))
					srv.Serve()
					return
				}
			}
		}()
	}
}

type sftpFS struct {
	ctx context.Context
	f   *files.FS
}

func (h *sftpFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f, err := h.f.OpenFile(h.ctx, r.Filepath, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	i, err := f.Stat()
	if err != nil || i.IsDir() {
		f.Close()
		return nil, errors.Join(err, sftp.ErrSSHFxFailure)
	}
	return &reader{f: f, size: i.Size(), blocks: map[int64][]byte{}}, nil
}

func (h *sftpFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if r.Pflags().Append {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	f, err := h.f.OpenFile(h.ctx, r.Filepath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0)
	if err != nil {
		return nil, err
	}
	return &writer{f: f, wait: map[int64][]byte{}}, nil
}

func (h *sftpFS) Filecmd(r *sftp.Request) error {
	switch r.Method {
	case "Setstat": // czas i prawa ustala junk-cloud; klienci wołają to po każdym zapisie
		return nil
	case "Rename":
		if _, err := h.f.Stat(h.ctx, r.Target); err == nil {
			return os.ErrExist
		}
		return h.f.Rename(h.ctx, r.Filepath, r.Target)
	case "Remove":
		return h.f.Remove(h.ctx, r.Filepath, false)
	case "Rmdir":
		return h.f.Remove(h.ctx, r.Filepath, true)
	case "Mkdir":
		return h.f.Mkdir(h.ctx, r.Filepath, 0)
	}
	return sftp.ErrSSHFxOpUnsupported
}

func (h *sftpFS) PosixRename(r *sftp.Request) error { return h.f.Rename(h.ctx, r.Filepath, r.Target) }

type infos []os.FileInfo

func (l infos) ListAt(o []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(o, l[off:])
	if n < len(o) {
		return n, io.EOF
	}
	return n, nil
}

func (h *sftpFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "Stat":
		i, err := h.f.Stat(h.ctx, r.Filepath)
		return infos{i}, err
	case "List":
		l, err := readDir(h.ctx, h.f, r.Filepath)
		return infos(l), err
	}
	return nil, sftp.ErrSSHFxOpUnsupported
}

func readDir(ctx context.Context, v *files.FS, name string) ([]os.FileInfo, error) {
	f, err := v.OpenFile(ctx, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Readdir(-1)
}

// reader zamienia strumień na odczyt spod dowolnego miejsca. Klient pyta
// o wiele porcji naraz i przychodzą trochę pomieszane, więc ostatnie bloki
// zostają w pamięci, a strumień jest przewijany tylko przy prawdziwym skoku.
type reader struct {
	mu     sync.Mutex
	f      files.File
	size   int64
	next   int64 // numer bloku, który wyda strumień
	blocks map[int64][]byte
}

const (
	blockSize = 256 << 10
	keepBack  = 24
)

func (r *reader) block(n int64) ([]byte, error) {
	if b := r.blocks[n]; b != nil {
		return b, nil
	}
	if n < r.next || n > r.next+keepBack {
		if _, err := r.f.Seek(n*blockSize, io.SeekStart); err != nil {
			return nil, err
		}
		r.next = n
		clear(r.blocks)
	}
	for {
		b := make([]byte, min(blockSize, r.size-r.next*blockSize))
		if _, err := io.ReadFull(r.f, b); err != nil {
			return nil, err
		}
		r.blocks[r.next] = b
		delete(r.blocks, r.next-keepBack)
		r.next++
		if r.next > n {
			return b, nil
		}
	}
}

func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for n < len(p) {
		if off >= r.size {
			return n, io.EOF
		}
		b, err := r.block(off / blockSize)
		if err != nil {
			return n, err
		}
		m := copy(p[n:], b[off%blockSize:])
		n += m
		off += int64(m)
	}
	return n, nil
}

func (r *reader) Close() error { return r.f.Close() }

// writer układa porcje w kolejności. Plik z dziurą nie zostanie zapisany.
type writer struct {
	mu   sync.Mutex
	f    files.File
	next int64
	wait map[int64][]byte
	held int
	err  error
}

const maxHeld = 64 << 20

func (w *writer) WriteAt(p []byte, off int64) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	if off != w.next {
		if off < w.next || w.held+len(p) > maxHeld {
			w.err = errors.New("zapis nie po kolei: wznawianie nie jest obsługiwane, wyślij plik od początku")
			return 0, w.err
		}
		w.wait[off] = append([]byte(nil), p...)
		w.held += len(p)
		return len(p), nil
	}
	for q, held := p, false; len(q) > 0; q, held = w.wait[w.next], true {
		if held {
			delete(w.wait, w.next)
			w.held -= len(q)
		}
		if _, w.err = w.f.Write(q); w.err != nil {
			return 0, w.err
		}
		w.next += int64(len(q))
	}
	return len(p), nil
}

func (w *writer) TransferError(err error) { w.f.TransferError(err) }

func (w *writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil && len(w.wait) > 0 {
		w.err = errors.New("w pliku brakuje fragmentu")
	}
	if w.err != nil {
		w.f.TransferError(w.err)
		w.f.Close()
		return w.err
	}
	return w.f.Close()
}
