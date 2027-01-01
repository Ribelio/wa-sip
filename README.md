# wa-sip

Bridges one WhatsApp account's 1:1 voice calls to SIP, so a softphone
(Linphone, Baresip) can make and take WhatsApp calls. One static Go binary:
[whatsmeow](https://github.com/polymorfa/hypermeow) (hypermeow fork) +
[meowcaller](https://github.com/purpshell/meowcaller) on the WhatsApp side,
[diago](https://github.com/emiago/diago) on the SIP side.

## Before you try it

wa-sip is an unofficial WhatsApp client: it signs in to your account as a
linked device, the way WhatsApp Web does, but WhatsApp didn't make it and
doesn't allow it. WhatsApp can restrict or ban numbers that use unofficial
clients, without warning and without appeal. Use a number you could afford to
lose. The author runs it on his main number, knowing the risk; that call is
yours to make.

It handles 1:1 voice calls only: no video, group calls or messages. Calls go
between WhatsApp and one SIP phone on your network.

## Install

On a Raspberry Pi (64-bit OS) or any Linux machine (x86_64 or aarch64) with
[mise](https://mise.jdx.dev):

    mise use -g packslip:Ribelio/wa-sip

mise checks each release's [packslip](https://packslip.dev) signature, made by
this repository's release workflow, before it installs it.

## Use

    mkdir -p state
    wa-sip pair -store state/wa-sip.db     # scan the QR with WhatsApp > Linked devices
    WA_SIP_PASSWORD=... wa-sip serve -store state/wa-sip.db -user <name>   # -ip defaults to the LAN address

Register a SIP phone as `<name>@<host>` over UDP with that password; enable
G.722 in it (Linphone ships with it off) for wideband audio, G.711 µ-law is the
fallback. Dial numbers with the country code. Open UDP 5060 and the
`-rtp-ports` range on the host firewall. `wa-sip <command> -h` documents every
flag.

`wa-sip status -store state/wa-sip.db` asks the running `serve` whether a call
is live: exit 0 idle, 1 a call is live, 2 not running (`--json` for scripts).
Use it to restart or upgrade only between calls.

## Develop

`mise run check` is the gate (gofmt, go vet, go test; the same checks `hk`
runs before a commit). `mise run test` runs only the tests, `mise run build`
builds `./wa-sip`.

`mise run release X.Y.Z` tags a clean, pushed tree; the release workflow then
builds both Linux binaries, publishes the GitHub release and signs it with
packslip.

### Echo test

    wa-sip pair -store state/wa-sip.db   # pair a spare number
    wa-sip echo -store state/wa-sip.db   # call it from another phone

Passes when you hear your own voice about a second later, on Wi-Fi and on
mobile data.

### meowcaller patch

`go.mod` replaces meowcaller with the `wasip-relay` branch of the fork
[Ribelio/meowcaller](https://github.com/Ribelio/meowcaller): upstream `main`
plus the fixes upstream has not merged, each commit naming its upstream PR.
The one that matters most is
[meowcaller#26](https://github.com/purpshell/meowcaller/pull/26): without it,
calls from a phone on mobile data go silent ~1 s in, because the phone migrates
to a relay the gateway never joined. Drop a patch once upstream merges an
equivalent; the fork goes when none is left.

To build against a local fork checkout, make a `go.work` (gitignored; releases
ignore it):

    go work init . && go work edit -replace github.com/purpshell/meowcaller=../Forks/meowcaller

To pin a pushed fork commit: `GOWORK=off go mod edit -replace github.com/purpshell/meowcaller=github.com/Ribelio/meowcaller@SHA && GOWORK=off go mod tidy`.

## Reading a failed call

`serve` logs one line per event at `INF`, `WRN` and `ERR`, plus `DBG` detail;
`serve -v` adds the per-packet audio trace (`TRC`, ~16,000 lines a minute in a
call). One call reads top to bottom:

- `incoming call, ringing the phone`, then `answered on the phone, bridging`, `phone declined, rejecting` (only on SIP `603 Decline`), or `phone did not answer, leaving call open` with the phone's SIP reply: `486 Busy here` means the phone still had a call up; a timeout means it was unreachable. Unreachable or busy phones do not reject the WhatsApp call, so other devices on the account keep ringing.
- `group call, ignoring`, `own-account call, ignoring`, `no phone registered, ignoring`, `busy, ignoring`: wa-sip stayed passive on the offer (no preaccept, no reject). `phone restored from last run`: after a restart wa-sip rings the contact saved in `<store>.contact`.
- `no audio from the phone gap=...`: the phone's network dropped mid-call (Wi-Fi, tunnel).
- `whatsapp side ended reason=...`: the WhatsApp peer or its network ended it; `phone hung up`: the phone did.
- `hanging up the phone failed`: the phone never got the BYE and keeps the call open until its no-audio timeout, answering callbacks busy meanwhile.
- `phone refused: auth`: wrong credentials; `stale nonce, re-challenged` is routine.
- `phone registered ... expires_s=...`: each sign-in, with the device address. One account rings one device: the last to sign in wins, so a tablet on the same account takes the calls. `phone unregistered ... cleared=false`: another device signed out, the phone keeps the slot.
