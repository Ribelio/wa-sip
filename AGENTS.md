---
owner: CE
slug: wa-sip
about: "WhatsApp 1:1 voice calls to one SIP phone, deployed on goonzo"
---
# wa-sip agent guidance

CE owns this repo; read `~/Villa/KE/comms/AGENTS.md` first. README.md says what wa-sip does and how to read a failed call.

- It runs on the author's main WhatsApp number on purpose (CE README ruling "wa-sip runs on the author's main WhatsApp number"). Every deploy reaches his real calls.
- Code lives here; goonzo only runs it. The daemon is `goonzo/wa-sip`, declared in goonzo's `~/src/goonzo/mise.toml`, its password in that repo's fnox. Never restart it, or any daemon on goonzo, without the author's yes.
- The patched meowcaller is the `wasip-relay` branch of `~/Villa/meowcaller` (Ribelio/meowcaller).
- Issues go in Kata's `comms` project, titled `wa-sip: ...`.
