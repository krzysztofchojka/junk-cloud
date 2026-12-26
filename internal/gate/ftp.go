package gate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	ftpserver "github.com/fclairamb/ftpserverlib"
	"github.com/spf13/afero"

	"junkcloud/internal/engine"
	"junkcloud/internal/files"
)

type FTP struct {
	E        *engine.Engine
	PublicIP string // adres dla połączeń danych, gdy serwer stoi za NAT-em
	Ports    ftpserver.PortRange
	Cert     func(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

// Ports czyta zakres "7780-7799".
func Ports(s string) (ftpserver.PortRange, error) {
	a, b, _ := strings.Cut(strings.ReplaceAll(s, " ", ""), "-")
	x, e1 := strconv.Atoi(a)
	y, e2 := strconv.Atoi(b)
	if e1 != nil || e2 != nil || x < 1 || y < x || y > 65535 {
		return ftpserver.PortRange{}, fmt.Errorf("zły zakres portów %q (przykład: 7780-7799)", s)
	}
	return ftpserver.PortRange{Start: x, End: y}, nil
}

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

func (s *FTP) Serve(ctx context.Context, ln net.Listener) error {
	srv := ftpserver.NewFtpServer(&ftpDriver{FTP: s, ctx: ctx, ln: ln})
	srv.Logger = slog.New(slog.DiscardHandler)
	if err := srv.Listen(); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { srv.Stop() })()
	err := srv.Serve()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

type ftpDriver struct {
	*FTP
	ctx context.Context
	ln  net.Listener
	n   atomic.Int64
}

func (d *ftpDriver) GetSettings() (*ftpserver.Settings, error) {
	return &ftpserver.Settings{Listener: d.ln, PublicHost: d.PublicIP, PassiveTransferPortRange: d.Ports, Banner: "junk-cloud",
		IdleTimeout: 900, ConnectionTimeout: 30, DisableActiveMode: true, DisableSite: true, DisableMFMT: true, DefaultTransferType: ftpserver.TransferTypeBinary}, nil
}

func (d *ftpDriver) ClientConnected(ftpserver.ClientContext) (string, error) {
	if d.n.Add(1) > maxConns { // ClientDisconnected zostanie wywołane tak czy inaczej
		return "za dużo połączeń", errors.New("za dużo połączeń")
	}
	return "junk-cloud", nil
}

func (d *ftpDriver) ClientDisconnected(ftpserver.ClientContext) { d.n.Add(-1) }

func (d *ftpDriver) GetTLSConfig() (*tls.Config, error) {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: d.Cert}, nil
}

// private: VPN, sieć domowa i ten sam komputer.
func private(a net.Addr) bool {
	p, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return false
	}
	ip := p.Addr().Unmap()
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

func (d *ftpDriver) AuthUser(c ftpserver.ClientContext, user, pass string) (ftpserver.ClientDriver, error) {
	if !c.HasTLSForControl() && !private(c.RemoteAddr()) {
		return nil, errors.New("z internetu tylko FTPS: włącz w kliencie jawne szyfrowanie TLS")
	}
	f, err := files.Login(d.E, "ftp", c.RemoteAddr().String(), user, pass)
	if err != nil {
		time.Sleep(time.Second)
		return nil, err
	}
	c.SetPath(f.Home())
	return &ftpFS{d.ctx, f}, nil
}

var errFTP = errors.New("operacja nieobsługiwana")

// ftpFS spełnia afero.Fs; transfery i listy idą przez rozszerzenia.
type ftpFS struct {
	ctx context.Context
	f   *files.FS
}

func (h *ftpFS) GetHandle(name string, flags int, off int64) (ftpserver.FileTransfer, error) {
	if flags&(os.O_WRONLY|os.O_RDWR) != 0 {
		if off > 0 || flags&os.O_APPEND != 0 {
			return nil, errors.New("wznawianie wysyłki nie jest obsługiwane, wyślij plik od początku")
		}
		return h.f.OpenFile(h.ctx, name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0)
	}
	f, err := h.f.OpenFile(h.ctx, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	if off > 0 {
		if _, err := f.Seek(off, 0); err != nil {
			f.Close()
			return nil, err
		}
	}
	return f, nil
}

func (h *ftpFS) ReadDir(name string) ([]os.FileInfo, error) { return readDir(h.ctx, h.f, name) }
func (h *ftpFS) RemoveDir(name string) error                { return h.f.Remove(h.ctx, name, true) }
func (h *ftpFS) Remove(name string) error                   { return h.f.Remove(h.ctx, name, false) }
func (h *ftpFS) RemoveAll(name string) error                { return h.f.RemoveAll(h.ctx, name) }
func (h *ftpFS) Rename(a, b string) error                   { return h.f.Rename(h.ctx, a, b) }
func (h *ftpFS) Stat(name string) (os.FileInfo, error)      { return h.f.Stat(h.ctx, name) }
func (h *ftpFS) Mkdir(name string, m os.FileMode) error     { return h.f.Mkdir(h.ctx, name, m) }
func (h *ftpFS) MkdirAll(name string, m os.FileMode) error  { return h.f.Mkdir(h.ctx, name, m) }
func (h *ftpFS) Name() string                               { return "junk-cloud" }
func (h *ftpFS) Create(string) (afero.File, error)          { return nil, errFTP }
func (h *ftpFS) Open(string) (afero.File, error)            { return nil, errFTP }
func (h *ftpFS) OpenFile(string, int, os.FileMode) (afero.File, error) {
	return nil, errFTP
}
func (h *ftpFS) Chmod(string, os.FileMode) error            { return errFTP }
func (h *ftpFS) Chown(string, int, int) error               { return errFTP }
func (h *ftpFS) Chtimes(string, time.Time, time.Time) error { return errFTP }
