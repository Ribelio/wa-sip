package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/diago"
	"github.com/emiago/diago/media"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/types"
	meowcaller "github.com/purpshell/meowcaller"
	"github.com/rs/zerolog"
)

const (
	realm                  = "wa-sip"
	ringTimeout            = 45 * time.Second
	unreachableCancelGrace = time.Second
	phoneGap               = 2 * time.Second
)

func runServe(ctx context.Context, args []string) error {
	fs, storePath := newFlags("serve",
		"Bridge WhatsApp 1:1 voice calls to one SIP phone. The phone registers with -user and\nthe password from $WA_SIP_PASSWORD. Incoming WhatsApp calls ring it; dialing a phone\nnumber (digits, country code first) from it places a WhatsApp call. One call at a time.",
		"WA_SIP_PASSWORD=... wa-sip serve -store state/wa-sip.db -user goon")
	ip := fs.String("ip", "", "address to bind SIP and RTP on and advertise to the phone (default: the LAN address that routes to the internet)")
	port := fs.Int("port", 5060, "SIP port (UDP)")
	user := fs.String("user", "", "SIP username the phone registers with (required)")
	rtpPorts := fs.String("rtp-ports", "10000-10019", "UDP port range for call audio")
	fs.Parse(args)
	password := os.Getenv("WA_SIP_PASSWORD")
	if *user == "" || password == "" {
		return errors.New("serve needs -user and $WA_SIP_PASSWORD (see wa-sip serve -h)")
	}
	if *ip == "" {
		// The source address of a route to the internet; UDP "dial" sends nothing.
		c, err := net.Dial("udp4", "1.1.1.1:53")
		if err != nil {
			return fmt.Errorf("find the LAN address (pass -ip): %w", err)
		}
		*ip = c.LocalAddr().(*net.UDPAddr).IP.String()
		c.Close()
	}
	lo, hi, ok := strings.Cut(*rtpPorts, "-")
	media.RTPPortStart, _ = strconv.Atoi(lo)
	media.RTPPortEnd, _ = strconv.Atoi(hi)
	if !ok || media.RTPPortStart <= 0 || media.RTPPortEnd <= media.RTPPortStart {
		return fmt.Errorf("bad -rtp-ports %q, want LOW-HIGH", *rtpPorts)
	}

	media.SDPCodecPreferLocalOrder = 1 // answer with our order: G.722 whenever the phone offers it

	ua, err := sipgo.NewUA(sipgo.WithUserAgent("wa-sip"))
	if err != nil {
		return err
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		return err
	}
	diagoHandler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})
	rtcpLog := newRTCPMediaHandler(diagoHandler)
	media.SetDefaultLogger(slog.New(rtcpLog))

	g := &gateway{
		log:     zerolog.Ctx(ctx),
		auth:    diago.NewDigestServer(),
		creds:   diago.DigestAuth{Username: *user, Password: password, Realm: realm, Expire: 30 * time.Second},
		ip:      *ip,
		port:    *port,
		saved:   *storePath + ".contact",
		rtcpLog: rtcpLog,
	}
	// The last contact survives a restart: Linphone believes it is signed in for its
	// whole expiry and would not re-register until then.
	if b, err := os.ReadFile(g.saved); err == nil {
		var u sip.Uri
		if sip.ParseUri(strings.TrimSpace(string(b)), &u) == nil {
			g.contact = &u
			if fi, err := os.Stat(g.saved); err == nil {
				g.registeredAt = fi.ModTime().UTC().Truncate(time.Second)
			}
			g.log.Info().Str("contact", u.String()).Msg("phone restored from last run")
		}
	}
	srv.OnRegister(g.onRegister)
	g.dg = diago.NewDiago(ua,
		diago.WithServer(srv),
		diago.WithLogger(slog.New(diagoHandler)),
		diago.WithTransport(diago.Transport{Transport: "udp", BindHost: *ip, BindPort: *port}),
		diago.WithMediaConfig(diago.MediaConfig{Codecs: offeredCodecs}),
	)

	wa, mc, err := connect(ctx, *storePath, func(wa *whatsmeow.Client, offer meowcaller.IncomingOffer) bool {
		return g.allowOffer(offer, wa.Store.GetLID(), wa.Store.GetJID())
	})
	if err != nil {
		return err
	}
	defer wa.Disconnect()
	g.wa = wa
	g.mc = mc
	mc.OnIncomingCall(func(call *meowcaller.Call) { go g.fromWhatsApp(ctx, call) })

	statusLn, err := listenStatus(*storePath+".sock", g.state)
	if err != nil {
		return fmt.Errorf("status socket: %w", err)
	}
	defer statusLn.Close()

	g.log.Info().Str("sip", fmt.Sprintf("%s:%d", *ip, *port)).Str("user", *user).Str("status", *storePath+".sock").Msg("waiting for the phone to register and for calls")
	return g.dg.Serve(ctx, g.fromPhone)
}

