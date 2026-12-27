package smb

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	smb2 "github.com/cloudsoda/go-smb2"

	"junkcloud/internal/crypt"
	"junkcloud/internal/engine"
	"junkcloud/internal/provider"
	"junkcloud/internal/s3api"
	"junkcloud/internal/store"
)

func setup(t *testing.T) (*engine.Engine, *Server, string) {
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
	for b, sh := range map[string][]string{"jeden": {"smb"}, "ukryty": {"sftp"}} {
		s.Put(store.Write{Kind: store.KBucket, Key: b, Doc: store.Bucket{Name: b, Mirror: [][]string{{"p"}}, Ack: "safe", ChunkSize: 4 << 20, Share: sh}})
	}
	for id, k := range map[string]store.S3Key{
		"PELNY": {Buckets: []string{"*"}, Read: true, Write: true, Delete: true, Kind: "smb"},
		"CZYTA": {Buckets: []string{"*"}, Read: true},
		"S3":    {Buckets: []string{"*"}, Read: true, Kind: "s3"},
	} {
		k.ID, k.Secret = id, e.Seal("tajne", s3api.SecretAAD(id))
		s.Put(store.Write{Kind: store.KS3Key, Key: id, Doc: k})
	}
	m, err := New(e, filepath.Join(dir, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	go m.Serve(ctx, ln)
	t.Cleanup(func() { stop(); e.Wait(); s.Close() })
	return e, m, ln.Addr().String()
}

func dial(t *testing.T, addr, user, pass string) (*smb2.Session, error) {
	d := &smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: user, Password: pass}}
	s, err := d.Dial(context.Background(), addr)
	if err == nil {
		t.Cleanup(func() { s.Logoff() })
	}
	return s, err
}

func TestSMB(t *testing.T) {
	e, _, addr := setup(t)
	for _, x := range [][2]string{{"PELNY", "zle"}, {"NIKT", "tajne"}, {"S3", "tajne"}, {"", ""}} {
		if _, err := dial(t, addr, x[0], x[1]); err == nil {
			t.Fatal("zalogowano:", x)
		}
	}
	s, err := dial(t, addr, "pelny", "tajne")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mount("ukryty"); err == nil {
		t.Fatal("widać bucket niewystawiony przez Sambę")
	}
	f, err := s.Mount("jeden")
	if err != nil {
		t.Fatal(err)
	}
	d := crypt.Random(9<<20 + 77)
	if err := f.MkdirAll("Zdjęcia/ślub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("Zdjęcia/ślub/film.mp4", d, 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := f.ReadFile("Zdjęcia/ślub/film.mp4"); err != nil || !bytes.Equal(b, d) {
		t.Fatal("treść", len(b), err)
	}
	if _, v, err := e.S.Head("jeden", "Zdjęcia/ślub/film.mp4"); err != nil || v.Size != int64(len(d)) {
		t.Fatal("w buckecie", err)
	}
	// zapis w środku istniejącego pliku, skrócenie, dopisanie
	h, err := f.OpenFile("Zdjęcia/ślub/film.mp4", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.WriteAt([]byte("środek"), 5<<20)
	h.Truncate(6 << 20)
	h.WriteAt([]byte("koniec"), 6<<20)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), d[:6<<20]...), "koniec"...)
	copy(want[5<<20:], "środek")
	if b, err := f.ReadFile("Zdjęcia/ślub/film.mp4"); err != nil || !bytes.Equal(b, want) {
		t.Fatal("po zmianie", len(b), err)
	}
	// nowy plik widać, zanim zostanie zamknięty
	h, err = f.Create("nowy.txt")
	if err != nil {
		t.Fatal(err)
	}
	h.Write([]byte("abc"))
	if i, err := f.Stat("nowy.txt"); err != nil || i.Size() != 3 {
		t.Fatal("otwarty plik", i, err)
	}
	if l, err := f.ReadDir(""); err != nil || len(l) != 2 {
		t.Fatal("lista", l, err)
	}
	h.Close()
	if err := f.Rename("nowy.txt", "Zdjęcia/inny.txt"); err != nil {
		t.Fatal(err)
	}
	if b, _ := f.ReadFile("Zdjęcia/inny.txt"); string(b) != "abc" {
		t.Fatal(string(b))
	}
	if f.Remove("Zdjęcia") == nil {
		t.Fatal("usunięto niepusty folder")
	}
	if err := f.Remove("Zdjęcia/inny.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("Zdjęcia/inny.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := f.WriteFile("../ukryty/x", []byte("x"), 0o644); err == nil {
		t.Fatal("wyjście poza udział")
	}
	if _, err := f.Statfs(""); err != nil {
		t.Fatal(err)
	}
	// dużo plików: lista w kilku odpowiedziach
	for i := range 300 {
		e.PutObject(context.Background(), must(e.Bucket("jeden")), "wiele/"+strings.Repeat("n", 100)+string(rune('a'+i%26))+strings.Repeat("x", i/26), "", nil, strings.NewReader("1"), nil)
	}
	if l, err := f.ReadDir("wiele"); err != nil || len(l) != 300 {
		t.Fatal("długa lista", len(l), err)
	}
}

