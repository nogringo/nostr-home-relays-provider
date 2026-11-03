# nostr-home-relays-provider

Publishes and maintains a `home-relays` list for [NIP Computed Home Relays](https://openspecs.uid.ovh/spec/npub1kg4sdvz3l4fr99n2jdz2vdxe2mpacva87hkdetv76ywacsfq5leqquw5te/nip-computed-home-relays). Every client that uses the list computes the same 8 home relays for a pubkey, where its kind 10002 lives.

The list is a [generic list](https://openspecs.uid.ovh/spec/npub1kg4sdvz3l4fr99n2jdz2vdxe2mpacva87hkdetv76ywacsfq5leqquw5te/generic-lists) (kind 36205, `d` tag `home-relays`) signed by the provider's key, with one `relay` tag per relay and an empty content.

## How the list is maintained

### Candidates

The candidates are the pinned relays (the 16 of the spec's example by default) and the relays found by discovery.

Once a day, discovery reads the relay reports (NIP-66, kind 30166) that monitors published in the last day on the monitor relays (`wss://monitorlizard.nostr1.com`, `wss://relay.nostr.watch` and `wss://relaypag.es` by default). Finding the relays the network can reach is a job of its own, and the monitors do it. Discovery counts the monitors that reached each public `wss://` relay, and makes candidates of the 100 seen by the most, at least 1 each. It does not go by what the reports say of a relay's requirements: the probe finds out whether the relay takes relay lists from anyone.

- A discovered relay that fails every probe for 7 days is dropped, and not discovered again for 30 days, so that dead relays do not hold the places of live ones. A relay that refuses every probe for a day is dropped the same way: it asks for payment, auth or proof of work, blocks the provider (the NIP-01 prefixes `auth-required`, `blocked`, `invalid`, `mute`, `pow` and `restricted`), or its domain does not exist.
- Discovery keeps one relay per host: a relay that answers on any path would otherwise take a place on the list for every path monitors report of it. The host goes to a pinned relay, then to a listed one, then to the one seen by the most monitors, then to the shortest URL, then to the first in alphabetical order. A listed relay whose host another holds leaves the list at once.
- A discovered relay that falls out of the 100, or that no monitor reached for a day, is dropped, unless it is listed: a listed relay stays as long as it passes its probes.
- A pinned relay is never dropped by discovery.
- An excluded relay leaves the list at once and is never discovered again, until the admin allows it again.

### Probes and the list

Every hour, the provider probes each candidate with its own relay list (kind 10002). A relay passes when, without auth, it still serves the last relay list it accepted from the provider, and it accepts the current one and serves it back.

A run of passed probes goes on through a brief outage: up to 3 hours, once a day at most. With 8 home relays per user, a relay down for an hour or two harms nobody, and a single failed probe would otherwise restart a week of tests. A relay that loses the relay list it accepted, or refuses by policy, ends its run at once. A longer outage ends the run where the outage began.

Each change to the list moves the home relays of some users, so the list changes slowly:

- A new list starts up: nobody relies on it yet, so moving home relays costs nothing, and every candidate joins as soon as it passes. The start-up lasts 14 days (twice the join delay), or until the admin ends it, which they do when they announce the list. A list taken over after a lost state is already in use, so it does not start up.
- After the start-up, a relay joins after passing every probe for 7 days, in turn: the list grows by an eighth of its size a week at most, so that the home relays of each user change by about one a week. The relays seen by the most monitors join first.
- A relay listed before it passed every probe for 7 days is on trial: until it has, it leaves as soon as it fails beyond a brief outage. Ending the start-up early keeps that bar for every relay on the list.
- Any other listed relay leaves after failing every probe for 3 days.
- While the list has fewer than 8 relays, the pinned relays join as soon as they pass, then the discovered ones seen by the most monitors until it has 8.
- A round where more than half of the relays that passed their last probe fail is ignored: the provider is more likely offline than the relays. Relays that kept failing do not count, so that they cannot block every round.
- An empty list is never published.

A monitor can report wrongly, by mistake or on purpose. A relay pushed that way still has to pass 7 days of probes to stay listed, and a listed relay that serves only the provider's own relay list would take one home relay out of 8 from the users it lands on.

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

The compose file runs the latest 0.1 release, and keeps the last 30 MB of logs.

On start, the provider logs its npub and the naddr of the list, and serves its pages on port 3335. Then it logs when a relay fails, once for each new reason, and when it passes again, joins or leaves the list.

`/healthz` answers `ok`, or 503 once the next round is late by more than the probe interval, and at least an hour: the provider is stuck. The image checks it every minute, and an uptime monitor can watch it too.

## Without Nostr

- `/list.json` serves the signed list. Check its signature against the provider's pubkey before trusting it: HTTP only carries it.
- `/<npub>.json` serves the home relays of a pubkey, computed from the list, with the id of the list they come from.

Both answer any origin (CORS) and send an `ETag`, so a client can poll them cheaply.

## Visitors

The home page shows the list, the address to point a client to, and the candidates with the result of their probes: since when a relay is listed, when a tested relay joins, when a failing one leaves. It opens on the listed relays, 50 per page, and links above the table show the testing, failing or all candidates. The search beside them finds the candidates whose URL contains what is typed, among all of them, and the admin overview has it too. Entering an npub, a hex pubkey or a NIP-05 address shows its home relays at `/<npub>`.

## Admin

The admin interface is at `/admin`. On first start, the provider logs a one-time setup link: open it and sign with a NIP-07 browser extension to become the admin. To set the admin in advance instead, set `PROVIDER_ADMIN_PUBKEY`.

The admin pins and excludes candidates, allows excluded relays again, runs a round at once, ends the start-up or starts the list up again, and changes the probe interval, the join and leave delays, the monitor relays, the discovery limits and the publish relays. A pinned relay is tested at once, then joins by the rules above: there is no way to force a relay onto the list, since that would skip the test the stability of the list relies on. An excluded relay leaves at once.

The settings are kept in the state file. The variables that set them are read on first start only.

Behind a reverse proxy that rewrites the `Host` header, set `PROVIDER_URL` to the public URL, otherwise the sign-in is refused as coming from another site.

## Configuration

Every variable is optional. Durations use Go's format, such as `90m` or `168h`.

| Variable | Default | Description |
| --- | --- | --- |
| `PROVIDER_ADDR` | `:3335` | HTTP listen address of the pages and the admin. |
| `PROVIDER_URL` | empty | Public URL, for example `https://home.example.com`. Used for the setup link and the sign-in behind a proxy. |
| `PROVIDER_NAME` | `Home relays` | Name shown on the pages. |
| `PROVIDER_SECRET_KEY` | empty | Provider key, nsec or hex. Without it, a key is generated on first start and kept in `secret.key` in the data directory. |
| `PROVIDER_ADMIN_PUBKEY` | empty | Admin pubkey, npub or hex. Without it, the first person to open the setup link from the log becomes the admin. |
| `PROVIDER_DATA_PATH` | `./data` | Directory of `state.json` (settings, relay history, signed events) and `secret.key`. |
| `PROVIDER_CANDIDATES` | the 16 relays of the spec's example | First start only. Pinned candidates, separated by commas or spaces. |
| `PROVIDER_PUBLISH_RELAYS` | empty | First start only. Relays to publish the list on besides the listed ones. Also the hints of the logged naddr. |
| `PROVIDER_PROBE_INTERVAL` | `1h` | First start only. Time between two rounds of probes, at least `1m`. |
| `PROVIDER_JOIN_AFTER` | `168h` | First start only. How long a relay must pass every probe to join a list of 8 relays or more after the start-up, and how long a relay listed sooner stays on trial. The start-up lasts twice as long. |
| `PROVIDER_LEAVE_AFTER` | `72h` | First start only. How long a listed relay must fail every probe to leave the list. |
| `PROVIDER_MONITOR_RELAYS` | `wss://monitorlizard.nostr1.com`, `wss://relay.nostr.watch`, `wss://relaypag.es` | First start only. Relays where discovery reads the NIP-66 relay reports. |
| `PROVIDER_MIN_MONITORS` | `1` | First start only. How many monitors must have reached a relay in the last day for discovery to make it a candidate. |
| `PROVIDER_MAX_DISCOVERED` | `100` | First start only. How many of the relays seen by the most monitors discovery makes candidates. `0` turns discovery off. |

## Tests

```sh
go test -race -gcflags=all=-d=checkptr=0 ./...
```

`checkptr` is turned off because `fiatjaf.com/nostr` serializes events with pointer arithmetic that it rejects, which crashes the tests under `-race`.
