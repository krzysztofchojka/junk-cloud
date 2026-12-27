package files

import (
	"io"
	"sync"
)

// ReaderAt zamienia strumień na odczyt spod dowolnego miejsca. Klient pyta
// o wiele porcji naraz i przychodzą trochę pomieszane, więc ostatnie bloki
// zostają w pamięci, a strumień jest przewijany tylko przy prawdziwym skoku.
type ReaderAt struct {
	mu     sync.Mutex
	f      File
	size   int64
	next   int64 // numer bloku, który wyda strumień
	blocks map[int64][]byte
}

const (
	blockSize = 256 << 10
	keepBack  = 24
)

func (r *ReaderAt) block(n int64) ([]byte, error) {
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

func (r *ReaderAt) ReadAt(p []byte, off int64) (int, error) {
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

func (r *ReaderAt) Close() error { return r.f.Close() }

// NewReaderAt przejmuje otwarty plik; zamknie go Close.
func NewReaderAt(f File, size int64) *ReaderAt {
	return &ReaderAt{f: f, size: size, blocks: map[int64][]byte{}}
}