type gateway struct {
	log   *zerolog.Logger
	wa    *whatsmeow.Client
	mc    *meowcaller.Client
	dg    *diago.Diago
	auth  *diago.DigestAuthServer
	creds diago.DigestAuth
	ip    string
	port  int

	mu           sync.Mutex
	contact      *sip.Uri          // where the phone said it can be reached
	registeredAt time.Time         // when contact was last registered (zero if none)
	saved        string            // file keeping contact across restarts
	call         *liveCall         // non-nil while a call is ringing or bridged
	rtcpLog      *rtcpMediaHandler // rate-limits diago's RTCP unmarshal errors per call
}

func (g *gateway) incomingFrom(number, name string) *sip.FromHeader {
	port := 0
	if g.port != 0 && g.port != 5060 {
		port = g.port
	}
	return &sip.FromHeader{
		DisplayName: quotedName(name),
		Address:     sip.Uri{User: number, Host: cmp.Or(g.ip, g.creds.Realm), Port: port},
		Params:      param("tag", sip.GenerateTagN(16)),
	}
}

// onRegister is the whole registrar: one account, one contact, kept in memory.
func (g *gateway) onRegister(req *sip.Request, tx sip.ServerTransaction) {
	if res, ok := g.authorize(req); !ok {
		tx.Respond(res)
		return
	}
	res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
	c := req.Contact()
	if c == nil { // a query: nothing to store
		tx.Respond(res)
		return
	}
	secs := 3600
	if v, ok := c.Params.Get("expires"); ok {
		secs, _ = strconv.Atoi(v)
	} else if h := req.GetHeader("Expires"); h != nil {
		secs, _ = strconv.Atoi(h.Value())
	}
	// The phone's own expiry is kept: capping it at 5 min made the gateway forget a
	// dozing Android Linphone between refreshes and reject calls.
	g.mu.Lock()
	if secs <= 0 {
		// Only the device that holds the slot may clear it: the tablet signing out
		// once wiped the phone's registration.
		cleared := g.contact != nil && g.contact.HostPort() == c.Address.HostPort()
		if cleared {
			g.contact = nil
			g.registeredAt = time.Time{}
			os.Remove(g.saved)
		}
		g.log.Info().Str("contact", c.Address.String()).Bool("cleared", cleared).Msg("phone unregistered")
	} else {
		addr := c.Address.Clone()
		g.contact = addr
		g.registeredAt = time.Now().UTC().Truncate(time.Second)
		if err := os.WriteFile(g.saved, []byte(addr.String()), 0o600); err != nil {
			g.log.Warn().Err(err).Msg("saving the phone contact failed")
		}
		g.log.Info().Str("contact", addr.String()).Int("expires_s", secs).Msg("phone registered")
		res.AppendHeader(&sip.ContactHeader{Address: *addr, Params: param("expires", strconv.Itoa(secs))})
	}
	g.mu.Unlock()
	tx.Respond(res)
}

// authorize checks req's digest credentials. diago forgets a nonce after creds.Expire
// and answers it with a bare 401, which Linphone reads as a wrong password and asks
// the user again; a fresh challenge marked stale lets it re-sign silently.
func (g *gateway) authorize(req *sip.Request) (*sip.Response, bool) {
	res, err := g.auth.AuthorizeRequest(req, g.creds)
	if errors.Is(err, diago.ErrDigestAuthNoChallenge) {
		req.RemoveHeader("Authorization")
		if res, err = g.auth.AuthorizeRequest(req, g.creds); err == nil {
			w := res.GetHeader("WWW-Authenticate")
			res.ReplaceHeader(sip.NewHeader("WWW-Authenticate", w.Value()+", stale=true"))
			g.log.Debug().Str("method", req.Method.String()).Msg("stale nonce, re-challenged")
		}
	}
	if err != nil {
		e := g.log.Warn().Err(err).Str("from", req.Source()).Str("method", req.Method.String()).Int("status", res.StatusCode)
		if h := req.GetHeader("Authorization"); h != nil {
			if c, perr := digest.ParseCredentials(h.Value()); perr == nil {
				e = e.Str("user", c.Username).Str("realm", c.Realm).Str("uri", c.URI).Str("alg", c.Algorithm).Str("qop", c.QOP).Int("nc", c.Nc)
			}
		}
		e.Msg("phone refused: auth")
	}
	return res, err == nil && res.StatusCode == sip.StatusOK
}

