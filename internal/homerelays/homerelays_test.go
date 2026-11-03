package homerelays

import (
	"encoding/hex"
	"slices"
	"testing"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
)

func TestOfMatchesTheSpecExample(t *testing.T) {
	const npub = "npub1jlp4rzsraw0nvvuyavgf2z497juw7y44v40ch23lnwzlnre3wuusjhmu65"
	_, value, err := nip19.Decode(npub)
	if err != nil {
		t.Fatal(err)
	}

	candidates := []string{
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
	want := []string{
		"wss://relay.angor.io",
		"wss://relay.primal.net",
		"wss://yabu.me",
		"wss://relay.ditto.pub",
		"wss://purplepag.es",
		"wss://relay.coinos.io",
		"wss://nostr.data.haus",
		"wss://indexer.coracle.social",
	}
	if got := Of(value.(nostr.PubKey), candidates); !slices.Equal(got, want) {
		t.Fatalf("home relays:\n got %v\nwant %v", got, want)
	}

	distance := Distance(npub, "wss://relay.angor.io")
	if got := hex.EncodeToString(distance[:]); got != "0d3d6817a20a2a741ccdad2a51b45e5e3d5e143321dce0137eda8f1673accf5b" {
		t.Fatalf("distance to wss://relay.angor.io: got %s", got)
	}
}

func TestOfReturnsEveryCandidateOfAShortList(t *testing.T) {
	candidates := []string{"wss://a.example.com", "wss://b.example.com"}
	if got := Of(nostr.Generate().Public(), candidates); len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

func TestNormalize(t *testing.T) {
	for raw, want := range map[string]string{
		"wss://relay.example.com":          "wss://relay.example.com",
		"wss://relay.example.com/":         "wss://relay.example.com",
		" WSS://Relay.Example.COM/ ":       "wss://relay.example.com",
		"wss://relay.example.com:443/":     "wss://relay.example.com",
		"ws://relay.example.com:80":        "ws://relay.example.com",
		"wss://relay.example.com:4848":     "wss://relay.example.com:4848",
		"wss://relay.example.com/Inbox//":  "wss://relay.example.com/Inbox",
		"ws://[::1]:3334/":                 "ws://[::1]:3334",
		"wss://relay.example.com:80/path/": "wss://relay.example.com:80/path",
	} {
		if got, err := Normalize(raw); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}

	for _, raw := range []string{
		"",
		"relay.example.com",
		"https://relay.example.com",
		"wss://",
		"wss://user@relay.example.com",
		"wss://relay.example.com/?x=1",
		"wss://relay.example.com/#top",
	} {
		if got, err := Normalize(raw); err == nil {
			t.Errorf("Normalize(%q) = %q, want an error", raw, got)
		}
	}
}
