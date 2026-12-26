package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

var here = runtime.GOOS + "-" + runtime.GOARCH

func testKey(t *testing.T) ed25519.PrivateKey {
	p, k, _ := ed25519.GenerateKey(nil)
	der, err := x509.MarshalPKIXPublicKey(p)
	if err != nil {
		t.Fatal(err)
	}
	pub = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	t.Cleanup(func() { pub = "" })
	return k
}

func pack(t *testing.T, platform, version string) []byte {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for n, c := range map[string]string{"junk-cloud-" + platform: "#!/bin/sh\necho " + version + "\n", "junk-cloud.service": "unit " + version, "../../etc/passwd": "zło"} {
		w.WriteHeader(&tar.Header{Name: "./" + n, Mode: 0o755, Size: int64(len(c)), Typeflag: tar.TypeReg})
		w.Write([]byte(c))
	}
	w.Close()
	z.Close()
	return b.Bytes()
}

func release(k ed25519.PrivateKey, version, platform string, p []byte) (rel, sig []byte) {
	h := sha256.Sum256(p)
	rel, _ = json.Marshal(Release{version, map[string]string{asset(platform): hex.EncodeToString(h[:])}})
	return rel, ed25519.Sign(k, append([]byte(domain), rel...))
}

func TestEmbeddedKey(t *testing.T) {
	if k, err := publicKey(); err != nil || len(k) != 32 {
		t.Fatal(err)
	}
}

func TestNewer(t *testing.T) {
	for _, x := range []struct {
		a, b string
		want bool
	}{{"0.8.1", "0.8.0", true}, {"0.10.0", "0.9.9", true}, {"1.0.0", "0.99.99", true}, {"0.8.0", "0.8.0", false}, {"0.7.9", "0.8.0", false},
		{"0.9.0-test", "0.8.0", false}, {"0.9.0", "dev", false}, {"", "", false}, {"9999999.0.0", "0.8.0", false}, {"0.9.0\n", "0.8.0", false}} {
		if Newer(x.a, x.b) != x.want {
			t.Errorf("%q > %q = %v", x.a, x.b, !x.want)
		}
	}
}

func TestOnlySignedNewerPack(t *testing.T) {
	k := testKey(t)
	_, other, _ := ed25519.GenerateKey(nil)
	p := pack(t, here, "0.9.0")
	rel, sig := release(k, "0.9.0", here, p)
	if v, b, _, err := read(bytes.NewReader(seal(rel, sig, p)), here, "0.8.0"); err != nil || v != "0.9.0" || !bytes.Equal(b, p) {
		t.Fatal(v, err)
	}
	relabel := bytes.Replace(rel, []byte("0.9.0"), []byte("0.9.1"), 1)
	flip := bytes.Clone(p)
	flip[len(flip)/2] ^= 1
	osig := ed25519.Sign(other, append([]byte(domain), rel...))
	bare := ed25519.Sign(k, rel) // ten sam klucz, ale inny cel podpisu
	bigP := make([]byte, maxPack+1)
	brel, bsig := release(k, "0.9.0", here, bigP)
	for n, x := range map[string]struct {
		b        []byte
		platform string
		cur      string
	}{
		"obcy klucz":          {seal(rel, osig, p), here, "0.8.0"},
		"inny cel podpisu":    {seal(rel, bare, p), here, "0.8.0"},
		"bez podpisu":         {seal(rel, nil, p), here, "0.8.0"},
		"zmieniona wersja":    {seal(relabel, sig, p), here, "0.8.0"},
		"zmieniona treść":     {seal(rel, sig, flip), here, "0.8.0"},
		"ucięta":              {seal(rel, sig, p[:len(p)-1]), here, "0.8.0"},
		"dopisana":            {seal(rel, sig, append(bytes.Clone(p), 0)), here, "0.8.0"},
		"ta sama wersja":      {seal(rel, sig, p), here, "0.9.0"},
		"starsza wersja":      {seal(rel, sig, p), here, "0.10.0"},
		"wersja robocza":      {seal(rel, sig, p), here, "0.8.0-dev"},
		"inny system":         {seal(rel, sig, p), "plan9-mips", "0.8.0"},
		"za duża":             {seal(brel, bsig, bigP), here, "0.8.0"},
		"śmieci":              {bytes.Repeat([]byte("x"), maxMeta*2), here, "0.8.0"},
		"pusta":               {nil, here, "0.8.0"},
		"nagłówek bez paczki": {seal(rel, sig, nil), here, "0.8.0"},
	} {
		if _, _, _, err := read(bytes.NewReader(x.b), x.platform, x.cur); err == nil {
			t.Error("przyjęta paczka:", n)
		}
	}
	_, unit, err := unpack(p, here)
	if err != nil || len(unit) != 1 {
		t.Fatal(err, unit)
	}
}

