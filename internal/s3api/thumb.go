package s3api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"junkcloud/internal/engine"
	"junkcloud/internal/store"
)

const (
	thumbSide   = 480
	thumbFile   = 40 << 20
	thumbPixels = 50e6
	thumbDisk   = 512 << 20
)

var errThumb = &apiErr{415, "NoThumbnail", "Tego pliku nie da się pomniejszyć"}

// thumb oddaje miniaturę JPEG i trzyma ją na dysku tego serwera.
func (s *Server) thumb(w http.ResponseWriter, r *http.Request, b *engine.Bucket, key string) error {
	switch ctype(key) {
	case "image/jpeg", "image/png", "image/gif":
	default:
		return errThumb
	}
	vid, v, err := s.E.Head(r.Context(), b, key)
	if err != nil {
		return err
	}
	if v.Size > thumbFile || v.Size == 0 {
		return errThumb
	}
	file := filepath.Join(s.Dir, vid+".jpg")
	d, err := os.ReadFile(file)
	if err != nil {
		if d, err = s.shrink(r.Context(), b, v); err != nil {
			return err
		}
		s.keepThumb(file, d)
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=604800, immutable") // adres zawiera wersję pliku
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(d))
	return nil
}

func (s *Server) shrink(ctx context.Context, b *engine.Bucket, v *store.Version) ([]byte, error) {
	open := func() (*engine.Reader, error) { return s.E.Open(b, v, 0, v.Size) }
	rd, err := open()
	if err != nil {
		return nil, err
	}
	head := make([]byte, min(v.Size, 256<<10))
	_, err = io.ReadFull(rd, head)
	defer rd.Close()
	if err != nil {
		return nil, err
	}
	c, kind, err := image.DecodeConfig(bytes.NewReader(head))
	n := float64(c.Width) * float64(c.Height)
	if err != nil || n < 1 || n > thumbPixels || kind != "jpeg" && n > thumbPixels/3 {
		return nil, errThumb
	}
	// Duży obraz po rozpakowaniu to setki MB, więc robi się go w pojedynkę.
	cost := int64(1)
	if n > 16e6 || kind != "jpeg" {
		cost = 2
	}
	if err := s.pics.Acquire(ctx, cost); err != nil {
		return nil, err
	}
	defer s.pics.Release(cost)
	m, _, err := image.Decode(bufio.NewReaderSize(io.MultiReader(bytes.NewReader(head), rd), 256<<10))
	if err != nil {
		return nil, errThumb
	}
	var o bytes.Buffer
	err = jpeg.Encode(&o, resize(m, thumbSide, orientation(head)), &jpeg.Options{Quality: 78})
	return o.Bytes(), err
}

// resize uśrednia piksele źródła i od razu obraca według EXIF.
func resize(m image.Image, side, turn int) *image.RGBA {
	b := m.Bounds()
	w, h := b.Dx(), b.Dy()
	f := min(1, float64(side)/float64(max(w, h)))
	tw, th := max(1, int(float64(w)*f)), max(1, int(float64(h)*f))
	ow, oh := tw, th
	if turn >= 5 {
		ow, oh = th, tw
	}
	o := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := range th {
		y0, y1 := y*h/th, max(y*h/th+1, (y+1)*h/th)
		for x := range tw {
			x0, x1 := x*w/tw, max(x*w/tw+1, (x+1)*w/tw)
			// Najwyżej 16 próbek na piksel wystarcza, a jest wiele razy szybciej.
			sy, sx := max(1, (y1-y0)/4), max(1, (x1-x0)/4)
			var r, g, bl, a, n uint32
			for yy := y0; yy < y1; yy += sy {
				for xx := x0; xx < x1; xx += sx {
					cr, cg, cb, ca := m.At(b.Min.X+xx, b.Min.Y+yy).RGBA()
					r, g, bl, a, n = r+cr>>8, g+cg>>8, bl+cb>>8, a+ca>>8, n+1
				}
			}
			bg := 255 - a/n // przezroczyste na białym
			c := color.RGBA{uint8(min(255, r/n+bg)), uint8(min(255, g/n+bg)), uint8(min(255, bl/n+bg)), 255}
			dx, dy := x, y
			switch turn {
			case 2:
				dx = tw - 1 - x
			case 3:
				dx, dy = tw-1-x, th-1-y
			case 4:
				dy = th - 1 - y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = th-1-y, x
			case 7:
				dx, dy = th-1-y, tw-1-x
			case 8:
				dx, dy = y, tw-1-x
			}
			o.SetRGBA(dx, dy, c)
		}
	}
	return o
}

// orientation czyta z EXIF, jak trzymano telefon (1–8; 1 = prosto).
func orientation(b []byte) int {
	for i := 2; i+4 <= len(b) && b[i] == 0xFF; {
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if b[i+1] == 0xDA || n < 2 || i+2+n > len(b) {
			break
		}
		d := b[i+4 : i+2+n]
		i += 2 + n
		if b[i-2-n+1] != 0xE1 || len(d) < 14 || string(d[:6]) != "Exif\x00\x00" {
			continue
		}
		t := d[6:]
		var o binary.ByteOrder = binary.LittleEndian
		if t[0] == 'M' {
			o = binary.BigEndian
		}
		off := int64(o.Uint32(t[4:]))
		if off < 8 || off+2 > int64(len(t)) {
			break
		}
		for j, k := int64(0), int64(o.Uint16(t[off:])); j < k; j++ {
			e := off + 2 + j*12
			if e+12 > int64(len(t)) {
				break
			}
			if o.Uint16(t[e:]) == 0x0112 {
				if v := int(o.Uint16(t[e+8:])); v >= 1 && v <= 8 {
					return v
				}
			}
		}
		break
	}
	return 1
}

func (s *Server) keepThumb(file string, d []byte) {
	if os.MkdirAll(s.Dir, 0o700) != nil {
		return
	}
	f, err := os.CreateTemp(s.Dir, "t-*")
	if err != nil {
		return
	}
	_, err = f.Write(d)
	if f.Close() != nil || err != nil || os.Rename(f.Name(), file) != nil {
		os.Remove(f.Name())
	}
}

// TrimThumbs kasuje najstarsze miniatury ponad limit.
func (s *Server) TrimThumbs() {
	l, err := os.ReadDir(s.Dir)
	if err != nil {
		return
	}
	var is []fs.FileInfo
	var sum int64
	for _, x := range l {
		if i, err := x.Info(); err == nil && !i.IsDir() {
			is, sum = append(is, i), sum+i.Size()
		}
	}
	sort.Slice(is, func(i, j int) bool { return is[i].ModTime().Before(is[j].ModTime()) })
	for _, i := range is {
		if sum <= thumbDisk {
			return
		}
		if os.Remove(filepath.Join(s.Dir, i.Name())) == nil {
			sum -= i.Size()
		}
	}
}