func must(b *engine.Bucket, err error) *engine.Bucket {
	if err != nil {
		panic(err)
	}
	return b
}

func TestReadOnlyAndDrop(t *testing.T) {
	e, _, addr := setup(t)
	s, err := dial(t, addr, "CZYTA", "tajne")
	if err != nil {
		t.Fatal(err)
	}
	e.PutObject(context.Background(), must(e.Bucket("jeden")), "a", "", nil, strings.NewReader("treść"), nil)
	f, err := s.Mount("jeden")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := f.ReadFile("a"); err != nil || string(b) != "treść" {
		t.Fatal(string(b), err)
	}
	if f.WriteFile("b", []byte("x"), 0o644) == nil || f.WriteFile("a", []byte("x"), 0o644) == nil || f.Remove("a") == nil || f.Rename("a", "c") == nil || f.Mkdir("d", 0) == nil {
		t.Fatal("klucz do odczytu zmienia pliki")
	}
	if b, _ := f.ReadFile("a"); string(b) != "treść" {
		t.Fatal(string(b))
	}
	// zerwane połączenie nie zostawia uciętego pliku
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	w, err := (&smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: "PELNY", Password: "tajne"}}).DialConn(context.Background(), nc, addr)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := w.Mount("jeden")
	h, err := g.Create("urwany")
	if err != nil {
		t.Fatal(err)
	}
	h.Write(crypt.Random(3 << 20))
	nc.Close()
	time.Sleep(300 * time.Millisecond)
	if _, _, err := e.S.Head("jeden", "urwany"); err == nil {
		t.Fatal("urwany plik został")
	}
	if _, err := f.Stat("urwany"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// Sterownik Samby junk-cloud musi działać z jego własnym serwerem.
func TestDriver(t *testing.T) {
	_, _, addr := setup(t)
	d, err := provider.New("smb", "x", "jc", map[string]string{"host": addr, "user": "PELNY", "share": "jeden"}, map[string]string{"password": "tajne"})
	if err != nil {
		t.Fatal(err)
	}
	provider.Contract(t, d)
}

// Śmieci od niezalogowanego nie mogą zatrzymać serwera.
func FuzzPacket(f *testing.F) {
	f.Add([]byte("\xfeSMB"), []byte{36, 0, 2, 0, 1})
	f.Fuzz(func(t *testing.T, head, body []byte) {
		a, b := net.Pipe()
		go io.Copy(io.Discard, b)
		c := &conn{s: &Server{guid: make([]byte, 16), nodes: map[string]*node{}}, ctx: context.Background(), c: a, sess: map[uint64]*session{}, trees: map[uint32]*tree{}, open: map[uint64]*handle{}}
		m := make([]byte, 66)
		copy(m, head)
		copy(m, "\xfeSMB")
		le.PutUint16(m[12:], uint16(len(head)%3)) // tylko to, co dostępne bez logowania
		if le.Uint16(m[12:]) == 1 {
			m[12] = 0
		}
		c.packet(append(m[:64], append(body, 0, 0)...))
		unwrap(body)
		challenge(body, "x")
		parseAuth(body)
		a.Close()
		b.Close()
	})
}

// Prawdziwy smbclient, jeśli jest w systemie albo wskazany przez SMBCLIENT.
func TestSmbclient(t *testing.T) {
	bin := os.Getenv("SMBCLIENT")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("smbclient"); err != nil {
			t.Skip("nie ma smbclient")
		}
	}
	_, _, addr := setup(t)
	h, p, _ := net.SplitHostPort(addr)
	dir := t.TempDir()
	d := crypt.Random(5<<20 + 3)
	os.WriteFile(filepath.Join(dir, "wejscie"), d, 0o600)
	os.WriteFile(filepath.Join(dir, "smb.conf"), []byte("[global]\nclient max protocol = SMB3\n"), 0o600)
	c := exec.Command(bin, "//"+h+"/jeden", "-p", p, "-U", "PELNY%tajne", "-s", filepath.Join(dir, "smb.conf"), "-c",
		"mkdir a; cd a; put wejscie plik.bin; ls; get plik.bin wyjscie; rename plik.bin b.bin; allinfo b.bin; du; del b.bin; cd ..; rmdir a; ls")
	c.Dir = dir
	o, err := c.CombinedOutput()
	t.Logf("%s", o)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "wyjscie")); !bytes.Equal(b, d) || strings.Contains(strings.Replace(string(o), "NT_STATUS_OBJECT_NAME_NOT_FOUND getting alt name", "", 1), "NT_STATUS") {
		t.Fatal("wynik się nie zgadza", len(b))
	}
}
