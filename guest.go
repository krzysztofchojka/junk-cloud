package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"junkcloud/internal/cluster"
	"junkcloud/internal/config"
	"junkcloud/internal/panel"
	"junkcloud/internal/provider"
	"junkcloud/internal/store"
	"junkcloud/internal/update"
	"junkcloud/internal/vault"
)

// Skarbiec: ten sam program na komputerze znajomego. Nie otwiera bazy ani
// silnika, więc nie ma tu czego podejrzeć.

func createGuest(cfg, data string, in founding) error {
	if !cluster.IsGuestToken(strings.TrimSpace(in.Token)) {
		return errors.New("wklej całe zaproszenie, zaczyna się od jcg1.")
	}
	u := store.User{Name: "gość"}
	if err := panel.SetPassword(&u, in.Pass); err != nil {
		return err
	}
	in.Path = filepath.Clean(strings.TrimSpace(in.Path))
	if in.Path == filepath.Join(data, "skarbiec") {
		if err := os.MkdirAll(in.Path, 0o700); err != nil {
			return err
		}
	}
	// Najpierw wszystko, co może się nie udać: zaproszenie działa tylko raz.
	if err := vault.CheckPath(in.Path, in.Quota); err != nil {
		return err
	}
	if _, err := os.Stat(cfg); errors.Is(err, os.ErrNotExist) {
		if err := config.WriteGuest(cfg, in.Name, data, in.IPs...); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	// Klucz zostaje na dysku od razu, żeby przerwana próba nie zmarnowała
	// zaproszenia: powtórka z nowym pozna ten sam komputer.
	draft := filepath.Join(data, "guest-key.json")
	sec := secrets{Guest: true}
	if b, err := os.ReadFile(draft); err != nil || json.Unmarshal(b, &sec) != nil {
		sec = secrets{Seed: cluster.NewKey(), Guest: true}
		b, _ := json.Marshal(sec)
		if err := provider.WriteFile(draft, strings.NewReader(string(b)), int64(len(b))); err != nil {
			return err
		}
	}
	id, err := cluster.LoadIdentity(sec.Seed)
	if err != nil {
		return err
	}
	ctx, f := context.WithTimeout(context.Background(), 40*time.Second)
	defer f()
	r, err := cluster.JoinGuest(ctx, id, in.Token)
	if err != nil {
		return err
	}
	if err := vault.Create(data, vault.Settings{Name: r.Name, Provider: r.Provider, Path: in.Path, Quota: in.Quota, Peers: r.Peers, User: u}); err != nil {
		return err
	}
	return os.Rename(draft, filepath.Join(data, "secret.json"))
}

func runGuest(c *config.Config, id *cluster.Identity) error {
	v, err := vault.Open(c.Node.DataDir, id, version)
	if err != nil {
		return err
	}
	swapped := make(chan struct{})
	up := update.NewTarget(c.Node.DataDir, version, func() { close(swapped) })
	v.Updates(up)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: panel.Guest(v), ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: log.New(io.Discard, "", 0)}
	errc := make(chan error, 8)
	for _, a := range strings.Split(c.Panel.Listen, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		ln, err := net.Listen("tcp", a)
		if err != nil {
			return fmt.Errorf("panel: %w", err)
		}
		log.Printf("panel skarbca: %s", a)
		go func() { errc <- srv.Serve(ln) }()
	}
	done := make(chan struct{})
	go func() { defer close(done); v.Run(ctx) }()
	select {
	case err = <-errc:
		stop()
	case <-swapped:
		time.Sleep(time.Second) // odpowiedź dla serwera
		err = restarting(up.Exe())
		stop()
	case <-ctx.Done():
	}
	log.Print("zamykanie…")
	x, f := context.WithTimeout(context.Background(), 5*time.Second)
	defer f()
	srv.Shutdown(x)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
	if ctx.Err() != nil && errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func guestPasswd(c *config.Config, id *cluster.Identity) error {
	v, err := vault.Open(c.Node.DataDir, id, version)
	if err != nil {
		return err
	}
	p, err := ask("Nowe hasło panelu skarbca: ")
	if err != nil {
		return err
	}
	u := store.User{Name: "gość"}
	if err := panel.SetPassword(&u, p); err != nil {
		return err
	}
	return v.SetUser(u)
}