// phone is the last contact the phone registered, even past its expiry: a phone that
// missed a refresh is often still reachable, and the INVITE times out if it is not.
func (g *gateway) phone() *sip.Uri {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.contact == nil {
		return nil
	}
	return g.contact.Clone()
}

func (g *gateway) busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.call != nil
}

// allowOffer decides whether meowcaller should engage with an inbound offer.
// Refusing keeps this linked device passive (no preaccept, no reject), so
// group calls, calls started on another device, and calls while no phone is
// ready stay untouched for the rest of the account.
func (g *gateway) allowOffer(offer meowcaller.IncomingOffer, self ...types.JID) bool {
	l := g.log.With().Str("call", offer.CallID).Str("dir", "in").Logger()
	if offer.Group {
		l.Info().Msg("group call, ignoring")
		return false
	}
	if isOwnAccount(offerCreator(offer), self...) {
		l.Info().Msg("own-account call, ignoring")
		return false
	}
	if g.phone() == nil {
		l.Info().Msg("no phone registered, ignoring")
		return false
	}
	if g.busy() {
		l.Info().Msg("busy, ignoring")
		return false
	}
	return true
}

// startCall claims the single call slot; returns false if another call is already up.
func (g *gateway) startCall(dir, peer string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.call != nil {
		return false
	}
	g.call = &liveCall{Dir: dir, Peer: peer, Since: time.Now().UTC().Truncate(time.Second)}
	g.rtcpLog.reset()
	return true
}

func (g *gateway) endCall() {
	g.mu.Lock()
	g.call = nil
	g.mu.Unlock()
	g.rtcpLog.flush()
}

func (g *gateway) state() serveState {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := serveState{Running: true}
	if g.call != nil {
		c := *g.call
		st.CallLive = true
		st.Call = &c
	}
	if !g.registeredAt.IsZero() {
		t := g.registeredAt
		st.PhoneRegisteredAt = &t
	}
	return st
}

// fromWhatsApp rings the phone for an incoming WhatsApp call and bridges it on answer.
func (g *gateway) fromWhatsApp(ctx context.Context, call *meowcaller.Call) {
	l := g.log.With().Str("call", call.ID()).Str("dir", "in").Logger()
	contact := g.phone()
	if contact == nil {
		l.Info().Msg("no phone registered, ignoring")
		return
	}
	number, name := g.callerID(ctx, call.Peer())
	if !g.startCall("in", number) {
		l.Info().Msg("busy, ignoring")
		return
	}
	defer g.endCall()

	callCtx, hangup := context.WithCancel(ctx)
	defer hangup()
	call.OnEnd(func(reason string) { l.Info().Str("reason", reason).Msg("whatsapp side ended"); hangup() })
	if callCtx.Err() != nil || call.State() == meowcaller.CallPhaseEnded {
		return
	}

	l = l.With().Str("from", number).Logger()
	l.Info().Str("name", name).Msg("incoming call, ringing the phone")
	d, med, err := g.invitePhone(callCtx, *contact, number, name, ringTimeout)
	if err != nil {
		// Only an explicit decline from the SIP phone rejects on WhatsApp: a bare
		// <reject> dismisses every other device on the account, so timeouts, busy
		// replies, unreachable tunnels, and already-ended calls stay unrejected.
		if callCtx.Err() == nil && inviteDeclined(err) {
			l.Info().Err(err).Msg("phone declined, rejecting")
			_ = call.Reject()
		} else if callCtx.Err() == nil {
			l.Info().Err(err).Msg("phone did not answer, leaving call open")
		}
		return
	}
	defer d.Close()
	if err := call.Answer(); err != nil {
		l.Error().Err(err).Msg("answer failed")
		_ = d.Hangup(context.Background())
		return
	}
	l.Info().Msg("answered on the phone, bridging")
	g.bridge(callCtx, l, call, med)
	select {
	case <-callCtx.Done():
		if err := d.Hangup(context.Background()); err != nil {
			l.Warn().Err(err).Msg("hanging up the phone failed; it may answer the next call busy")
		}
	case <-d.Context().Done():
		l.Info().Msg("phone hung up")
		_ = call.Hangup()
	}
}

