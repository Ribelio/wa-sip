package main

import (
	"bytes"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtcp"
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

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Repeated non-RTCP probes on the RTCP port (Linphone's 500 ms STUN Binding Requests,
// version 0) must log one warning per call and the total at hang-up, while valid RTCP
// packets on the same session are still parsed and delivered.
func TestRTCPUnmarshalLoggedOncePerCall(t *testing.T) {
	prev := media.DefaultLogger()
	defer media.SetDefaultLogger(prev)

	var buf syncBuffer
	h := newRTCPMediaHandler(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	media.SetDefaultLogger(slog.New(h))

	rtpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	rtcpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()

	sess := &media.MediaSession{}
	sess.InitWithListeners(rtpConn, rtcpConn, sender.LocalAddr().(*net.UDPAddr))
	rtpSess := media.NewRTPSession(sess)
	gotRTCP := make(chan rtcp.Packet, 1)
	rtpSess.OnReadRTCP(func(pkt rtcp.Packet, _ media.RTPReadStats) {
		select {
		case gotRTCP <- pkt:
		default:
		}
	})
	if err := rtpSess.MonitorBackground(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = rtpSess.MonitorClose()
		_ = sess.Close()
	}()

	// RFC 5389 STUN Binding Request: top 2 bits are 00 (version 0 != 2).
	stunProbe := []byte{
		0x00, 0x01, 0x00, 0x00,
		0x21, 0x12, 0xa4, 0x42,
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c,
	}
	const probes = 5
	for range probes {
		if _, err := sender.WriteToUDP(stunProbe, rtcpConn.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatal(err)
		}
	}

	good, err := (&rtcp.ReceiverReport{SSRC: 0x12345678}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.WriteToUDP(good, rtcpConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}

	select {
	case pkt := <-gotRTCP:
		rr, ok := pkt.(*rtcp.ReceiverReport)
		if !ok || rr.SSRC != 0x12345678 {
			t.Fatalf("got RTCP packet %#v, want ReceiverReport SSRC=0x12345678", pkt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for valid RTCP packet")
	}

	// Wait briefly if any probe is still being counted, though localhost UDP delivers in order.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		h.state.mu.Lock()
		n := h.state.count
		h.state.mu.Unlock()
		if n == probes {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	during := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(during) != 1 {
		t.Fatalf("during call: want 1 warning line for %d probes, got %d:\n%s", probes, len(during), buf.String())
	}
	if !strings.Contains(during[0], "level=WARN") || !strings.Contains(during[0], "rtcp: invalid packet version") {
		t.Fatalf("during call: want WARN with parse error, got %q", during[0])
	}

	h.flush()
	after := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(after) != 2 {
		t.Fatalf("after hang-up: want 2 lines (first warn + total), got %d:\n%s", len(after), buf.String())
	}
	if !strings.Contains(after[1], "level=WARN") || !strings.Contains(after[1], "count=5") || !strings.Contains(after[1], "rtcp: invalid packet version") {
		t.Fatalf("hang-up summary: got %q", after[1])
	}

	// A new call after hang-up logs its own first warning again.
	if _, err := sender.WriteToUDP(stunProbe, rtcpConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(strings.Split(strings.TrimSpace(buf.String()), "\n")) == 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if lines := strings.Split(strings.TrimSpace(buf.String()), "\n"); len(lines) != 3 {
		t.Fatalf("next call: want 3rd line for first probe of next call, got %d:\n%s", len(lines), buf.String())
	}

	// Unrelated media warnings still pass through unchanged.
	media.DefaultLogger().Warn("other media warning")
	if !strings.Contains(buf.String(), "other media warning") {
		t.Fatalf("unrelated media warning was suppressed:\n%s", buf.String())
	}
}
