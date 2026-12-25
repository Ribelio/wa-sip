package main

import (
	"bytes"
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

// Without -v the per-packet audio trace stays out of the log; -v brings it back.
func TestSetLogLevelGatesTrace(t *testing.T) {
	defer zerolog.SetGlobalLevel(zerolog.GlobalLevel())
	var buf bytes.Buffer
	log := zerolog.New(&buf)
	setLogLevel(false)
	log.Trace().Msg("frame")
	log.Debug().Msg("detail")
	if strings.Contains(buf.String(), "frame") || !strings.Contains(buf.String(), "detail") {
		t.Fatalf("without -v: want debug and no trace, got %q", buf.String())
	}
	buf.Reset()
	setLogLevel(true)
	log.Trace().Msg("frame")
	if !strings.Contains(buf.String(), "frame") {
		t.Fatalf("with -v: want trace, got %q", buf.String())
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

func TestIncomingFromUsesAdvertisedHost(t *testing.T) {
	g := &gateway{creds: diago.DigestAuth{Realm: realm}, ip: "192.0.2.10", port: 5060}
	h := g.incomingFrom("+15555550123", "Alice")
	if h.Address.User != "+15555550123" || h.Address.Host != "192.0.2.10" || h.Address.Port != 0 {
		t.Fatalf("got %+v, want user=+15555550123 host=192.0.2.10 port=0", h.Address)
	}
	g.port = 5070
	if got := g.incomingFrom("+15555550123", "Alice").Address.Port; got != 5070 {
		t.Fatalf("non-default port: got %d, want 5070", got)
	}
}