// invitePhone rings contact until it answers, declines, times out, or callCtx ends.
// If callCtx or timeout fires before the phone has sent any SIP response, it waits
// until at least unreachableCancelGrace has elapsed since the INVITE was sent (so an
// in-flight 180 Ringing still gets a SIP CANCEL), then force-cancels so sipgo does
// not hold the call slot for the 32 s Timer_B wait.
func (g *gateway) invitePhone(callCtx context.Context, contact sip.Uri, number, name string, timeout time.Duration) (*diago.DialogClientSession, *diago.DialogMedia, error) {
	ringCtx, cancelRing := context.WithCancelCause(context.Background())
	defer cancelRing(nil)

	sentAt := time.Now()
	var mu sync.Mutex
	var gotSIPResponse bool
	var pendingCause error
	var graceTimer *time.Timer
	defer func() {
		mu.Lock()
		if graceTimer != nil {
			graceTimer.Stop()
		}
		mu.Unlock()
	}()

	stopRing := func(cause error) {
		mu.Lock()
		if gotSIPResponse {
			mu.Unlock()
			cancelRing(cause)
			return
		}
		if pendingCause != nil {
			mu.Unlock()
			return
		}
		pendingCause = cause
		rem := unreachableCancelGrace - time.Since(sentAt)
		if rem <= 0 {
			mu.Unlock()
			cancelRing(sipgo.WaitAnswerForceCancelErr)
			return
		}
		graceTimer = time.AfterFunc(rem, func() {
			mu.Lock()
			got := gotSIPResponse
			mu.Unlock()
			if !got {
				cancelRing(sipgo.WaitAnswerForceCancelErr)
			}
		})
		mu.Unlock()
	}

	stopOnCallEnd := context.AfterFunc(callCtx, func() { stopRing(context.Cause(callCtx)) })
	defer stopOnCallEnd()
	ringTimer := time.AfterFunc(timeout, func() { stopRing(context.DeadlineExceeded) })
	defer ringTimer.Stop()

	return g.dg.Invite(ringCtx, contact, diago.InviteOptions{
		Headers: []sip.Header{g.incomingFrom(number, name)},
		OnResponse: func(*sip.Response) error {
			mu.Lock()
			gotSIPResponse = true
			cause := pendingCause
			if graceTimer != nil {
				graceTimer.Stop()
				graceTimer = nil
			}
			mu.Unlock()
			if cause != nil {
				cancelRing(cause)
			}
			return nil
		},
	})
}

func inviteDeclined(err error) bool {
	var ptr *sipgo.ErrDialogResponse
	if errors.As(err, &ptr) && ptr != nil && ptr.Res != nil {
		return ptr.Res.StatusCode == sip.StatusGlobalDecline
	}
	var val sipgo.ErrDialogResponse
	if errors.As(err, &val) && val.Res != nil {
		return val.Res.StatusCode == sip.StatusGlobalDecline
	}
	return false
}

