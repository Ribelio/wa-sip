package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtcp"
	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	waLog "github.com/polymorfa/hypermeow/util/log"
	meowcaller "github.com/purpshell/meowcaller"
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

func TestAllowOfferGatesGroupOwnNoPhoneAndBusy(t *testing.T) {
	log := zerolog.Nop()
	selfLID := types.JID{User: "111111111111111", Server: types.HiddenUserServer, Device: 2}
	selfPN := types.JID{User: "15555550100", Server: types.DefaultUserServer, Device: 2}
	peerLID := types.JID{User: "222222222222222", Server: types.HiddenUserServer}
	registered := &sip.Uri{User: "phone", Host: "192.0.2.2", Port: 5060}

	direct := meowcaller.IncomingOffer{CallID: "C1", From: peerLID, Creator: peerLID}

	// No phone registered: stay passive.
	g := &gateway{log: &log}
	if g.allowOffer(direct, selfLID, selfPN) {
		t.Fatal("allowed offer with no phone registered")
	}

	g.contact = registered

	// Normal incoming 1:1 call (audio or video) is allowed when idle.
	if !g.allowOffer(direct, selfLID, selfPN) {
		t.Fatal("refused normal 1:1 audio offer")
	}
	video := direct
	video.Video = true
	if !g.allowOffer(video, selfLID, selfPN) {
		t.Fatal("refused normal 1:1 video offer")
	}

	// Group call (incoming or device-switching) must be ignored.
	group := direct
	group.Group = true
	if g.allowOffer(group, selfLID, selfPN) {
		t.Fatal("allowed group call offer")
	}

	// Own-account call from a sibling device (:1 vs :2) must be ignored even if not a group call.
	ownDevice := selfLID
	ownDevice.Device = 1
	ownOffer := meowcaller.IncomingOffer{CallID: "C2", From: ownDevice, Creator: ownDevice}
	if g.allowOffer(ownOffer, selfLID, selfPN) {
		t.Fatal("allowed own-account LID offer")
	}
	ownPNOffer := meowcaller.IncomingOffer{CallID: "C3", From: types.JID{User: selfPN.User, Server: types.DefaultUserServer}}
	if g.allowOffer(ownPNOffer, selfLID, selfPN) {
		t.Fatal("allowed own-account PN offer (Creator empty, From fallback)")
	}

	// Busy on another call: stay passive.
	if !g.startCall("in", "+15555550123") {
		t.Fatal("startCall failed on idle gateway")
	}
	if g.allowOffer(direct, selfLID, selfPN) {
		t.Fatal("allowed offer while busy")
	}
	g.endCall()
	if !g.allowOffer(direct, selfLID, selfPN) {
		t.Fatal("refused offer after endCall")
	}
}

