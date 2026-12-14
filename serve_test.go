package main

import (
	"strings"
	"testing"

	"github.com/emiago/diago"
	"github.com/emiago/sipgo/sip"
	"github.com/rs/zerolog"
)

// A nonce diago has forgotten must get a fresh stale challenge, not a bare 401.
func TestAuthorizeStaleNonce(t *testing.T) {
	log := zerolog.Nop()
	g := &gateway{log: &log, auth: diago.NewDigestServer(), creds: diago.DigestAuth{Username: "goon", Password: "pw", Realm: realm}}
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Host: "wa-sip"})
	req.AppendHeader(sip.NewHeader("Authorization", `Digest username="goon", realm="wa-sip", nonce="gone", uri="sip:wa-sip", response="x"`))
	res, ok := g.authorize(req)
	w := res.GetHeader("WWW-Authenticate")
	if ok || res.StatusCode != 401 || w == nil || !strings.Contains(w.Value(), "stale=true") {
		t.Fatalf("got ok=%v %d %v", ok, res.StatusCode, w)
	}
}

// A caller name with quotes or line breaks must still give a From header a SIP parser
// reads back as the caller's number (Linphone answered 400 to a bare quote).
func TestQuotedNameKeepsFromHeaderParseable(t *testing.T) {
	for _, name := range []string{`a "b"`, `c "d" e`, `back\slash`, "Evil\r\nVia: x", "plain"} {
		h := &sip.FromHeader{DisplayName: quotedName(name), Address: sip.Uri{User: "+15555550123", Host: realm}}
		var u sip.Uri
		params := sip.NewParams()
		display, err := sip.ParseAddressValue(h.Value(), &u, &params)
		want := strings.NewReplacer("\r", "", "\n", "").Replace(name)
		got := strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(display)
		if err != nil || u.User != "+15555550123" || got != want {
			t.Fatalf("%q: header %q parsed to display=%q user=%q err=%v", name, h.Value(), display, u.User, err)
		}
	}
}
