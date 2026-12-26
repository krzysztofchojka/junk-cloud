// Package cluster łączy node'y: wzajemny TLS 1.3 z przypiętymi kluczami,
// yamux i zwykłe HTTP w obie strony po jednym połączeniu wychodzącym.
package cluster

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"time"
)

const alpn = "junk-cloud/1"

// Identity: ID node'a to skrót jego klucza, więc nie da się podszyć pod ID.
type Identity struct {
	ID   string
	FP   string
	cert tls.Certificate
}

func NewKey() []byte {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return k.Seed()
}

func LoadIdentity(seed []byte) (*Identity, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("uszkodzony klucz node'a")
	}
	k := ed25519.NewKeyFromSeed(seed)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "junk-cloud"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, k.Public(), k)
	if err != nil {
		return nil, err
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	fp := fingerprint(c)
	return &Identity{ID: fp[:32], FP: fp, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}}, nil
}

func fingerprint(c *x509.Certificate) string {
	h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(h[:])
}

func peerFP(s tls.ConnectionState) (string, error) {
	if len(s.PeerCertificates) != 1 || s.NegotiatedProtocol != alpn {
		return "", errors.New("to nie jest node junk-cloud")
	}
	return fingerprint(s.PeerCertificates[0]), nil
}

func (i *Identity) server() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{i.cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{alpn},
		ClientAuth: tls.RequireAnyClientCert} // odcisk sprawdza accept()
}

// client łączy się tylko z node'em o znanym odcisku klucza.
func (i *Identity) client(fp string) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{i.cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{alpn},
		InsecureSkipVerify: true, // nie używamy CA; tożsamość sprawdza odcisk poniżej
		VerifyConnection: func(s tls.ConnectionState) error {
			got, err := peerFP(s)
			if err == nil && got != fp {
				err = errors.New("inny klucz node'a niż oczekiwany")
			}
			return err
		}}
}

// Token zaproszenia; działa raz i przez godzinę.
type Token struct {
	Addr   string `json:"a"`
	FP     string `json:"f"`
	Secret string `json:"s"`
}

func (t Token) String() string {
	b, _ := json.Marshal(t)
	return "jc1." + base64.RawURLEncoding.EncodeToString(b)
}

func ParseToken(s string) (t Token, err error) {
	if len(s) < 5 || s[:4] != "jc1." {
		return t, errors.New("to nie jest token junk-cloud")
	}
	b, err := base64.RawURLEncoding.DecodeString(s[4:])
	if err == nil {
		err = json.Unmarshal(b, &t)
	}
	if err != nil || len(t.FP) != 64 || t.Secret == "" {
		return t, errors.New("uszkodzony token")
	}
	return t, nil
}
