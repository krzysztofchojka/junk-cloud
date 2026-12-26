// Package update podnosi wersję programu na odległość. Zaufanie opiera się
// wyłącznie na podpisie wydania: ani serwer sieci, ani GitHub, ani nikt po
// drodze nie wymusi instalacji czegoś, czego nie podpisał klucz wydań, ani
// cofnięcia do starszej, dziurawej wersji.
package update

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

//go:embed release.pub
var embedded []byte

// Do podmiany przez -ldflags -X: pub to klucz publiczny (PEM w base64), base to
// adres wydań. Używają tego testy i forki.
var (
	pub  string
	base = "https://github.com/krzysztofchojka/junk-cloud/releases"
)

const (
	domain  = "junk-cloud release\n" // podpis nie pasuje do niczego innego
	maxMeta = 64 << 10
	maxPack = 64 << 20
	maxFile = 256 << 20
)

// Release to podpisany spis: wersja jest w środku, więc starego wydania nie da
// się przedstawić jako nowego.
type Release struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"` // nazwa → SHA-256
}

type envelope struct {
	Release []byte `json:"release"`
	Sig     []byte `json:"sig"`
}

func publicKey() (ed25519.PublicKey, error) {
	b := embedded
	if pub != "" {
		var err error
		if b, err = base64.StdEncoding.DecodeString(pub); err != nil {
			return nil, err
		}
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, errors.New("brak klucza wydań w programie")
	}
	k, err := x509.ParsePKIXPublicKey(p.Bytes)
	if err != nil {
		return nil, err
	}
	e, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("klucz wydań ma zły rodzaj")
	}
	return e, nil
}

func verify(rel, sig []byte) (r Release, err error) {
	k, err := publicKey()
	if err != nil {
		return r, err
	}
	if !ed25519.Verify(k, append([]byte(domain), rel...), sig) {
		return r, errors.New("podpis wydania się nie zgadza")
	}
	if err := json.Unmarshal(rel, &r); err != nil {
		return r, err
	}
	if _, ok := parse(r.Version); !ok {
		return r, errors.New("wydanie ma złą wersję")
	}
	return r, nil
}

var semver = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})\.(\d{1,6})$`)

func parse(s string) (v [3]int, ok bool) {
	m := semver.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

// Newer: czy a jest nowsza od b. Wersje robocze nie są od niczego nowsze ani starsze.
func Newer(a, b string) bool {
	x, ok1 := parse(a)
	y, ok2 := parse(b)
	if !ok1 || !ok2 {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

func asset(platform string) string { return "junk-cloud-" + platform + ".tar.gz" }

func hashOK(r Release, name string, b []byte) bool {
	h := sha256.Sum256(b)
	return r.Files[name] != "" && r.Files[name] == hex.EncodeToString(h[:])
}

func seal(rel, sig, pack []byte) []byte {
	b, _ := json.Marshal(envelope{rel, sig})
	return append(append(b, '\n'), pack...)
}

// read sprawdza paczkę w całości, zanim cokolwiek z niej zostanie rozpakowane.
// head to nagłówek z podpisem, potrzebny do przekazania paczki dalej.
func read(r io.Reader, platform, current string) (version string, pack, head []byte, err error) {
	br := bufio.NewReaderSize(io.LimitReader(r, maxMeta+maxPack+1), maxMeta)
	l, err := br.ReadSlice('\n')
	if err != nil {
		return "", nil, nil, errors.New("to nie jest paczka aktualizacji")
	}
	head = bytes.Clone(l)
	var e envelope
	if err := json.Unmarshal(l, &e); err != nil {
		return "", nil, nil, errors.New("to nie jest paczka aktualizacji")
	}
	rel, err := verify(e.Release, e.Sig)
	if err != nil {
		return "", nil, nil, err
	}
	if !Newer(rel.Version, current) {
		return "", nil, nil, fmt.Errorf("wersja %s nie jest nowsza od %s", rel.Version, current)
	}
	if pack, err = io.ReadAll(br); err != nil {
		return "", nil, nil, err
	}
	if len(pack) > maxPack || !hashOK(rel, asset(platform), pack) {
		return "", nil, nil, errors.New("paczka jest uszkodzona albo dla innego systemu")
	}
	return rel.Version, pack, head, nil
}

var units = []string{"junk-cloud.service", "junk-cloud-update.service", "junk-cloud-update.path"}

// unpack zwraca program i jednostki systemd; reszta paczki jest pomijana.
func unpack(pack []byte, platform string) (bin []byte, unit map[string][]byte, err error) {
	z, err := gzip.NewReader(bytes.NewReader(pack))
	if err != nil {
		return nil, nil, err
	}
	unit = map[string][]byte{}
	t := tar.NewReader(z)
	for {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if h.Typeflag != tar.TypeReg || h.Size > maxFile {
			continue
		}
		n := path.Base(h.Name)
		isUnit := false
		for _, u := range units {
			isUnit = isUnit || u == n
		}
		if n != "junk-cloud-"+platform && !isUnit {
			continue
		}
		b, err := io.ReadAll(t)
		if err != nil {
			return nil, nil, err
		}
		if isUnit {
			unit[n] = b
		} else {
			bin = b
		}
	}
	if len(bin) == 0 {
		return nil, nil, errors.New("w paczce nie ma programu dla " + platform)
	}
	return bin, unit, nil
}

// short skraca komunikat pokazywany na innych komputerach.
func short(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}