// fromPhone places a WhatsApp call to the number the phone dialed.
func (g *gateway) fromPhone(in *diago.DialogServerSession) {
	if res, ok := g.authorize(in.InviteRequest); !ok {
		_ = in.WriteResponse(res) // a 401 challenge: the phone retries with credentials
		return
	}
	l := g.log.With().Str("dir", "out").Logger()
	number := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.TrimPrefix(in.ToUser(), "00"))
	if number == "" {
		_ = in.Respond(sip.StatusNotFound, "Dial a phone number", nil)
		return
	}
	if !g.startCall("out", "+"+number) {
		_ = in.Respond(sip.StatusBusyHere, "Busy Here", nil)
		return
	}
	defer g.endCall()
	l = l.With().Str("to", number).Logger()
	_ = in.Trying()

	ctx, hangup := context.WithCancel(in.Context())
	defer hangup()
	call, err := g.mc.Call(ctx, number)
	if err != nil {
		l.Info().Err(err).Msg("whatsapp call failed")
		_ = in.Respond(sip.StatusTemporarilyUnavailable, "WhatsApp call failed", nil)
		return
	}
	l = l.With().Str("call", call.ID()).Logger()
	// Answer the phone on the peer's accept, not on its first audio: an accepted call
	// whose audio is late or lost must not leave the phone in ringback.
	// OnPeerAccept fires once.
	accepted := make(chan struct{})
	call.OnPeerAccept(func() { close(accepted) })
	call.OnEnd(func(reason string) { l.Info().Str("reason", reason).Msg("whatsapp side ended"); hangup() })
	_ = in.Ringing()
	l.Info().Msg("calling on whatsapp")

	select {
	case <-accepted:
	case <-ctx.Done():
		_ = call.Hangup() // phone gave up, or the peer declined
		_ = in.Respond(sip.StatusBusyHere, "Not answered", nil)
		return
	}
	med, err := in.Answer(diago.AnswerOptions{})
	if err != nil {
		l.Error().Err(err).Msg("answering the phone failed")
		_ = call.Hangup()
		return
	}
	l.Info().Msg("answered on whatsapp, bridging")
	g.bridge(ctx, l, call, med)
	<-ctx.Done() // in.Context ends on BYE from the phone; hangup() on WhatsApp's end
	_ = call.Hangup()
	if err := in.Hangup(context.Background()); err != nil && in.Context().Err() == nil {
		l.Warn().Err(err).Msg("hanging up the phone failed; it may answer the next call busy")
	}
}

// bridge moves audio both ways until ctx ends: WhatsApp's 60 ms frames are cut into
// three 20 ms SIP packets, and SIP packets are regrouped into 60 ms frames.
func (g *gateway) bridge(ctx context.Context, l zerolog.Logger, call *meowcaller.Call, med *diago.DialogMedia) {
	codec := media.CodecAudioFromSession(med.MediaSession())
	l.Info().Str("codec", codec.Name).Msg("sip audio")
	enc, err := newSIPCodec(codec)
	dec, _ := newSIPCodec(codec)
	var w io.Writer
	if err == nil {
		w, err = med.AudioWriter()
	}
	if err != nil {
		l.Error().Err(err).Msg("phone-bound audio unavailable")
	} else {
		// diago's writer blocks 20 ms per packet to pace RTP, so it must not run on
		// meowcaller's delivery goroutine: frames are handed over a short queue and a
		// writer goroutine sends steady 20 ms packets, silence when the queue is empty.
		toPhone := newFrameQueue(0)
		call.Receive(toPhone)
		go func() {
			silence := make([]float32, meowcaller.FrameSamples)
			for ctx.Err() == nil {
				pcm, _ := toPhone.ReadFrame()
				if pcm == nil {
					pcm = silence
				}
				for i := 0; i+packetSamples <= len(pcm); i += packetSamples {
					if _, err := w.Write(enc.encode(pcm[i : i+packetSamples])); err != nil {
						return // media closed with the call
					}
				}
			}
		}()
	}

	r, err := med.AudioReader()
	if err == nil && dec == nil {
		err = fmt.Errorf("unsupported codec %s", codec.Name)
	}
	if err != nil {
		l.Error().Err(err).Msg("whatsapp-bound audio unavailable")
		return
	}
	toWhatsApp := newFrameQueue(0)
	call.Play(toWhatsApp)
	go func() {
		var acc []float32
		buf := make([]byte, media.RTPBufSize)
		last := time.Now()
		for ctx.Err() == nil {
			n, err := r.Read(buf)
			// The phone sends a packet every 20 ms, so a gap means its network dropped.
			if gap := time.Since(last); gap > phoneGap {
				l.Warn().Dur("gap", gap).Bool("call_ended", err != nil).Msg("no audio from the phone")
			}
			last = time.Now()
			if err != nil {
				return // media closed with the call
			}
			acc = append(acc, dec.decode(buf[:n])...)
			for len(acc) >= meowcaller.FrameSamples {
				toWhatsApp.WriteFrame(acc[:meowcaller.FrameSamples])
				acc = acc[meowcaller.FrameSamples:]
			}
		}
	}()
}

