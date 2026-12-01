# wa-sip

Bridges one WhatsApp account's 1:1 voice calls to SIP, so a softphone
(Linphone, Baresip) can make and take WhatsApp calls. One static Go binary:
[whatsmeow](https://github.com/polymorfa/hypermeow) (hypermeow fork) +
[meowcaller](https://github.com/purpshell/meowcaller) on the WhatsApp side,
[diago](https://github.com/emiago/diago) on the SIP side (stage 2).

Unofficial client: it can get the number restricted. Test on a spare number.

## Use

    CGO_ENABLED=0 go build -o wa-sip . && mkdir -p state
    ./wa-sip pair -store state/wa-sip.db
    WA_SIP_PASSWORD=... ./wa-sip serve -store state/wa-sip.db -user <name>   # -ip defaults to the LAN address

Register a SIP phone as `<name>@<host>` over UDP; enable G.722 in it (Linphone
ships with it off) for wideband audio, G.711 µ-law is the fallback. Dial
numbers with the country code. `wa-sip <command> -h` documents every flag.
Open UDP 5060 and the `-rtp-ports` range on the host firewall.

## Stage 1: echo test

    CGO_ENABLED=0 go build -o wa-sip . && mkdir -p state
    ./wa-sip pair -store state/wa-sip.db   # scan the QR from the spare phone
    ./wa-sip echo -store state/wa-sip.db   # call the spare number from another phone

Passes when you hear your own voice about a second later, on two calls (Wi-Fi
and mobile data). Passed 2026-12-01; `serve` passed the same day in both
directions with G.722.

## meowcaller patch

`go.mod` replaces meowcaller with `../meowcaller`: upstream `c48c3e2` plus the
four commits of [meowcaller#26](https://github.com/purpshell/meowcaller/pull/26)
(unmerged). Without them, calls from a phone on mobile data go silent ~1 s in:
the phone migrates to a relay the gateway never joined. Verified 2026-12-01:
echo test passes on Wi-Fi and mobile data with the patch, fails without it.