func TestGrabOnlyPlainFile(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "f")
	os.WriteFile(f, []byte("abc"), 0o600)
	if b, err := grab(f, 10); err != nil || string(b) != "abc" {
		t.Fatal(err)
	}
	os.Symlink(f, d+"/link")
	syscall.Mkfifo(d+"/fifo", 0o600)
	for _, n := range []string{d + "/link", d + "/fifo", d, "/dev/zero"} {
		if _, err := grab(n, 10); err == nil {
			t.Error("przyjęte:", n)
		}
	}
	if _, err := grab(f, 2); err == nil {
		t.Error("przyjęty za duży plik")
	}
}

func TestStoreAndSelfUpdate(t *testing.T) {
	k := testKey(t)
	p := pack(t, here, "0.9.0")
	rel, sig := release(k, "0.9.0", here, p)
	hits, code := 0, 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		switch r.URL.Path {
		case "/latest/download/RELEASE.json":
			w.Write(rel)
		case "/latest/download/RELEASE.sig":
			w.Write(sig)
		case "/download/v0.9.0/" + asset(here):
			w.Write(p)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	old := base
	base = srv.URL
	defer func() { base = old }()
	ctx := context.Background()
	s := &Store{Dir: filepath.Join(t.TempDir(), "w")}
	if _, _, err := s.Bundle(ctx, here); err == nil {
		t.Fatal("paczka bez wydania")
	}
	if i := s.Check(ctx, false); i.Latest != "0.9.0" || i.Error != "" {
		t.Fatal(i)
	}
	n := hits
	if s.Check(ctx, false); hits != n {
		t.Fatal("pyta za często")
	}
	if _, _, err := s.Bundle(ctx, "../../x"); err == nil {
		t.Fatal("obcy system")
	}
	_, b, err := s.Bundle(ctx, here)
	if err != nil {
		t.Fatal(err)
	}
	// GitHub zniknął albo podsuwa starsze wydanie: zostaje to, co znamy.
	code = 500
	s2 := &Store{Dir: s.Dir}
	if i := s2.Check(ctx, false); i.Latest != "0.9.0" || i.Error == "" {
		t.Fatal(i)
	}
	if _, _, err := s2.Bundle(ctx, here); err != nil {
		t.Fatal(err)
	}
	code = 200
	rel, sig = release(k, "0.8.5", here, p)
	if i := (&Store{Dir: s.Dir}).Check(ctx, false); i.Latest != "0.9.0" {
		t.Fatal("cofnięcie wydania", i)
	}
	os.WriteFile(filepath.Join(s.Dir, asset(here)), []byte("podmienione"), 0o600)
	if _, b2, err := s.Bundle(ctx, here); err != nil || !bytes.Equal(b, b2) {
		t.Fatal("uszkodzony plik w magazynie", err)
	}

	// Podmiana bez systemd.
	exe := filepath.Join(t.TempDir(), "junk-cloud")
	os.WriteFile(exe, []byte("stary"), 0o755)
	again := 0
	up := &Target{Version: "0.8.0", exe: exe, dir: t.TempDir(), Restart: func() { again++ }}
	allow := false
	up.Allow = func() bool { return allow }
	if up.Accept(bytes.NewReader(b)) == nil {
		t.Fatal("przyjęta mimo zakazu")
	}
	allow = true
	if err := up.Accept(bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	if up.Accept(bytes.NewReader(b)) == nil || again != 1 {
		t.Fatal("druga aktualizacja naraz")
	}
	x, _ := os.ReadFile(exe)
	o, _ := os.ReadFile(exe + ".old")
	if !strings.Contains(string(x), "0.9.0") || string(o) != "stary" {
		t.Fatal("zła podmiana")
	}
	// Podpisana paczka, której program podaje inną wersję, nie wchodzi.
	bad := pack(t, here, "0.1.0")
	r2, g2 := release(k, "0.9.9", here, bad)
	up = &Target{Version: "0.9.0", exe: exe, dir: t.TempDir(), Restart: func() {}}
	if up.Accept(bytes.NewReader(seal(r2, g2, bad))) == nil {
		t.Fatal("przyjęta zła wersja programu")
	}
	if y, _ := os.ReadFile(exe); !bytes.Equal(x, y) {
		t.Fatal("program ruszony mimo błędu")
	}
}

// Instalacja jako root z podstawionym systemctl: udana i z powrotem.
func TestApply(t *testing.T) {
	k := testKey(t)
	d := t.TempDir()
	o := []*string{&binPath, &unitDir, &resultDir, &dataDir}
	was := []string{binPath, unitDir, resultDir, dataDir}
	t.Cleanup(func() {
		for i := range o {
			*o[i] = was[i]
		}
	})
	binPath, unitDir, resultDir, dataDir = d+"/bin/junk-cloud", d+"/units", d+"/run", d+"/data"
	for _, x := range []string{"bin", "units", "run", "data/updates", "sys"} {
		os.MkdirAll(d+"/"+x, 0o755)
	}
	os.WriteFile(binPath, []byte("#!/bin/sh\necho 0.8.0\n"), 0o755)
	os.WriteFile(unitDir+"/junk-cloud.service", []byte("unit 0.8.0"), 0o644)
	// restart: wersja 0.9.0 zgłasza gotowość, 0.9.1 pada co chwilę.
	fake := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %[1]s/sys/log
v=$(%[1]s/bin/junk-cloud)
case "$1" in
restart) [ "$v" = 0.9.1 ] || { sleep 0.05; printf %%s "$v" > %[1]s/data/updates/ok; };;
show) echo ActiveState=active; [ "$v" = 0.9.1 ] && echo MainPID=$$ || echo MainPID=1;;
esac
`, d)
	os.WriteFile(d+"/sys/systemctl", []byte(fake), 0o755)
	t.Setenv("PATH", d+"/sys:"+os.Getenv("PATH"))
	put := func(v string) {
		p := pack(t, here, v)
		rel, sig := release(k, v, here, p)
		os.WriteFile(dataDir+"/updates/apply", seal(rel, sig, p), 0o600)
	}
	now := func(want, unit string) {
		t.Helper()
		b, _ := os.ReadFile(binPath)
		u, _ := os.ReadFile(unitDir + "/junk-cloud.service")
		if !strings.Contains(string(b), want) || string(u) != "unit "+unit {
			t.Fatalf("%s / %s", b, u)
		}
	}
	if err := Apply("0.8.0"); err != nil { // nie ma czego instalować
		t.Fatal(err)
	}
	put("0.9.0")
	if err := Apply("0.8.0"); err != nil {
		t.Fatal(err)
	}
	now("0.9.0", "0.9.0")
	put("0.9.1")
	start := time.Now()
	if err := Apply("0.9.0"); err == nil || time.Since(start) > 10*time.Second {
		t.Fatal("wadliwa wersja przeszła", err)
	}
	now("0.9.0", "0.9.0")
	up := &Target{Version: "0.9.0", unit: true, exe: binPath}
	if f := up.Fault(); !strings.HasPrefix(f, "0.9.1: nowa wersja nie wstała") {
		t.Fatal(f)
	}
	put("0.8.9")
	if Apply("0.9.0") == nil {
		t.Fatal("cofnięcie wersji")
	}
	now("0.9.0", "0.9.0")
}
