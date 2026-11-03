// Package homerelays implements NIP Computed Home Relays:
// https://openspecs.uid.ovh/spec/npub1kg4sdvz3l4fr99n2jdz2vdxe2mpacva87hkdetv76ywacsfq5leqquw5te/nip-computed-home-relays
package homerelays

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
)

const (
	// A home-relays list is a generic list (kind 36205) named by its d tag.
	Kind     nostr.Kind = 36205
	ListName            = "home-relays"
	Count               = 8
)

// Normalize returns a relay URL in the form that is hashed and published: lowercase scheme and
// host, no default port, no trailing slash. Anything but a bare ws:// or wss:// URL is refused.
func Normalize(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "wss" && scheme != "ws" {
		return "", fmt.Errorf("%q is not a ws:// or wss:// URL", raw)
	}
	if u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%q is not a bare relay URL", raw)
	}

	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && !(scheme == "wss" && port == "443") && !(scheme == "ws" && port == "80") {
		host += ":" + port
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// Distance is sha256(npub) XOR sha256(url). It is big-endian, so comparing two distances as
// bytes compares them as 256-bit integers.
func Distance(npub, relayURL string) [32]byte {
	distance := sha256.Sum256([]byte(npub))
	urlHash := sha256.Sum256([]byte(relayURL))
	for i := range distance {
		distance[i] ^= urlHash[i]
	}
	return distance
}

// Candidates returns the relays a home-relays list names, normalized, skipping invalid ones.
func Candidates(list nostr.Event) []string {
	var candidates []string
	for tag := range list.Tags.FindAll("relay") {
		if url, err := Normalize(tag[1]); err == nil && !slices.Contains(candidates, url) {
			candidates = append(candidates, url)
		}
	}
	return candidates
}

// Of returns the home relays of pubkey among normalized candidates, closest first.
func Of(pubkey nostr.PubKey, candidates []string) []string {
	npub := nip19.EncodeNpub(pubkey)
	type ranked struct {
		url      string
		distance [32]byte
	}
	all := make([]ranked, len(candidates))
	for i, candidate := range candidates {
		all[i] = ranked{candidate, Distance(npub, candidate)}
	}
	slices.SortFunc(all, func(a, b ranked) int { return bytes.Compare(a.distance[:], b.distance[:]) })

	home := make([]string, min(Count, len(all)))
	for i := range home {
		home[i] = all[i].url
	}
	return home
}
