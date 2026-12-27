package smb

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rc4"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/crypto/md4"

	"junkcloud/internal/crypt"
)

var le = binary.LittleEndian

func utf(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		le.PutUint16(b[2*i:], c)
	}
	return b
}

func unutf(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = le.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func hmd5(k []byte, d ...[]byte) []byte {
	h := hmac.New(md5.New, k)
	for _, x := range d {
		h.Write(x)
	}
	return h.Sum(nil)
}

// ---- SPNEGO: koperta na NTLM. Obsługujemy tylko NTLM. ----

var (
	oidSpnego = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 2}
	oidNTLM   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 10}
)

type negInit struct {
	Mechs []asn1.ObjectIdentifier `asn1:"explicit,optional,tag:0"`
	Flags asn1.BitString          `asn1:"explicit,optional,tag:1"`
	Token []byte                  `asn1:"explicit,optional,tag:2"`
	MIC   []byte                  `asn1:"explicit,optional,tag:3"`
}

type negResp struct {
	State asn1.Enumerated       `asn1:"explicit,optional,tag:0,default:-1"`
	Mech  asn1.ObjectIdentifier `asn1:"explicit,optional,tag:1"`
	Token []byte                `asn1:"explicit,optional,tag:2"`
	MIC   []byte                `asn1:"explicit,optional,tag:3"`
}

func der(class, tag int, compound bool, b []byte) []byte {
	o, _ := asn1.Marshal(asn1.RawValue{Class: class, Tag: tag, IsCompound: compound, Bytes: b})
	return o
}

// hello to oferta serwera w odpowiedzi NEGOTIATE.
func hello() []byte {
	oid, _ := asn1.Marshal(oidSpnego)
	in, _ := asn1.Marshal(struct {
		Mechs []asn1.ObjectIdentifier `asn1:"explicit,tag:0"`
	}{[]asn1.ObjectIdentifier{oidNTLM}})
	return der(asn1.ClassApplication, 0, true, append(oid, der(asn1.ClassContextSpecific, 0, true, in)...))
}

type spnego struct {
	token, mic, mechs []byte
	raw               bool // NTLM bez koperty
	first             bool // NTLM był pierwszy na liście klienta
}

var errToken = errors.New("nieznany token logowania")

func unwrap(b []byte) (s spnego, err error) {
	if strings.HasPrefix(string(b), "NTLMSSP\x00") {
		return spnego{token: b, raw: true, first: true}, nil
	}
	var v asn1.RawValue
	if _, err := asn1.Unmarshal(b, &v); err != nil {
		return s, errToken
	}
	switch {
	case v.Class == asn1.ClassApplication && v.Tag == 0:
		var oid asn1.ObjectIdentifier
		rest, err := asn1.Unmarshal(v.Bytes, &oid)
		if err != nil || !oid.Equal(oidSpnego) {
			return s, errToken
		}
		var in negInit
		var x asn1.RawValue
		if _, err := asn1.Unmarshal(rest, &x); err != nil {
			return s, errToken
		}
		if _, err := asn1.Unmarshal(x.Bytes, &in); err != nil {
			return s, errToken
		}
		ok := false
		for i, m := range in.Mechs {
			if m.Equal(oidNTLM) {
				ok, s.first = true, i == 0
			}
		}
		if !ok {
			return s, errToken
		}
		s.mechs, _ = asn1.Marshal(in.Mechs)
		if s.first {
			s.token = in.Token
		}
		return s, nil
	case v.Class == asn1.ClassContextSpecific && v.Tag == 1:
		r := negResp{State: -1}
		if _, err := asn1.Unmarshal(v.Bytes, &r); err != nil {
			return s, errToken
		}
		s.token, s.mic = r.Token, r.MIC
		return s, nil
	}
	return s, errToken
}

const (
	negDone = 0
	negMore = 1
)

func wrap(state int, mech bool, token, mic []byte) []byte {
	var o []byte
	add := func(tag int, v any) {
		b, _ := asn1.Marshal(v)
		o = append(o, der(asn1.ClassContextSpecific, tag, true, b)...)
	}
	add(0, asn1.Enumerated(state))
	if mech {
		add(1, oidNTLM)
	}
	if token != nil {
		add(2, token)
	}
	if mic != nil {
		add(3, mic)
	}
	return der(asn1.ClassContextSpecific, 1, true, der(asn1.ClassUniversal, asn1.TagSequence, true, o))
}

// ---- NTLMv2 ----

const (
	fUnicode  = 1 << 0
	fTarget   = 1 << 2
	fSign     = 1 << 4
	fNTLM     = 1 << 9
	fAlways   = 1 << 15
	fServer   = 1 << 17
	fExtended = 1 << 19
	fInfo     = 1 << 23
	fVersion  = 1 << 25
	f128      = 1 << 29
	fKeyExch  = 1 << 30
	f56       = 1 << 31
)

