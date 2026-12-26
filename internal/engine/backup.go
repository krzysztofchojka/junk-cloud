package engine

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strings"

	"junkcloud/internal/crypt"
	"junkcloud/internal/provider"
)

func sealBackup(raw, enc string, key []byte) error {
	in, err := os.Open(raw)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(enc, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	pr, pw := io.Pipe()
	go func() {
		z := gzip.NewWriter(pw)
		_, err := io.Copy(z, in)
		if e := z.Close(); err == nil {
			err = e
		}
		pw.CloseWithError(err)
	}()
	if err := crypt.SealFile(out, pr, BackupKey(key)); err != nil {
		return err
	}
	return out.Close()
}

// LatestBackup podaje nazwę najnowszej kopii bazy u providera.
func LatestBackup(ctx context.Context, d provider.Driver) (string, error) {
	l, err := d.List(ctx, "meta")
	if err != nil {
		return "", err
	}
	sort.Strings(l)
	for i := len(l) - 1; i >= 0; i-- {
		if strings.HasSuffix(l[i], ".jcdb") {
			return l[i], nil
		}
	}
	return "", errors.New("brak kopii bazy")
}

// Restore pobiera i odszyfrowuje kopię bazy do pliku.
func Restore(ctx context.Context, d provider.Driver, name string, key []byte, to string) error {
	r, err := d.Get(ctx, "meta/"+name, "", 0, 1<<40)
	if err != nil {
		return err
	}
	defer r.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(crypt.OpenFile(pw, r, BackupKey(key))) }()
	z, err := gzip.NewReader(pr)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, z); err != nil {
		return err
	}
	return out.Close()
}
