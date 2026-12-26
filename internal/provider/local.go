package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const marker = ".junk-cloud-provider"

type local struct {
	id, dir string
	reserve int64
}

func newLocal(id, path, root, reserve string) (Driver, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("folder lokalny wymaga pełnej ścieżki")
	}
	r, _ := strconv.ParseInt(reserve, 10, 64)
	if r <= 0 {
		r = 1 << 30
	}
	return &local{id, filepath.Join(path, filepath.Clean("/"+root)), r}, nil
}

// Local otwiera folder na dysku tego komputera.
func Local(id, path, root string) (Driver, error) { return newLocal(id, path, root, "") }

// InitLocal zakłada znacznik. Bez niego sterownik odmawia pracy, więc
// niezamontowany dysk nie zamieni się w zapis na dysk systemowy.
func InitLocal(id, path, root string) error {
	st, err := os.Stat(path)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("folder %s nie istnieje", path)
	}
	d := filepath.Join(path, filepath.Clean("/"+root))
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	m := filepath.Join(d, marker)
	if b, err := os.ReadFile(m); err == nil {
		if strings.TrimSpace(string(b)) == id {
			return nil
		}
		return errors.New("ten folder należy już do innego providera junk-cloud")
	}
	return os.WriteFile(m, []byte(id+"\n"), 0o600)
}

func (l *local) check() error {
	b, err := os.ReadFile(filepath.Join(l.dir, marker))
	if err != nil {
		return errors.New("brak znacznika dysku (niezamontowany?)")
	}
	if strings.TrimSpace(string(b)) != l.id {
		return errors.New("pod tą ścieżką jest dysk innego providera")
	}
	return nil
}

func (l *local) path(blob string) (string, error) {
	if !filepath.IsLocal(blob) {
		return "", errors.New("niedozwolona nazwa")
	}
	return filepath.Join(l.dir, blob), nil
}

func (l *local) free() (free, total int64, err error) {
	var s syscall.Statfs_t
	err = syscall.Statfs(l.dir, &s)
	return int64(s.Bavail) * int64(s.Bsize), int64(s.Blocks) * int64(s.Bsize), err
}

func (l *local) Put(ctx context.Context, blob string, size int64, body Body) (string, error) {
	if err := l.check(); err != nil {
		return "", err
	}
	if f, _, err := l.free(); err != nil {
		return "", err
	} else if f-size < l.reserve {
		return "", ErrFull
	}
	p, err := l.path(blob)
	if err != nil {
		return "", err
	}
	r, err := body()
	if err != nil {
		return "", err
	}
	defer r.Close()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	return "", WriteFile(p, r, size)
}

// WriteFile zapisuje plik atomowo i trwale.
func WriteFile(p string, r io.Reader, size int64) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, r)
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), p)
	}
	if err == nil {
		if d, e := os.Open(filepath.Dir(p)); e == nil {
			err = d.Sync()
			d.Close()
		}
	}
	return err
}

type section struct {
	io.Reader
	io.Closer
}

func (l *local) Get(ctx context.Context, blob, _ string, off, n int64) (io.ReadCloser, error) {
	p, err := l.path(blob)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		// odróżnij brak pliku od odłączonego dysku
		if e := l.check(); e != nil {
			return nil, e
		}
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return section{io.NewSectionReader(f, off, n), f}, nil
}

func (l *local) Delete(ctx context.Context, blob, _ string) error {
	if err := l.check(); err != nil {
		return err
	}
	p, err := l.path(blob)
	if err != nil {
		return err
	}
	if err = os.Remove(p); errors.Is(err, os.ErrNotExist) {
		return ErrNotExist
	}
	return err
}

func (l *local) List(ctx context.Context, dir string) ([]string, error) {
	p, err := l.path(dir)
	if err != nil {
		return nil, err
	}
	es, err := os.ReadDir(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, l.check()
	}
	var o []string
	for _, e := range es {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			o = append(o, e.Name())
		}
	}
	return o, err
}

func (l *local) Ping(ctx context.Context) (Usage, error) {
	if err := l.check(); err != nil {
		return Usage{}, err
	}
	f, t, err := l.free()
	return Usage{Used: t - f, Limit: t}, err
}
