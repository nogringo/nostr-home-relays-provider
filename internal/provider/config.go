package provider

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"

	"nostr-home-relays-provider/internal/homerelays"
)

const (
	defaultAddr     = ":3335"
	defaultName     = "Home relays"
	defaultDataPath = "./data"
	// Probing more often would only load the relays.
	MinProbeInterval = time.Minute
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

// Where the NIP-66 monitors publish their relay reports.
var defaultMonitorRelays = []string{
	"wss://monitorlizard.nostr1.com",
	"wss://relay.nostr.watch",
	"wss://relaypag.es",
}

// Settings are kept in the state and changed by the admin.
type Settings struct {
	// Pinned candidates: discovery never drops them.
	Candidates []string `json:"candidates"`
	// Relays the admin took off the candidates, that discovery must not bring back.
	Excluded      []string      `json:"excluded,omitempty"`
	PublishRelays []string      `json:"publishRelays"`
	ProbeInterval time.Duration `json:"probeInterval"`
	JoinAfter     time.Duration `json:"joinAfter"`
	LeaveAfter    time.Duration `json:"leaveAfter"`
	// Discovery reads the relay reports on MonitorRelays, and makes candidates of the MaxDiscovered
	// relays seen by the most monitors, at least MinMonitors each. 0 turns it off.
	MonitorRelays []string `json:"monitorRelays"`
	MinMonitors   int      `json:"minMonitors"`
	MaxDiscovered int      `json:"maxDiscovered"`
}

func DefaultSettings() Settings {
	return Settings{
		Candidates:    slices.Clone(defaultCandidates),
		ProbeInterval: time.Hour,
		JoinAfter:     7 * 24 * time.Hour,
		LeaveAfter:    3 * 24 * time.Hour,
		MonitorRelays: slices.Clone(defaultMonitorRelays),
		MinMonitors:   1,
		MaxDiscovered: 100,
	}
}

func (s Settings) clone() Settings {
	s.Candidates = slices.Clone(s.Candidates)
	s.Excluded = slices.Clone(s.Excluded)
	s.PublishRelays = slices.Clone(s.PublishRelays)
	s.MonitorRelays = slices.Clone(s.MonitorRelays)
	return s
}

type Config struct {
	// nil: a key is generated on first start and kept in DataPath.
	SecretKey *nostr.SecretKey
	DataPath  string
	Addr      string
	// PROVIDER_URL. Its host is accepted besides the request's, for proxies that rewrite the Host header.
	PublicURL string
	Name      string
	// Takes precedence over the admin claimed through the setup link.
	AdminPubKey *nostr.PubKey
	// The settings on first start. The admin changes them afterwards, and the variables are ignored.
	Settings        Settings
	SettingsFromEnv []string
}

func LoadConfig() (Config, error) {
	cfg := Config{
		DataPath:  envOrDefault("PROVIDER_DATA_PATH", defaultDataPath),
		Addr:      envOrDefault("PROVIDER_ADDR", defaultAddr),
		PublicURL: os.Getenv("PROVIDER_URL"),
		Name:      envOrDefault("PROVIDER_NAME", defaultName),
		Settings:  DefaultSettings(),
	}

	if raw := os.Getenv("PROVIDER_SECRET_KEY"); raw != "" {
		key, err := parseSecretKey(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PROVIDER_SECRET_KEY must be an nsec or a 64-character hex secret key: %w", err)
		}
		cfg.SecretKey = &key
	}

	if raw := os.Getenv("PROVIDER_ADMIN_PUBKEY"); raw != "" {
		admin, err := ParsePubKey(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PROVIDER_ADMIN_PUBKEY must be an npub or a 64-character hex nostr pubkey: %w", err)
		}
		cfg.AdminPubKey = &admin
	}

	if cfg.PublicURL != "" {
		if u, err := url.Parse(cfg.PublicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("PROVIDER_URL must be an http:// or https:// URL, such as https://home.example.com")
		}
	}

	for name, target := range map[string]*[]string{
		"PROVIDER_CANDIDATES":     &cfg.Settings.Candidates,
		"PROVIDER_PUBLISH_RELAYS": &cfg.Settings.PublishRelays,
		"PROVIDER_MONITOR_RELAYS": &cfg.Settings.MonitorRelays,
	} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		relays, err := ParseRelays(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", name, err)
		}
		*target = relays
		cfg.SettingsFromEnv = append(cfg.SettingsFromEnv, name)
	}
	if len(cfg.Settings.Candidates) == 0 {
		return Config{}, fmt.Errorf("PROVIDER_CANDIDATES must list at least one relay")
	}

	for name, target := range map[string]*time.Duration{
		"PROVIDER_PROBE_INTERVAL": &cfg.Settings.ProbeInterval,
		"PROVIDER_JOIN_AFTER":     &cfg.Settings.JoinAfter,
		"PROVIDER_LEAVE_AFTER":    &cfg.Settings.LeaveAfter,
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
		cfg.SettingsFromEnv = append(cfg.SettingsFromEnv, name)
	}
	for name, target := range map[string]*int{
		"PROVIDER_MIN_MONITORS":   &cfg.Settings.MinMonitors,
		"PROVIDER_MAX_DISCOVERED": &cfg.Settings.MaxDiscovered,
	} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || (n == 0 && name == "PROVIDER_MIN_MONITORS") {
			return Config{}, fmt.Errorf("%s must be a whole number, at least 1 for PROVIDER_MIN_MONITORS and 0 for PROVIDER_MAX_DISCOVERED", name)
		}
		*target = n
		cfg.SettingsFromEnv = append(cfg.SettingsFromEnv, name)
	}
	if cfg.Settings.ProbeInterval < MinProbeInterval {
		return Config{}, fmt.Errorf("PROVIDER_PROBE_INTERVAL must be at least %s", MinProbeInterval)
	}
	slices.Sort(cfg.SettingsFromEnv)

	return cfg, nil
}

// ParseRelays reads relay URLs separated by commas or whitespace, normalized and without duplicates.
func ParseRelays(raw string) ([]string, error) {
	var relays []string
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		relay, err := homerelays.Normalize(field)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(relays, relay) {
			relays = append(relays, relay)
		}
	}
	return relays, nil
}

// ParsePubKey accepts a hex pubkey, an npub or an nprofile, with or without the nostr: prefix of NIP-21.
func ParsePubKey(raw string) (nostr.PubKey, error) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "nostr:")
	if len(raw) == 64 {
		return nostr.PubKeyFromHex(strings.ToLower(raw))
	}
	prefix, value, err := nip19.Decode(raw)
	if err != nil {
		return nostr.PubKey{}, err
	}
	switch value := value.(type) {
	case nostr.PubKey:
		return value, nil
	case nostr.ProfilePointer:
		return value.PublicKey, nil
	}
	return nostr.PubKey{}, fmt.Errorf("%s does not name a pubkey", prefix)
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
