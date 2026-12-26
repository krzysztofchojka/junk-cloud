// Package crypt zawiera szyfrowanie kawałków (AES-256-GCM w ramkach 64 KiB)
// oraz pieczętowanie małych sekretów (XChaCha20-Poly1305).
package crypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	Frame    = 64 << 10
	Overhead = 16
	SealedFr = Frame + Overhead
)

var ErrAuth = errors.New("crypt: dane uszkodzone lub zły klucz")

func Random(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func ID() string { return hex.EncodeToString(Random(16)) }

// SealedSize zwraca rozmiar kawałka po zaszyfrowaniu.
func SealedSize(plain int64) int64 {
	if plain == 0 {
		return 0
	}
	return plain + (plain+Frame-1)/Frame*Overhead
}

// ChunkCipher szyfruje ramki jednego kawałka. Klucz kawałka wynika z klucza
// wersji i losowego ID kawałka, więc licznik ramek nigdy nie powtórzy nonce.
type ChunkCipher struct {
	aead  cipher.AEAD
	plain int64
}

func NewChunkCipher(dek []byte, chunkID string, plain int64) (*ChunkCipher, error) {
	k, err := hkdf.Key(sha256.New, dek, nil, "junk-cloud/chunk/"+chunkID, 32)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCM(b)
	return &ChunkCipher{a, plain}, err
}

func (c *ChunkCipher) nonce(i int64, last bool) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n, uint64(i))
	if last {
		n[11] = 1 // ostatnia ramka: wykrywa ucięcie
	}
	return n
}

func (c *ChunkCipher) Seal(dst, frame []byte, i int64) []byte {
	return c.SealFrame(dst, frame, i, (i+1)*Frame >= c.plain)
}

// SealFrame jest dla zapisu strumienia, gdy rozmiar kawałka nie jest jeszcze znany.
func (c *ChunkCipher) SealFrame(dst, frame []byte, i int64, last bool) []byte {
	return c.aead.Seal(dst, c.nonce(i, last), frame, nil)
}

func (c *ChunkCipher) Open(dst, sealed []byte, i int64) ([]byte, error) {
	out, err := c.aead.Open(dst, c.nonce(i, (i+1)*Frame >= c.plain), sealed, nil)
	if err != nil {
		return nil, ErrAuth
	}
	return out, nil
}

// SealBox pieczętuje mały sekret; aad wiąże go z miejscem użycia.
func SealBox(key, plain []byte, aad string) []byte {
	a, err := chacha20poly1305.NewX(key)
	if err != nil {
		panic(err)
	}
	n := Random(a.NonceSize())
	return a.Seal(n, n, plain, []byte(aad))
}

func OpenBox(key, box []byte, aad string) ([]byte, error) {
	a, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	if len(box) < a.NonceSize() {
		return nil, ErrAuth
	}
	p, err := a.Open(nil, box[:a.NonceSize()], box[a.NonceSize():], []byte(aad))
	if err != nil {
		return nil, ErrAuth
	}
	return p, nil
}

// PassKey wyprowadza klucz z hasła (Argon2id, 64 MiB).
func PassKey(pass string, salt []byte) []byte {
	return argon2.IDKey([]byte(pass), salt, 3, 64<<10, 2, 32)
}

// SealFile szyfruje dowolnie długi strumień hasłem-kluczem (kopie bazy).
// Format: 16 B soli-ID, potem ramki z długością 4 B; pusta ramka kończy plik.
func SealFile(w io.Writer, r io.Reader, key []byte) error {
	id := Random(16)
	if _, err := w.Write(id); err != nil {
		return err
	}
	cc, err := NewChunkCipher(key, "file/"+hex.EncodeToString(id), 1<<62)
	if err != nil {
		return err
	}
	buf := make([]byte, Frame)
	for i := int64(0); ; i++ {
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		out := cc.Seal(nil, buf[:n], i)
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(out)))
		if _, err := w.Write(append(l[:], out...)); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}

func OpenFile(w io.Writer, r io.Reader, key []byte) error {
	id := make([]byte, 16)
	if _, err := io.ReadFull(r, id); err != nil {
		return err
	}
	cc, err := NewChunkCipher(key, "file/"+hex.EncodeToString(id), 1<<62)
	if err != nil {
		return err
	}
	for i := int64(0); ; i++ {
		var l [4]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return ErrAuth // brak ramki końcowej = plik ucięty
		}
		n := binary.BigEndian.Uint32(l[:])
		if n > SealedFr {
			return ErrAuth
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return ErrAuth
		}
		p, err := cc.Open(nil, b, i)
		if err != nil {
			return err
		}
		if len(p) == 0 {
			return nil
		}
		if _, err := w.Write(p); err != nil {
			return err
		}
	}
}

// PassKeyless wyprowadza osobny klucz do innego celu z klucza losowego.
func PassKeyless(key []byte, use string) []byte {
	k, err := hkdf.Key(sha256.New, key, nil, use, 32)
	if err != nil {
		panic(err)
	}
	return k
}
