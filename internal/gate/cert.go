package gate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"time"
)

// SelfSigned wczytuje albo tworzy własny certyfikat. Chroni przed
// podsłuchem; klient przy pierwszym połączeniu musi go zaakceptować.
func SelfSigned(file string) (*tls.Certificate, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if e != nil {
			return nil, e
		}
		n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
		c := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: "junk-cloud"}, DNSNames: []string{"junk-cloud"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, e := x509.CreateCertificate(rand.Reader, c, c, &k.PublicKey, k)
		if e != nil {
			return nil, e
		}
		kd, e := x509.MarshalPKCS8PrivateKey(k)
		if e != nil {
			return nil, e
		}
		b = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd})...)
		err = os.WriteFile(file, b, 0o600)
	}
	if err != nil {
		return nil, err
	}
	x, err := tls.X509KeyPair(b, b)
	return &x, err
}
