---
owner: CE
slug: wa-sip
about: "WhatsApp 1:1 voice calls to one SIP phone"
---
# wa-sip agent guidance

README.md says what wa-sip does, how to release it and how to read a failed call.

- `mise run check` is the gate; run it before every commit.
- The patched meowcaller is the `wasip-relay` branch of Ribelio/meowcaller; pin a pushed commit in go.mod, never a local path (releases refuse it).
- `wa-sip status` is the contract other tools rely on to restart or upgrade only between calls: exit 0 idle, 1 call live, 2 not running. Keep those codes stable.
