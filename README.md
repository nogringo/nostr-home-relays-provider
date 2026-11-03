# nostr-home-relays-provider

Publishes and maintains a `home-relays` list for [NIP Computed Home Relays](https://openspecs.uid.ovh/spec/npub1kg4sdvz3l4fr99n2jdz2vdxe2mpacva87hkdetv76ywacsfq5leqquw5te/nip-computed-home-relays). Every client that uses the list computes the same 8 home relays for a pubkey, where its kind 10002 lives.

The list is a [generic list](https://openspecs.uid.ovh/spec/npub1kg4sdvz3l4fr99n2jdz2vdxe2mpacva87hkdetv76ywacsfq5leqquw5te/generic-lists) (kind 36205, `d` tag `home-relays`) signed by the provider's key, with one `relay` tag per relay and an empty content.

## How the list is maintained

Every hour, the provider probes each candidate relay with its own relay list (kind 10002). A relay passes when, without auth, it still serves the last relay list it accepted from the provider, and it accepts the current one and serves it back.

Each change to the list moves the home relays of some users, so the list changes slowly:

- A relay joins after passing every probe for 7 days.
- A listed relay leaves after failing every probe for 3 days.
- While the list has fewer than 8 relays, a relay joins as soon as it passes. On first start, every candidate that passes is listed.
- A relay removed from the candidates leaves at once.
- A round where more than half of the probes fail is ignored: the provider is more likely offline than the relays.
- An empty list is never published.

After each round, the list is published to every listed relay and to the publish relays. A new version is signed only when its relays change. The provider's own relay list points to its home relays on its own list.

When the state is lost, the provider takes over the list its key already published instead of starting over.

Relay URLs are published normalized (lowercase scheme and host, no default port, no trailing `/`), so clients can hash them as they are.

## Run

```sh
docker compose up -d
```

or, from source:

```sh
go run ./cmd/provider
```

On start, the provider logs its npub and the naddr of the list. Clients find the list at `36205:<provider pubkey>:home-relays`.

## Configuration

Every variable is optional. Durations use Go's format, such as `90m` or `168h`.

| Variable | Default | Description |
| --- | --- | --- |
| `PROVIDER_SECRET_KEY` | empty | Provider key, nsec or hex. Without it, a key is generated on first start and kept in `secret.key` in the data directory. |
| `PROVIDER_CANDIDATES` | the 16 relays of the spec's example | Relays the list is chosen from, separated by commas or spaces. |
| `PROVIDER_PUBLISH_RELAYS` | empty | Relays to publish the list on besides the listed ones. Also the hints of the logged naddr. |
| `PROVIDER_PROBE_INTERVAL` | `1h` | Time between two rounds of probes. |
| `PROVIDER_JOIN_AFTER` | `168h` | How long a relay must pass every probe to join a list of 8 relays or more. |
| `PROVIDER_LEAVE_AFTER` | `72h` | How long a listed relay must fail every probe to leave the list. |
| `PROVIDER_DATA_PATH` | `./data` | Directory of `state.json` (relay history, signed events) and `secret.key`. |

## Tests

```sh
go test -race -gcflags=all=-d=checkptr=0 ./...
```

`checkptr` is turned off because `fiatjaf.com/nostr` serializes events with pointer arithmetic that it rejects, which crashes the tests under `-race`.
