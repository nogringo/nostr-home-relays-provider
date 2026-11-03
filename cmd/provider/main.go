package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/provider"
	"nostr-home-relays-provider/internal/web"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := provider.LoadConfig()
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}

	p, err := provider.New(cfg, log.Default())
	if err != nil {
		return err
	}
	if p.GeneratedKey {
		log.Printf("generated a new key in %s", filepath.Join(cfg.DataPath, "secret.key"))
	}

	site := web.New(web.Config{
		Name:        cfg.Name,
		PublicURL:   cfg.PublicURL,
		Provider:    p,
		AdminPubKey: cfg.AdminPubKey,
		Log:         log.New(os.Stderr, "[admin] ", log.LstdFlags),
	})
	mux := http.NewServeMux()
	site.Register(mux)
	if link, ok := site.SetupLink(web.BaseURL(cfg.PublicURL, cfg.Addr)); ok {
		log.Printf("no admin yet: open %s and sign to become the admin", link)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("home-relays provider %s, listening on %s", nip19.EncodeNpub(p.PubKey()), cfg.Addr)
	log.Printf("list: %s", p.Naddr())

	server := &http.Server{Addr: cfg.Addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.ListenAndServe() }()
	ran := make(chan error, 1)
	go func() { ran <- p.Run(ctx) }()

	select {
	case err = <-ran:
	case err = <-served:
		err = fmt.Errorf("web server stopped: %w", err)
		stop()
		<-ran
	}
	server.Shutdown(context.Background())
	return err
}
