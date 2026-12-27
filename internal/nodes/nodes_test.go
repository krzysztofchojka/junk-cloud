package nodes

import (
	"testing"

	"junkcloud/internal/store"
)

func list(l []URL) (o string) {
	for _, u := range l {
		o += u.Scope + "=" + u.URL + " "
	}
	return
}

func TestURLs(t *testing.T) {
	n := store.Node{Advertise: "10.8.0.1:7773", S3URL: "https://stary.example.com/", Svc: store.Services{
		S3: "127.0.0.1:7771, 10.8.0.1:7771", Panel: "127.0.0.1:7772", SFTP: "0.0.0.0:7775", DAV: ":7774", DAVTLS: true, SMB: "10.8.0.1:445"}}
	u := URLs(n, store.Addr{SFTP: "sftp://node2.example.com:7775"})
	for k, w := range map[string]string{
		"s3":     "public=https://stary.example.com private=http://10.8.0.1:7771 local=http://127.0.0.1:7771 ",
		"panel":  "local=http://127.0.0.1:7772 ",
		"sftp":   "public=sftp://node2.example.com:7775 private=sftp://10.8.0.1:7775 local=sftp://127.0.0.1:7775 ",
		"webdav": "private=https://10.8.0.1:7774 local=https://127.0.0.1:7774 ",
		"smb":    "private=smb://10.8.0.1 ",
	} {
		if g := list(u[k]); g != w {
			t.Errorf("%s: %q, miało być %q", k, g, w)
		}
	}
	if g := list(URLs(n, store.Addr{S3: "https://node2.example.com"})["s3"][:1]); g != "public=https://node2.example.com " {
		t.Error("adres z panelu ma pierwszeństwo:", g)
	}
}

// SFTP na wszystkich adresach dostaje domenę serwera; na samym VPN-ie nie.
func TestSFTPDomain(t *testing.T) {
	a := store.Addr{S3: "https://node2.example.com"}
	n := store.Node{Advertise: "10.8.0.1:7773", Svc: store.Services{SFTP: "0.0.0.0:7775"}}
	if g := list(URLs(n, a)["sftp"][:1]); g != "public=sftp://node2.example.com:7775 " {
		t.Error(g)
	}
	n.Svc.SFTP = "10.8.0.1:7775"
	if g := list(URLs(n, a)["sftp"]); g != "private=sftp://10.8.0.1:7775 " {
		t.Error(g)
	}
}

// WebDAV jest też pod adresem S3, ale tylko przez HTTPS.
func TestDAVWeb(t *testing.T) {
	n := store.Node{Svc: store.Services{DAV: "10.8.0.1:7774", DAVWeb: true}}
	if g := list(URLs(n, store.Addr{S3: "https://node2.example.com"})["webdav"]); g != "public=https://node2.example.com/-/dav private=http://10.8.0.1:7774 " {
		t.Error(g)
	}
	if g := list(URLs(n, store.Addr{S3: "http://node2.example.com"})["webdav"]); g != "private=http://10.8.0.1:7774 " {
		t.Error(g)
	}
}

func TestClean(t *testing.T) {
	a, err := Clean(store.Addr{Domain: " NODE2.cloud.Example.com ", S3: "https://node2.example.com/", SFTP: "sftp://x.example.com:22"})
	if err != nil || a.Domain != "node2.cloud.example.com" || a.S3 != "https://node2.example.com" {
		t.Fatal(a, err)
	}
	for _, x := range []store.Addr{{Domain: "https://a.pl"}, {Domain: "a.pl:80"}, {Domain: "a"}, {S3: "a.pl"}, {S3: "https://a.pl/x"},
		{S3: "https://u:p@a.pl"}, {S3: "javascript://a.pl"}, {SFTP: "https://a.pl"}} {
		if _, err := Clean(x); err == nil {
			t.Error("przyjęte:", x)
		}
	}
}

func TestScope(t *testing.T) {
	for h, w := range map[string]string{"127.0.0.1": Local, "[::1]": Local, "localhost": Local, "10.1.2.3": Private, "100.64.1.1": Private,
		"fd00::1": Private, "8.8.8.8": Public, "a.example.com": Public, "::ffff:10.0.0.1": Private} {
		if g := Scope(h); g != w {
			t.Errorf("%s: %s", h, g)
		}
	}
}
