package gate

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

type rig struct {
	e         *engine.Engine
	sftp, ftp string
	fp        string
}

func setup(t *testing.T) *rig {
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "db"), "n")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := engine.OpenCache(filepath.Join(dir, "c"), 400<<20)
	e := engine.New(s, c, crypt.Random(32))
	s.OnChange = e.Changed
	ctx, stop := context.WithCancel(context.Background())
	e.Start(ctx)
	disk := filepath.Join(dir, "d")
	os.Mkdir(disk, 0o700)
	provider.InitLocal("p", disk, "")
	s.Put(store.Write{Kind: store.KProvider, Key: "p", Doc: store.Provider{ID: "p", Name: "p", Type: "local", Node: "n", Params: map[string]string{"path": disk, "reserve": "1"}}})
	for b, sh := range map[string][]string{"jeden": {"sftp", "ftp"}, "ukryty": nil} {
		s.Put(store.Write{Kind: store.KBucket, Key: b, Doc: store.Bucket{Name: b, Mirror: [][]string{{"p"}}, Ack: "safe", ChunkSize: 4 << 20, Share: sh}})
	}
	for id, k := range map[string]store.S3Key{
		"pelny": {Buckets: []string{"*"}, Read: true, Write: true, Delete: true},
		"czyta": {Buckets: []string{"*"}, Read: true},
	} {
		k.ID, k.Secret = id, e.Seal("s", s3api.SecretAAD(id))
		s.Put(store.Write{Kind: store.KS3Key, Key: id, Doc: k})
	}
	r := &rig{e: e}
	g, err := NewSFTP(e, filepath.Join(dir, "ssh"))
	if err != nil {
		t.Fatal(err)
	}
	l1, _ := net.Listen("tcp", "127.0.0.1:0")
	go g.Serve(ctx, l1)
	r.sftp, r.fp = l1.Addr().String(), g.FP
	cert, err := SelfSigned(filepath.Join(dir, "cert"))
	if err != nil {
		t.Fatal(err)
	}
	ports, _ := Ports("38100-38199")
	f := &FTP{E: e, Ports: ports, Cert: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert, nil }}
	l2, _ := net.Listen("tcp", "127.0.0.1:0")
	go f.Serve(ctx, l2)
	r.ftp = l2.Addr().String()
	t.Cleanup(func() { stop(); e.Wait(); s.Close() })
	return r
}

// TestDrivers łączy nasze sterowniki FTP i SFTP z naszymi serwerami.
func TestDrivers(t *testing.T) {
	r := setup(t)
	for name, c := range map[string]struct {
		typ string
		p   map[string]string
	}{
		"sftp":       {"sftp", map[string]string{"host": r.sftp, "hostkey": r.fp}},
		"ftp":        {"ftp", map[string]string{"host": r.ftp}},
		"ftp-tls":    {"ftp", map[string]string{"host": r.ftp, "tls": "explicit", "insecure": "true"}},
		"ftp-certxx": {"ftp", map[string]string{"host": r.ftp, "tls": "explicit"}},
		"sftp-klucz": {"sftp", map[string]string{"host": r.sftp, "hostkey": "SHA256:inny"}},
	} {
		t.Run(name, func(t *testing.T) {
			c.p["user"] = "pelny"
			d, err := provider.New(c.typ, "x", "/jeden/jc-"+name, c.p, map[string]string{"password": "s"})
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(name, "xx") || strings.HasSuffix(name, "klucz") {
				if _, err := d.Ping(context.Background()); err == nil {
					t.Fatal("połączono mimo złego certyfikatu lub klucza")
				}
				return
			}
			provider.Contract(t, d)
		})
	}
	if fp, err := provider.HostKey(context.Background(), r.sftp); err != nil || fp != r.fp {
		t.Fatal("odcisk", fp, err)
	}
}

