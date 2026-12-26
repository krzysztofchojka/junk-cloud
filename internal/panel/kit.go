package panel

import (
	"bytes"
	"encoding/json"
	"errors"

	"junkcloud/internal/crypt"
	"junkcloud/internal/store"
)

// Kit to zestaw ratunkowy: klucz klastra i dostęp do providerów, chronione hasłem.
type Kit struct {
	Key       []byte           `json:"key"`
	Providers []store.Provider `json:"providers"`
}

var kitMagic = []byte("JUNKCLOUD-KIT-1\n")

func SealKit(k Kit, pass string) ([]byte, error) {
	if len(pass) < 12 {
		return nil, errors.New("hasło zestawu musi mieć co najmniej 12 znaków")
	}
	b, err := json.Marshal(k)
	if err != nil {
		return nil, err
	}
	salt := crypt.Random(16)
	return append(append(bytes.Clone(kitMagic), salt...), crypt.SealBox(crypt.PassKey(pass, salt), b, "kit")...), nil
}

func OpenKit(b []byte, pass string) (k Kit, err error) {
	x, ok := bytes.CutPrefix(b, kitMagic)
	if !ok || len(x) < 16 {
		return k, errors.New("to nie jest zestaw ratunkowy junk-cloud")
	}
	p, err := crypt.OpenBox(crypt.PassKey(pass, x[:16]), x[16:], "kit")
	if err != nil {
		return k, errors.New("złe hasło zestawu albo uszkodzony plik")
	}
	return k, json.Unmarshal(p, &k)
}
