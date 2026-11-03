package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/provider"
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("home-relays provider %s probing %d candidates", nip19.EncodeNpub(p.PubKey()), len(cfg.Candidates))
	log.Printf("list: %s", p.Naddr())
	return p.Run(ctx)
}
