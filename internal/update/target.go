package update

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Miejsca instalacji z install.sh. Zmienne, bo testy mają własne.
var (
	binPath   = "/usr/local/bin/junk-cloud"
	unitDir   = "/etc/systemd/system"
	resultDir = "/run/junk-cloud-update"
	dataDir   = "/var/lib/junk-cloud"
)

// Target to ten komputer jako odbiorca aktualizacji. Usługa nie ma prawa
// zmieniać programu: odkłada sprawdzoną paczkę, a instaluje ją osobna
// jednostka systemd, która sprawdza wszystko jeszcze raz. Bez systemd (macOS)
// program podmienia sam siebie.
type Target struct {
	Version string
	Allow   func() bool // nil = zawsze; skarbiec może odmówić
	Restart func()      // tylko bez systemd

	dir  string
	exe  string
	unit bool
	mu   sync.Mutex
	busy bool
	up   atomic.Int64 // kiedy ta wersja zgłosiła gotowość
}

func NewTarget(data, version string, restart func()) *Target {
	t := &Target{Version: version, Restart: restart, dir: filepath.Join(data, "updates")}
	if _, ok := parse(version); !ok {
		return t
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return t
	}
	if _, err := os.Stat(filepath.Join(unitDir, "junk-cloud-update.path")); err == nil && exe == binPath && data == dataDir {
		t.exe, t.unit = exe, true
	} else if f, err := os.CreateTemp(filepath.Dir(exe), ".junk-cloud-*"); err == nil {
		f.Close()
		os.Remove(f.Name())
		t.exe = exe
	}
	return t
}

// Exe to program do uruchomienia po podmianie.
func (t *Target) Exe() string { return t.exe }

// Platform zwraca np. "linux-arm64" albo "", gdy zdalnie się nie da.
func (t *Target) Platform() string {
	if t == nil || t.exe == "" || t.Allow != nil && !t.Allow() {
		return ""
	}
	return runtime.GOOS + "-" + runtime.GOARCH
}

type result struct {
	Version string `json:"version"`
	Error   string `json:"error"`
}

// Fault mówi, dlaczego ostatnia aktualizacja się nie przyjęła.
func (t *Target) Fault() string {
	if t == nil || !t.unit {
		return ""
	}
	var r result
	b, err := os.ReadFile(filepath.Join(resultDir, "result"))
	if err != nil || json.Unmarshal(b, &r) != nil || r.Error == "" || !Newer(r.Version, t.Version) {
		return ""
	}
	return r.Version + ": " + short(errors.New(r.Error))
}

func (t *Target) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := t.Accept(r.Body); err != nil {
		http.Error(w, short(err), http.StatusConflict)
	}
}

// Accept przyjmuje paczkę. Powrót bez błędu znaczy, że instalacja się zaczyna.
func (t *Target) Accept(r io.Reader) error {
	p := t.Platform()
	if p == "" {
		return errors.New("ten komputer nie przyjmuje zdalnych aktualizacji")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.busy {
		return errors.New("aktualizacja już trwa")
	}
	v, pack, head, err := read(r, p, t.Version)
	if err != nil {
		return err
	}
	if t.unit {
		// Tuż po starcie instalator może jeszcze pilnować poprzedniej aktualizacji
		// i nie zauważyłby następnej.
		time.Sleep(15*time.Second - time.Since(time.UnixMilli(t.up.Load())))
		if err := os.MkdirAll(t.dir, 0o700); err != nil {
			return err
		}
		// Nie ustawiamy busy: po wycofaniu usługa i tak startuje od nowa,
		// a powtórzona paczka niczego nie psuje.
		return save(filepath.Join(t.dir, "apply"), append(head, pack...))
	}
	bin, _, err := unpack(pack, p)
	if err != nil {
		return err
	}
	if err := swap(t.exe, bin, v); err != nil {
		return err
	}
	t.busy = true
	t.Restart()
	return nil
}

// Healthy zostawia znak, że ta wersja wstała i działa: bez niego instalator
// przywróci poprzednią. Sprząta też zużytą paczkę.
func (t *Target) Healthy() {
	if t == nil || !t.unit {
		return
	}
	t.up.Store(time.Now().UnixMilli())
	if os.MkdirAll(t.dir, 0o700) == nil {
		os.Remove(filepath.Join(t.dir, "apply"))
		save(filepath.Join(t.dir, "ok"), []byte(t.Version))
	}
}