// challenge odpowiada na pierwszą wiadomość klienta. NTLMv1 i LM nie istnieją.
func challenge(neg []byte, name string) (msg, nonce []byte, err error) {
	if len(neg) < 16 || string(neg[:8]) != "NTLMSSP\x00" || le.Uint32(neg[8:]) != 1 {
		return nil, nil, errToken
	}
	f := le.Uint32(neg[12:])
	out := uint32(fUnicode|fTarget|fNTLM|fAlways|fServer|fExtended|fInfo|fVersion|fSign) | f&(f128|fKeyExch|f56)
	nonce = crypt.Random(8)
	host := utf(strings.ToUpper(name))
	av := func(id uint16, v []byte) []byte {
		return append(le.AppendUint16(le.AppendUint16(nil, id), uint16(len(v))), v...)
	}
	var info []byte
	for id := uint16(1); id <= 4; id++ {
		info = append(info, av(id, host)...)
	}
	info = append(info, av(7, le.AppendUint64(nil, filetime(time.Now())))...)
	info = append(info, 0, 0, 0, 0)
	msg = append([]byte("NTLMSSP\x00"), 2, 0, 0, 0)
	field := func(n, off int) {
		msg = le.AppendUint16(le.AppendUint16(msg, uint16(n)), uint16(n))
		msg = le.AppendUint32(msg, uint32(off))
	}
	field(len(host), 56)
	msg = le.AppendUint32(msg, out)
	msg = append(append(msg, nonce...), make([]byte, 8)...)
	field(len(info), 56+len(host))
	msg = append(msg, 10, 0, 0, 0, 0, 0, 0, 15) // wersja
	return append(append(msg, host...), info...), nonce, nil
}

type auth struct {
	user, domain string
	nt, key      []byte
	flags        uint32
	raw, mic     []byte
}

func parseAuth(m []byte) (a auth, err error) {
	if len(m) < 64 || string(m[:8]) != "NTLMSSP\x00" || le.Uint32(m[8:]) != 3 {
		return a, errToken
	}
	get := func(at int) []byte {
		n, off := int(le.Uint16(m[at:])), int64(le.Uint32(m[at+4:]))
		if off+int64(n) > int64(len(m)) {
			err = errToken
			return nil
		}
		return m[off : off+int64(n)]
	}
	a.nt, a.key, a.flags, a.raw = get(20), get(52), le.Uint32(m[60:]), m
	d, u := get(28), get(36)
	if a.flags&fUnicode != 0 {
		a.domain, a.user = unutf(d), unutf(u)
	} else {
		a.domain, a.user = string(d), string(u)
	}
	if err == nil && len(a.nt) < 16+28 { // odpowiedź NTLMv1 albo pusta (gość)
		err = errToken
	}
	if err != nil {
		return a, err
	}
	// Flaga MIC w danych klienta: musi się wtedy zgadzać cała rozmowa.
	for b := a.nt[16+28:]; len(b) >= 4; {
		id, n := le.Uint16(b), int(le.Uint16(b[2:]))
		if id == 0 || 4+n > len(b) {
			break
		}
		if id == 6 && n == 4 && le.Uint32(b[4:])&2 != 0 {
			if len(m) < 88 {
				return a, errToken
			}
			a.mic = m[72:88]
		}
		b = b[4+n:]
	}
	return a, nil
}

// check sprawdza dowód znajomości hasła i zwraca klucz sesji.
func (a *auth) check(pass string, nonce, neg, chal []byte) ([]byte, bool) {
	h := md4.New()
	h.Write(utf(pass))
	k := hmd5(h.Sum(nil), utf(strings.ToUpper(a.user)+a.domain))
	if !hmac.Equal(hmd5(k, nonce, a.nt[16:]), a.nt[:16]) {
		return nil, false
	}
	key := hmd5(k, a.nt[:16])
	if a.flags&fKeyExch != 0 {
		if len(a.key) != 16 {
			return nil, false
		}
		c, _ := rc4.NewCipher(key)
		key = make([]byte, 16)
		c.XORKeyStream(key, a.key)
	}
	if a.mic != nil {
		m := append([]byte(nil), a.raw...)
		clear(m[72:88])
		if !hmac.Equal(hmd5(key, neg, chal, m), a.mic) {
			return nil, false
		}
	}
	return key, true
}

// mechMIC podpisuje listę mechanizmów; server wybiera kierunek.
func mechMIC(key []byte, flags uint32, mechs []byte, server bool) []byte {
	way := "client-to-server"
	if server {
		way = "server-to-client"
	}
	sum := func(k []byte, what string) []byte {
		h := md5.New()
		h.Write(k)
		h.Write([]byte("session key to " + way + " " + what + " key magic constant\x00"))
		return h.Sum(nil)
	}
	d := hmd5(sum(key, "signing"), make([]byte, 4), mechs)[:8]
	if flags&fKeyExch != 0 {
		k := key
		if flags&f128 == 0 {
			if k = key[:5]; flags&f56 != 0 {
				k = key[:7]
			}
		}
		c, _ := rc4.NewCipher(sum(k, "sealing"))
		c.XORKeyStream(d, d)
	}
	return append(append([]byte{1, 0, 0, 0}, d...), 0, 0, 0, 0)
}

func filetime(t time.Time) uint64 {
	if t.Unix() <= 0 {
		return 116444736000000000
	}
	return uint64(t.UnixNano()/100) + 116444736000000000
}
