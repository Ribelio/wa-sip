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
