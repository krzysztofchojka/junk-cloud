package crypt

import (
	"bytes"
	"testing"
)

func TestFrames(t *testing.T) {
	dek := Random(32)
	p := Random(Frame + 100)
	c, _ := NewChunkCipher(dek, "a", int64(len(p)))
	f0, f1 := c.Seal(nil, p[:Frame], 0), c.Seal(nil, p[Frame:], 1)
	if int64(len(f0)+len(f1)) != SealedSize(int64(len(p))) {
		t.Fatal("rozmiar")
	}
	if o, err := c.Open(nil, f1, 1); err != nil || !bytes.Equal(o, p[Frame:]) {
		t.Fatal("odczyt drugiej ramki", err)
	}
	if _, err := c.Open(nil, f0, 1); err == nil {
		t.Fatal("przestawiona ramka przeszła")
	}
	d, _ := NewChunkCipher(dek, "b", int64(len(p)))
	if _, err := d.Open(nil, f0, 0); err == nil {
		t.Fatal("ramka z innego kawałka przeszła")
	}
	// ucięty kawałek: czytnik myśli, że pierwsza ramka jest ostatnia
	e, _ := NewChunkCipher(dek, "a", Frame)
	if _, err := e.Open(nil, f0, 0); err == nil {
		t.Fatal("ucięcie niewykryte")
	}
}

func TestFileAndBox(t *testing.T) {
	k := Random(32)
	for _, n := range []int{0, 1, Frame, 3*Frame + 7} {
		p := Random(n)
		var enc, dec bytes.Buffer
		if err := SealFile(&enc, bytes.NewReader(p), k); err != nil {
			t.Fatal(err)
		}
		cut := enc.Bytes()[:enc.Len()-20]
		if OpenFile(&bytes.Buffer{}, bytes.NewReader(cut), k) == nil {
			t.Fatal("ucięty plik przeszedł")
		}
		if err := OpenFile(&dec, &enc, k); err != nil || !bytes.Equal(dec.Bytes(), p) {
			t.Fatal(n, err)
		}
	}
	b := SealBox(k, []byte("x"), "a")
	if _, err := OpenBox(k, b, "b"); err == nil {
		t.Fatal("aad")
	}
}
