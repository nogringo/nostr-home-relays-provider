package provider

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
)

const (
	defaultDataPath      = "./data"
	defaultProbeInterval = time.Hour
	defaultJoinAfter     = 7 * 24 * time.Hour
	defaultLeaveAfter    = 3 * 24 * time.Hour
)

// The relays of the spec's example list.
var defaultCandidates = []string{
	"wss://indexer.coracle.social",
	"wss://nostr-pub.wellorder.net",
	"wss://nostr.bitcoiner.social",
	"wss://nostr.data.haus",
	"wss://nostr.oxtr.dev",
	"wss://offchain.pub",
	"wss://purplepag.es",
	"wss://relay.angor.io",
	"wss://relay.coinos.io",
	"wss://relay.ditto.pub",
	"wss://relay.nos.social",
	"wss://relay.nostr.net",
	"wss://relay.nostrplebs.com",
	"wss://relay.primal.net",
	"wss://user.kindpag.es",
	"wss://yabu.me",
}

type Config struct {
	// nil: a key is generated on first start and kept in DataPath.
	SecretKey     *nostr.SecretKey
	Candidates    []string
	PublishRelays []string
	DataPath      string
	ProbeInterval time.Duration
	JoinAfter     time.Duration
	LeaveAfter    time.Duration
}

func LoadConfig() (Config, error) {
	cfg := Config{
		DataPath:      envOrDefault("PROVIDER_DATA_PATH", defaultDataPath),
		ProbeInterval: defaultProbeInterval,
		JoinAfter:     defaultJoinAfter,
		LeaveAfter:    defaultLeaveAfter,
	}

	if raw := os.Getenv("PROVIDER_SECRET_KEY"); raw != "" {
		key, err := parseSecretKey(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PROVIDER_SECRET_KEY must be an nsec or a 64-character hex secret key: %w", err)
		}
		cfg.SecretKey = &key
	}

	var err error
	if cfg.Candidates, err = parseRelays("PROVIDER_CANDIDATES", envOrDefault("PROVIDER_CANDIDATES", strings.Join(defaultCandidates, ","))); err != nil {
		return Config{}, err
	}
	if len(cfg.Candidates) == 0 {
		return Config{}, fmt.Errorf("PROVIDER_CANDIDATES must list at least one relay")
	}
	if cfg.PublishRelays, err = parseRelays("PROVIDER_PUBLISH_RELAYS", os.Getenv("PROVIDER_PUBLISH_RELAYS")); err != nil {
		return Config{}, err
	}

	for name, target := range map[string]*time.Duration{
		"PROVIDER_PROBE_INTERVAL": &cfg.ProbeInterval,
		"PROVIDER_JOIN_AFTER":     &cfg.JoinAfter,
		"PROVIDER_LEAVE_AFTER":    &cfg.LeaveAfter,
	} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		duration, err := time.ParseDuration(raw)
		if err != nil || duration <= 0 {
			return Config{}, fmt.Errorf("%s must be a positive duration such as 90m or 168h", name)
		}
		*target = duration
	}

	return cfg, nil
}

func parseRelays(name, raw string) ([]string, error) {
	var relays []string
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		relay, err := homerelays.Normalize(field)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if !slices.Contains(relays, relay) {
			relays = append(relays, relay)
		}
	}
	return relays, nil
}

func parseSecretKey(raw string) (nostr.SecretKey, error) {
	if !strings.HasPrefix(raw, "nsec1") {
		return nostr.SecretKeyFromHex(raw)
	}
	prefix, value, err := nip19.Decode(raw)
	if err != nil {
		return nostr.SecretKey{}, err
	}
	key, ok := value.(nostr.SecretKey)
	if prefix != "nsec" || !ok {
		return nostr.SecretKey{}, fmt.Errorf("not an nsec")
	}
	return key, nil
}

func envOrDefault(name string, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