func dial(t *testing.T, r *rig, user, pass string) (*ssh.Client, *sftp.Client, error) {
	c, err := ssh.Dial("tcp", r.sftp, &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.Password(pass)}, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second})
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(func() { c.Close() })
	f, err := sftp.NewClient(c, sftp.UseConcurrentWrites(true))
	return c, f, err
}

func TestSFTP(t *testing.T) {
	r := setup(t)
	if _, _, err := dial(t, r, "pelny", "zle"); err == nil {
		t.Fatal("złe hasło przeszło")
	}
	raw, c, err := dial(t, r, "pelny", "s")
	if err != nil {
		t.Fatal(err)
	}
	if l, err := c.ReadDir("/"); err != nil || len(l) != 1 || l[0].Name() != "jeden" {
		t.Fatal("widać nie to, co trzeba:", l, err)
	}
	if _, err := c.ReadDir("/ukryty"); err == nil {
		t.Fatal("bucket bez SFTP jest dostępny")
	}
	if wd, _ := c.Getwd(); wd != "/jeden" {
		t.Fatal("folder startowy", wd)
	}
	// duży plik: równoległy zapis i odczyt
	d := crypt.Random(21<<20 + 13)
	f, err := c.Create("duży.iso")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFromWithConcurrency(bytes.NewReader(d), 32); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f, err = c.Open("duży.iso")
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := f.WriteTo(&b); err != nil || !bytes.Equal(b.Bytes(), d) {
		t.Fatal("treść", b.Len(), err)
	}
	p := make([]byte, 1000)
	for _, off := range []int64{15 << 20, 100, 20 << 20} { // skoki
		if _, err := f.ReadAt(p, off); err != nil || !bytes.Equal(p, d[off:off+1000]) {
			t.Fatal("skok", off, err)
		}
	}
	f.Close()
	// foldery, zmiana nazwy, usuwanie
	if err := c.Mkdir("a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Rename("duży.iso", "a/b.iso"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveDirectory("a"); err == nil {
		t.Fatal("usunięto niepusty folder")
	}
	if err := c.Remove("a/b.iso"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveDirectory("a"); err != nil {
		t.Fatal(err)
	}
	// zerwane połączenie nie zostawia uciętego pliku
	_, c2, err := dial(t, r, "pelny", "s")
	if err != nil {
		t.Fatal(err)
	}
	f, _ = c2.Create("urwany")
	f.Write(d[:5<<20])
	c2.Close()
	time.Sleep(300 * time.Millisecond)
	if _, err := c.Stat("urwany"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("urwany plik został", err)
	}
	// żadnej powłoki
	s, err := raw.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Run("id"); err == nil {
		t.Fatal("wykonano polecenie")
	}
	// uprawnienia i natychmiastowe odebranie dostępu
	_, ro, err := dial(t, r, "czyta", "s")
	if err != nil {
		t.Fatal(err)
	}
	if f, err := ro.Create("x"); err == nil {
		if f.Close() == nil {
			t.Fatal("zapis kluczem do odczytu")
		}
	}
	var k store.S3Key
	r.e.S.Get(store.KS3Key, "pelny", &k)
	k.Off = true
	r.e.S.Put(store.Write{Kind: store.KS3Key, Key: "pelny", Doc: k})
	if l, err := c.ReadDir("/"); err == nil && len(l) > 0 {
		t.Fatal("wstrzymany klucz nadal działa w otwartej sesji")
	}
}

func TestWriterOrder(t *testing.T) {
	r := setup(t)
	_, c, err := dial(t, r, "pelny", "s")
	if err != nil {
		t.Fatal(err)
	}
	f, _ := c.Create("k")
	f.WriteAt([]byte("cd"), 2)
	f.WriteAt([]byte("ef"), 4)
	f.WriteAt([]byte("ab"), 0)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	g, _ := c.Open("k")
	if b, _ := io.ReadAll(g); string(b) != "abcdef" {
		t.Fatal(string(b))
	}
	f, _ = c.Create("dziura")
	f.WriteAt([]byte("cd"), 2)
	if f.Close() == nil {
		t.Fatal("zapisano plik z dziurą")
	}
}