// callerID turns the caller's LID into a +E.164 number and a display name, best effort.
func (g *gateway) callerID(ctx context.Context, peer types.JID) (number, name string) {
	jid := peer.ToNonAD()
	if jid.Server == types.HiddenUserServer {
		if pn, err := g.wa.Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pn.IsEmpty() {
			jid = pn
		}
	}
	number = jid.User
	if jid.Server == types.DefaultUserServer {
		number = "+" + number // E.164, so the phone matches it to its contacts
	}
	if c, err := g.wa.Store.Contacts.GetContact(ctx, jid); err == nil {
		name = cmp.Or(c.FullName, c.PushName, c.BusinessName)
	}
	return number, name // empty name lets the phone show its own contact name
}

// quotedName makes a WhatsApp name safe inside the From header's quoted-string:
// sipgo writes DisplayName between quotes as is, so a " in the name ended the string
// early and Linphone answered 400. The name is remote-controlled, so
// control characters are dropped rather than escaped (CR/LF would end the header).
func quotedName(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s))
}

func param(k, v string) sip.HeaderParams {
	p := sip.NewParams()
	p.Add(k, v)
	return p
}

// diago/media/rtp_session.go logs this at ERROR for every unparsable datagram on
// the RTCP port. Linphone (mediastreamer2) sends dummy STUN Binding Requests every
// 500 ms on the RTCP port until it receives RTCP, which have version 0 instead of 2
// and fail pion/rtcp with "rtcp: invalid packet version".
const rtcpUnmarshalErrMsg = "RTCP Unmarshal error. Continue listen"

type rtcpMediaHandler struct {
	next  slog.Handler
	state *rtcpErrState
}

type rtcpErrState struct {
	mu       sync.Mutex
	count    int
	firstErr string
}

func newRTCPMediaHandler(next slog.Handler) *rtcpMediaHandler {
	return &rtcpMediaHandler{next: next, state: &rtcpErrState{}}
}

func (h *rtcpMediaHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *rtcpMediaHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message != rtcpUnmarshalErrMsg {
		return h.next.Handle(ctx, r)
	}
	reason := rtcpErrorReason(r)
	h.state.mu.Lock()
	h.state.count++
	n := h.state.count
	if n == 1 {
		h.state.firstErr = reason
	}
	h.state.mu.Unlock()
	if n > 1 {
		return nil
	}
	warn := slog.NewRecord(r.Time, slog.LevelWarn, "ignoring unparsable RTCP packets for this call", r.PC)
	if reason != "" {
		warn.AddAttrs(slog.String("error", reason))
	}
	return h.next.Handle(ctx, warn)
}

func (h *rtcpMediaHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &rtcpMediaHandler{next: h.next.WithAttrs(attrs), state: h.state}
}

func (h *rtcpMediaHandler) WithGroup(name string) slog.Handler {
	return &rtcpMediaHandler{next: h.next.WithGroup(name), state: h.state}
}

func (h *rtcpMediaHandler) reset() {
	if h == nil {
		return
	}
	h.state.mu.Lock()
	h.state.count = 0
	h.state.firstErr = ""
	h.state.mu.Unlock()
}

func (h *rtcpMediaHandler) flush() {
	if h == nil {
		return
	}
	h.state.mu.Lock()
	n := h.state.count
	firstErr := h.state.firstErr
	h.state.count = 0
	h.state.firstErr = ""
	h.state.mu.Unlock()
	if n == 0 {
		return
	}
	rec := slog.NewRecord(time.Now(), slog.LevelWarn, "unparsable RTCP packets ignored during call", 0)
	rec.AddAttrs(slog.Int("count", n))
	if firstErr != "" {
		rec.AddAttrs(slog.String("error", firstErr))
	}
	_ = h.next.Handle(context.Background(), rec)
}

// rtcpErrorReason drops diago's generic "rtcp: failed to unmarshal" wrapper line
// from errors.Join so the log carries the underlying parse error.
func rtcpErrorReason(r slog.Record) string {
	var raw string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			raw = a.Value.String()
			return false
		}
		return true
	})
	var parts []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "rtcp: failed to unmarshal" {
			continue
		}
		parts = append(parts, line)
	}
	if len(parts) == 0 {
		return strings.TrimSpace(raw)
	}
	return strings.Join(parts, "; ")
}