func TestInviteDeclinedOnlyOn603(t *testing.T) {
	mkRes := func(code int, reason string) *sip.Response {
		return sip.NewResponse(code, reason)
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"603 ptr", &sipgo.ErrDialogResponse{Res: mkRes(sip.StatusGlobalDecline, "Decline")}, true},
		{"603 val", sipgo.ErrDialogResponse{Res: mkRes(sip.StatusGlobalDecline, "Decline")}, true},
		{"603 joined", errors.Join(&sipgo.ErrDialogResponse{Res: mkRes(sip.StatusGlobalDecline, "Decline")}, nil), true},
		{"486 busy", &sipgo.ErrDialogResponse{Res: mkRes(sip.StatusBusyHere, "Busy Here")}, false},
		{"400 bad request", &sipgo.ErrDialogResponse{Res: mkRes(sip.StatusBadRequest, "Bad Request")}, false},
		{"480 unavailable", &sipgo.ErrDialogResponse{Res: mkRes(sip.StatusTemporarilyUnavailable, "Unavailable")}, false},
		{"500 server error", &sipgo.ErrDialogResponse{Res: mkRes(sip.StatusInternalServerError, "Error")}, false},
		{"context canceled", context.Canceled, false},
		{"deadline exceeded", context.DeadlineExceeded, false},
		{"timer B timeout", errors.New("transaction terminated\nTimer_B timed out. transaction timeout"), false},
	}
	for _, tc := range cases {
		if got := inviteDeclined(tc.err); got != tc.want {
			t.Errorf("%s: inviteDeclined(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

func newTestDiagoGateway(t *testing.T) (*gateway, int) {
	t.Helper()
	// Find an ephemeral UDP port on 127.0.0.1 for our test gateway.
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	ua, err := sipgo.NewUA(sipgo.WithUserAgent("wa-sip-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ua.Close() })
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		t.Fatal(err)
	}
	dg := diago.NewDiago(ua,
		diago.WithServer(srv),
		diago.WithLogger(slog.New(slog.DiscardHandler)),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: port}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: offeredCodecs}),
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = dg.Serve(ctx, func(*diago.DialogServerSession) {})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	// Wait briefly for the UDP transport listener to start.
	time.Sleep(30 * time.Millisecond)

	log := zerolog.Nop()
	return &gateway{log: &log, dg: dg, ip: "127.0.0.1", port: port, creds: diago.DigestAuth{Realm: realm}}, port
}

// When the phone is unreachable (no SIP response arrives, e.g. WireGuard off),
// ending the WhatsApp call must release invitePhone immediately instead of
// blocking for the 32 s RFC 3261 Timer_B transaction timeout.
func TestInvitePhoneUnreachableCancelsFast(t *testing.T) {
	// Hold a silent UDP socket that drops everything (simulates an offline tunnel).
	blackhole, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer blackhole.Close()
	bhPort := blackhole.LocalAddr().(*net.UDPAddr).Port

	g, _ := newTestDiagoGateway(t)
	callCtx, cancelCall := context.WithCancel(context.Background())
	time.AfterFunc(120*time.Millisecond, cancelCall)

	start := time.Now()
	_, _, err = g.invitePhone(callCtx, sip.Uri{User: "phone", Host: "127.0.0.1", Port: bhPort}, "+15555550123", "Alice", 10*time.Second)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("invitePhone succeeded against a silent socket")
	}
	if inviteDeclined(err) {
		t.Fatalf("unreachable cancel was treated as a decline: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("invitePhone took %v after callCtx ended; want fast cancel, not Timer_B", elapsed)
	}
}

// Verify invitePhone distinguishes an explicit 603 Decline (reject on WhatsApp)
// from 486 Busy Here (leave WhatsApp call open) over real SIP UDP signaling.
func TestInvitePhoneDistinguishes603From486(t *testing.T) {
	g, _ := newTestDiagoGateway(t)
	for _, tc := range []struct {
		code    int
		reason  string
		decline bool
	}{
		{sip.StatusGlobalDecline, "Decline", true},
		{sip.StatusBusyHere, "Busy Here", false},
	} {
		t.Run(fmt.Sprintf("%d", tc.code), func(t *testing.T) {
			uasUA, err := sipgo.NewUA(sipgo.WithUserAgent("phone-test"))
			if err != nil {
				t.Fatal(err)
			}
			defer uasUA.Close()
			uasSrv, err := sipgo.NewServer(uasUA)
			if err != nil {
				t.Fatal(err)
			}
			uasSrv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
				_ = tx.Respond(sip.NewResponseFromRequest(req, tc.code, tc.reason, nil))
			})
			probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			uasPort := probe.LocalAddr().(*net.UDPAddr).Port
			probe.Close()
			uasCtx, stopUAS := context.WithCancel(context.Background())
			defer stopUAS()
			go func() { _ = uasSrv.ListenAndServe(uasCtx, "udp", fmt.Sprintf("127.0.0.1:%d", uasPort)) }()
			time.Sleep(30 * time.Millisecond)

			_, _, err = g.invitePhone(context.Background(), sip.Uri{User: "phone", Host: "127.0.0.1", Port: uasPort}, "+15555550123", "Alice", 5*time.Second)
			if err == nil {
				t.Fatalf("expected SIP %d error, got nil", tc.code)
			}
			if got := inviteDeclined(err); got != tc.decline {
				t.Fatalf("SIP %d: inviteDeclined(%v) = %v, want %v", tc.code, err, got, tc.decline)
			}
		})
	}
}

// When the phone IS reachable and already sent 180 Ringing, ending the WhatsApp
// call must still send a real SIP CANCEL so the phone stops ringing.
func TestInvitePhoneReachableSendsCancel(t *testing.T) {
	g, _ := newTestDiagoGateway(t)

	uasUA, err := sipgo.NewUA(sipgo.WithUserAgent("phone-test"))
	if err != nil {
		t.Fatal(err)
	}
	defer uasUA.Close()
	uasSrv, err := sipgo.NewServer(uasUA)
	if err != nil {
		t.Fatal(err)
	}

	ringing := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)

	uasSrv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		tx.OnCancel(func(*sip.Request) {
			select {
			case canceled <- struct{}{}:
			default:
			}
		})
		_ = tx.Respond(sip.NewResponseFromRequest(req, sip.StatusRinging, "Ringing", nil))
		select {
		case ringing <- struct{}{}:
		default:
		}
		<-tx.Done()
	})

	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	uasPort := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	uasCtx, stopUAS := context.WithCancel(context.Background())
	defer stopUAS()
	go func() { _ = uasSrv.ListenAndServe(uasCtx, "udp", fmt.Sprintf("127.0.0.1:%d", uasPort)) }()
	time.Sleep(30 * time.Millisecond)

	callCtx, cancelCall := context.WithCancel(context.Background())
	go func() {
		<-ringing
		cancelCall()
	}()

	_, _, err = g.invitePhone(callCtx, sip.Uri{User: "phone", Host: "127.0.0.1", Port: uasPort}, "+15555550123", "Alice", 5*time.Second)
	if err == nil {
		t.Fatal("expected invitePhone to fail after cancel, got nil")
	}
	if inviteDeclined(err) {
		t.Fatalf("canceled ringing call treated as decline: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("phone never received SIP CANCEL after 180 Ringing")
	}
}

// Verify the pinned hypermeow SQLite schema migrates under modernc.org/sqlite
// and meowcaller's raw call adapter hook still installs on the client.
func TestHypermeowStoreAndCallHook(t *testing.T) {
	dsn := "file:" + t.TempDir() + "/store.db?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	container, err := sqlstore.New(context.Background(), "sqlite", dsn, waLog.Noop)
	if err != nil {
		t.Fatalf("sqlstore.New: %v", err)
	}
	defer container.Close()
	device, err := container.GetFirstDevice(context.Background())
	if err != nil {
		t.Fatalf("GetFirstDevice: %v", err)
	}
	wa := whatsmeow.NewClient(device, waLog.Noop)
	if err := meowcaller.NewClient(wa).HookError(); err != nil {
		t.Fatalf("meowcaller hook failed on this hypermeow: %v", err)
	}
}
