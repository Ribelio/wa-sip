# wa-sip

Bridges one WhatsApp account's 1:1 voice calls to SIP, so a softphone
(Linphone, Baresip) can make and take WhatsApp calls. One static Go binary:
[whatsmeow](https://github.com/polymorfa/hypermeow) (hypermeow fork) +
[meowcaller](https://github.com/purpshell/meowcaller) on the WhatsApp side,
[diago](https://github.com/emiago/diago) on the SIP side (stage 2).

Unofficial client: it can get the number restricted. It runs on the author's main
number on purpose: the spare passed the stage 1 test, and the useful data only
comes from daily use, so the risk is accepted (the author, 2026-12-11).

## Use

    mise run build && mkdir -p state
    ./wa-sip pair -store state/wa-sip.db
    WA_SIP_PASSWORD=... ./wa-sip serve -store state/wa-sip.db -user <name>   # -ip defaults to the LAN address

Register a SIP phone as `<name>@<host>` over UDP; enable G.722 in it (Linphone
ships with it off) for wideband audio, G.711 µ-law is the fallback. Dial
numbers with the country code. `wa-sip <command> -h` documents every flag.
Open UDP 5060 and the `-rtp-ports` range on the host firewall.

`mise run check` is the gate (gofmt, go vet, go test; the same checks `hk` runs before a commit). `mise run test` runs only the tests.

## Release and deploy

goonzo runs a pinned release, never a checkout. From a clean, pushed tree:

    mise run release 0.2.0   # gate, static build, tag v0.2.0, GitHub release
    mise run deploy 0.2.0    # install on goonzo, pin it, restart goonzo/wa-sip

`deploy` drops any live call and rings nothing for a few seconds; pick a quiet moment. The repo is private: goonzo fetches the release through `mise ssh`'s GitHub relay and keeps no token. The daemon itself is declared in goonzo's `~/src/goonzo/mise.toml`, its state in `~/src/goonzo/state/wa-sip/` (backed up with that checkout).

## Stage 1: echo test

    mise run build && mkdir -p state
    ./wa-sip pair -store state/wa-sip.db   # scan the QR from the spare phone
    ./wa-sip echo -store state/wa-sip.db   # call the spare number from another phone

Passes when you hear your own voice about a second later, on two calls (Wi-Fi
and mobile data). Passed 2026-12-01; `serve` passed the same day in both
directions with G.722.

## meowcaller patch

`go.mod` replaces meowcaller with the `wasip-relay` branch of the fork
[Ribelio/meowcaller](https://github.com/Ribelio/meowcaller) (`~/Villa/meowcaller`):
upstream `main` plus the fixes upstream has not merged, each commit naming its
upstream PR. The one that matters most is
[meowcaller#26](https://github.com/purpshell/meowcaller/pull/26): without it,
calls from a phone on mobile data go silent ~1 s in, because the phone migrates
to a relay the gateway never joined (echo test 2026-12-01: passes with it on
Wi-Fi and mobile data, fails without it). Drop a patch once upstream merges an
equivalent; the fork goes when none is left.

To build against a local fork checkout, make a `go.work` (gitignored; `release`
ignores it):

    go work init . && go work edit -replace github.com/purpshell/meowcaller=../meowcaller

To pin a pushed fork commit: `GOWORK=off go mod edit -replace github.com/purpshell/meowcaller=github.com/Ribelio/meowcaller@SHA && GOWORK=off go mod tidy`.

## Reading a failed call

`mise run calls --since HH:MM` reads goonzo's daemon log over ssh and keeps the `INF`, `WRN`, `ERR` and `WARN` lines (`--since` also takes a date and time or a span like `30min`; `--trace` adds the `TRC` audio lines, ~1,000 a minute). One call reads top to bottom:

- `incoming call, ringing the phone`, then `answered on the phone, bridging` or `phone did not answer, rejecting` with the phone's SIP reply: `486 Busy here` means Linphone still had a call up; a timeout means the phone was unreachable.
- `no phone registered`: no device has signed in, or the last one signed out. `phone restored from last run`: after a restart wa-sip rings the contact saved in `state/*.db.contact`.
- `no audio from the phone gap=...`: the phone's network dropped mid-call (Wi-Fi, tunnel).
- `whatsapp side ended reason=...`: the WhatsApp peer or its network ended it; `phone hung up`: Linphone did.
- `hanging up the phone failed`: Linphone never got the BYE and keeps the call open until its no-audio timeout, answering callbacks busy meanwhile.
- `phone refused: auth`: wrong credentials; `stale nonce, re-challenged` is routine.
- `phone registered ... expires_s=...`: each sign-in, with the device address. One account rings one device: the last to sign in wins, so a tablet on the same account takes the calls. `phone unregistered ... cleared=false`: another device signed out, the phone keeps the slot.
