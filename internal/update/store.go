package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"junkcloud/internal/provider"
)

// Store to magazyn wydań na serwerze sieci. Skarbce znajomych go nie mają:
// dostają gotową paczkę i trzymają ją tylko na czas instalacji.
type Store struct {
	Dir string

	mu   sync.Mutex // jedno pobieranie naraz
	once sync.Once
	info atomic.Pointer[Info]
}

// Info to ostatnia odpowiedź GitHuba.
type Info struct {
	Latest  string `json:"latest"` // "" = żadnego podpisanego wydania
	Checked int64  `json:"checked"`
	Error   string `json:"error,omitempty"`
}

// Known nie czeka na sieć.
func (s *Store) Known() Info {
	s.once.Do(func() {
		r, _, _, _ := s.load()
		s.info.CompareAndSwap(nil, &Info{Latest: r.Version})
	})
	return *s.info.Load()
}

const (
	checkEvery = 6 * time.Hour
	retryEvery = 5 * time.Minute
)

var web = &http.Client{Timeout: 5 * time.Minute}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	rq, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	rs, err := web.Do(rq)
	if err != nil {
		return nil, err
	}
	defer rs.Body.Close()
	if rs.StatusCode != 200 {
		return nil, httpStatus(rs.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(rs.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("plik wydania jest za duży")
	}
	return b, err
}

type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("GitHub odpowiedział HTTP %d", int(s)) }

func (s *Store) file(n string) string { return filepath.Join(s.Dir, n) }

func (s *Store) load() (r Release, rel, sig []byte, err error) {
	b, err := os.ReadFile(s.file("RELEASE"))
	if err != nil {
		return r, nil, nil, err
	}
	if len(b) < ed25519.SignatureSize {
		return r, nil, nil, io.ErrUnexpectedEOF
	}
	sig, rel = b[:ed25519.SignatureSize], b[ed25519.SignatureSize:]
	r, err = verify(rel, sig)
	return r, rel, sig, err
}

func save(p string, b []byte) error {
	return provider.WriteFile(p, bytes.NewReader(b), int64(len(b)))
}

// Check pyta GitHuba o najnowsze wydanie, najwyżej co 6 godzin, chyba że force.
func (s *Store) Check(ctx context.Context, force bool) Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, wait := s.Known(), checkEvery
	if i.Error != "" {
		wait = retryEvery
	}
	if force {
		wait = 5 * time.Second
	}
	if time.Since(time.UnixMilli(i.Checked)) < wait {
		return i
	}
	v, err := s.fetch(ctx, i.Latest)
	i = Info{Latest: i.Latest, Checked: time.Now().UnixMilli()}
	if err != nil {
		i.Error = short(err)
	} else if v != "" {
		i.Latest = v
	}
	s.info.Store(&i)
	return i
}

func (s *Store) fetch(ctx context.Context, cur string) (string, error) {
	c, f := context.WithTimeout(ctx, 20*time.Second)
	defer f()
	rel, err := get(c, base+"/latest/download/RELEASE.json", maxMeta)
	if errors.Is(err, httpStatus(404)) {
		return "", nil // wydania sprzed systemu aktualizacji nie mają podpisu
	}
	if err != nil {
		return "", err
	}
	sig, err := get(c, base+"/latest/download/RELEASE.sig", ed25519.SignatureSize)
	if err != nil {
		return "", err
	}
	r, err := verify(rel, sig)
	if err != nil || cur != "" && !Newer(r.Version, cur) {
		return "", err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return "", err
	}
	return r.Version, save(s.file("RELEASE"), append(sig, rel...))
}

// Bundle zwraca podpisaną paczkę najnowszego znanego wydania; pobiera ją raz.
func (s *Store) Bundle(ctx context.Context, platform string) (version string, b []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, rel, sig, err := s.load()
	if err != nil {
		return "", nil, errors.New("nie ma pobranego wydania, sprawdź aktualizacje")
	}
	n := asset(platform)
	if r.Files[n] == "" {
		return "", nil, errors.New("wydanie " + r.Version + " nie ma wersji dla " + platform)
	}
	// Nazwy plików powtarzają się między wydaniami, więc nowe zastępują stare,
	// a o tym, czy plik jest właściwy, decyduje suma ze spisu.
	if b, err = os.ReadFile(s.file(n)); err != nil || !hashOK(r, n, b) {
		if b, err = get(ctx, base+"/download/v"+r.Version+"/"+n, maxPack); err != nil {
			return "", nil, err
		}
		if !hashOK(r, n, b) {
			return "", nil, errors.New("suma pobranego pliku się nie zgadza")
		}
		if err := save(s.file(n), b); err != nil {
			return "", nil, err
		}
	}
	return r.Version, seal(rel, sig, b), nil
}
