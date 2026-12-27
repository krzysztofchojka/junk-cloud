package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	load := func(ips ...string) *Config {
		p := filepath.Join(dir, "c.toml")
		os.Remove(p)
		if err := Write(p, "dom", dir, "", ips...); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := load(); c.SMB.Listen != "" || c.Cluster.Listen != "" || len(c.Cluster.Advertise) != 0 || c.SFTP.Listen != "127.0.0.1:7775" {
		t.Fatalf("%+v", c)
	}
	c := load("10.8.0.1", "192.168.1.5")
	if c.SMB.Listen != "10.8.0.1:445, 192.168.1.5:445" || c.Cluster.Listen != "10.8.0.1:7773" || len(c.Cluster.Advertise) != 1 || c.Cluster.Advertise[0] != "10.8.0.1:7773" ||
		c.SFTP.Listen != "127.0.0.1:7775, 10.8.0.1:7775, 192.168.1.5:7775" {
		t.Fatalf("%+v", c)
	}
}

// Ustawienia sprzed wersji 0.9.0 mają sekcję [ftp].
func TestOldFTP(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	Write(p, "dom", "/x", "")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, append(b, "\n[ftp]\nlisten = \"10.8.0.1:7776\"\npassive_ports = \"7780-7799\"\n"...), 0o600)
	if c, err := Load(p); err != nil || len(c.OldFTP) == 0 {
		t.Fatal(c, err)
	}
}
