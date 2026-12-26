// Package s3api to bramka S3: podpisy AWS V4 i podzbiór API używany przez
// typowe narzędzia (aws-cli, rclone, restic, SDK).
package s3api

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type sigInfo struct {
	keyID, scope, date, region string
	signed                     []string
	sig                        string
	when                       time.Time
	presigned                  bool
	payload                    string // x-amz-content-sha256
	signKey                    []byte
}

var (
	errNoAuth  = &apiErr{403, "AccessDenied", "Brak podpisu"}
	errBadAuth = &apiErr{400, "AuthorizationHeaderMalformed", "Nieprawidłowy nagłówek podpisu"}
	errSig     = &apiErr{403, "SignatureDoesNotMatch", "Podpis się nie zgadza"}
	errSkew    = &apiErr{403, "RequestTimeTooSkewed", "Zegar klienta różni się za bardzo"}
	errExpired = &apiErr{403, "AccessDenied", "Link wygasł"}
	errKey     = &apiErr{403, "InvalidAccessKeyId", "Nieznany klucz"}
	errDigest  = &apiErr{400, "XAmzContentSHA256Mismatch", "Suma treści się nie zgadza"}
)

func parseSig(r *http.Request) (*sigInfo, *apiErr) {
	s := &sigInfo{payload: r.Header.Get("X-Amz-Content-Sha256")}
	var cred, signed string
	if q := r.URL.Query(); q.Get("X-Amz-Algorithm") == "AWS4-HMAC-SHA256" {
		cred, signed, s.sig, s.date, s.presigned = q.Get("X-Amz-Credential"), q.Get("X-Amz-SignedHeaders"), q.Get("X-Amz-Signature"), q.Get("X-Amz-Date"), true
		s.payload = "UNSIGNED-PAYLOAD"
		exp, err := strconv.Atoi(q.Get("X-Amz-Expires"))
		if err != nil || exp < 1 || exp > 604800 {
			return nil, errBadAuth
		}
		t, err := time.Parse("20060102T150405Z", s.date)
		if err != nil {
			return nil, errBadAuth
		}
		if time.Now().After(t.Add(time.Duration(exp)*time.Second)) || time.Until(t) > 15*time.Minute {
			return nil, errExpired
		}
		s.when = t
	} else {
		h, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
		if !ok {
			return nil, errNoAuth
		}
		for _, p := range strings.Split(h, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
			switch k {
			case "Credential":
				cred = v
			case "SignedHeaders":
				signed = v
			case "Signature":
				s.sig = v
			}
		}
		if s.date = r.Header.Get("X-Amz-Date"); s.date == "" {
			if t, err := http.ParseTime(r.Header.Get("Date")); err == nil {
				s.date = t.UTC().Format("20060102T150405Z")
			}
		}
		t, err := time.Parse("20060102T150405Z", s.date)
		if err != nil {
			return nil, errBadAuth
		}
		if time.Since(t).Abs() > 15*time.Minute {
			return nil, errSkew
		}
		s.when = t
		if s.payload == "" {
			return nil, &apiErr{400, "InvalidRequest", "Brak x-amz-content-sha256"}
		}
	}
	c := strings.Split(cred, "/")
	if len(c) < 5 || c[len(c)-1] != "aws4_request" || c[len(c)-2] != "s3" || c[len(c)-4] != s.date[:8] {
		return nil, errBadAuth
	}
	s.keyID, s.region, s.scope = strings.Join(c[:len(c)-4], "/"), c[len(c)-3], strings.Join(c[len(c)-4:], "/")
	s.signed = strings.Split(signed, ";")
	host := false
	for _, h := range s.signed {
		host = host || h == "host"
	}
	if !host || s.sig == "" {
		return nil, errBadAuth
	}
	// Każdy nagłówek x-amz-* musi być podpisany, inaczej dałoby się go dopisać:
	// z linku do wysłania jednego pliku zrobiłaby się kopia dowolnego innego
	// (x-amz-copy-source).
	for k := range r.Header {
		l := strings.ToLower(k)
		if !strings.HasPrefix(l, "x-amz-") || contains(s.signed, l) {
			continue
		}
		if s.presigned && (l == "x-amz-content-sha256" || l == "x-amz-user-agent" || l == "x-amz-date") {
			continue // przy linku nic nie znaczą, a część klientów je dokleja
		}
		return nil, &apiErr{403, "AccessDenied", "Niepodpisany nagłówek " + l}
	}
	return s, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func mac(k []byte, d string) []byte {
	h := hmac.New(sha256.New, k)
	h.Write([]byte(d))
	return h.Sum(nil)
}

func hexsum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// escape koduje według reguł AWS (RFC 3986).
func escape(s string, slash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 || (c == '/' && !slash) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (s *sigInfo) verify(r *http.Request, secret string) bool {
	q := r.URL.Query()
	q.Del("X-Amz-Signature")
	var qs []string
	for k, vs := range q {
		for _, v := range vs {
			qs = append(qs, escape(k, true)+"="+escape(v, true))
		}
	}
	sort.Strings(qs)
	var hs strings.Builder
	for _, h := range s.signed {
		v := strings.Join(r.Header.Values(h), ",")
		switch h {
		case "host":
			v = r.Host
		case "content-length":
			v = strconv.FormatInt(r.ContentLength, 10)
		}
		hs.WriteString(h + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}
	p := r.URL.Path
	if p == "" {
		p = "/"
	}
	canon := strings.Join([]string{r.Method, escape(p, false), strings.Join(qs, "&"), hs.String(), strings.Join(s.signed, ";"), s.payload}, "\n")
	k := mac([]byte("AWS4"+secret), s.date[:8])
	for _, x := range []string{s.region, "s3", "aws4_request"} {
		k = mac(k, x)
	}
	s.signKey = k
	want := hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256\n"+s.date+"\n"+s.scope+"\n"+hexsum([]byte(canon))))
	return subtle.ConstantTimeCompare([]byte(want), []byte(s.sig)) == 1
}

// body zwraca treść z weryfikacją zgodną z zadeklarowanym sposobem podpisu.
func (s *sigInfo) body(r *http.Request) (io.Reader, *apiErr) {
	switch p := s.payload; {
	case p == "UNSIGNED-PAYLOAD":
		return r.Body, nil
	case p == "STREAMING-AWS4-HMAC-SHA256-PAYLOAD", p == "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER", p == "STREAMING-UNSIGNED-PAYLOAD-TRAILER":
		n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil {
			return nil, &apiErr{411, "MissingContentLength", "Brak x-amz-decoded-content-length"}
		}
		return &chunked{r: bufio.NewReaderSize(r.Body, 64<<10), s: s, signed: !strings.Contains(p, "UNSIGNED"), prev: s.sig, want: n}, nil
	case len(p) == 64:
		return &hashed{r: r.Body, h: sha256.New(), want: p}, nil
	}
	return nil, &apiErr{400, "InvalidRequest", "Nieobsługiwany x-amz-content-sha256"}
}

type hashed struct {
	r    io.Reader
	h    hash.Hash
	want string
}

func (h *hashed) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.h.Write(p[:n])
	if err == io.EOF && hex.EncodeToString(h.h.Sum(nil)) != strings.ToLower(h.want) {
		return n, errDigest
	}
	return n, err
}

// chunked czyta aws-chunked: "rozmiar;chunk-signature=...\r\n dane \r\n".
type chunked struct {
	r      *bufio.Reader
	s      *sigInfo
	signed bool
	prev   string
	want   int64
	got    int64
	buf    []byte
	done   bool
}

var errChunk = errors.New("uszkodzony strumień aws-chunked")

func (c *chunked) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.done {
			return 0, io.EOF
		}
		if err := c.next(); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *chunked) next() error {
	line, err := c.r.ReadSlice('\n')
	if err != nil {
		return err
	}
	size, ext, _ := strings.Cut(strings.TrimSpace(string(line)), ";")
	n, err := strconv.ParseInt(size, 16, 64)
	if err != nil || n < 0 || n > 64<<20 {
		return errChunk
	}
	c.buf = make([]byte, n)
	if _, err := io.ReadFull(c.r, c.buf); err != nil {
		return err
	}
	if c.signed {
		sig, _ := strings.CutPrefix(ext, "chunk-signature=")
		empty := hexsum(nil)
		want := hex.EncodeToString(mac(c.s.signKey, "AWS4-HMAC-SHA256-PAYLOAD\n"+c.s.date+"\n"+c.s.scope+"\n"+c.prev+"\n"+empty+"\n"+hexsum(c.buf)))
		if subtle.ConstantTimeCompare([]byte(want), []byte(sig)) != 1 {
			return errSig
		}
		c.prev = want
	}
	if c.got += n; c.got > c.want {
		return errChunk
	}
	if n > 0 {
		var crlf [2]byte
		if _, err := io.ReadFull(c.r, crlf[:]); err != nil || !bytes.Equal(crlf[:], []byte("\r\n")) {
			return errChunk
		}
		return nil
	}
	c.done = true
	if c.got != c.want {
		return errChunk
	}
	_, err = io.Copy(io.Discard, io.LimitReader(c.r, 64<<10)) // sumy w stopce; treść pilnuje md5/TLS
	return err
}
