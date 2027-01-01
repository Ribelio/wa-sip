// wa-sip bridges one WhatsApp account's 1:1 voice calls to SIP.
// Stage 1 (this file): pair the linked device and run an echo test on real calls.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	whatsmeow "github.com/polymorfa/hypermeow"
	"github.com/polymorfa/hypermeow/proto/waCompanionReg"
	"github.com/polymorfa/hypermeow/store"
	"github.com/polymorfa/hypermeow/store/sqlstore"
	"github.com/polymorfa/hypermeow/types"
	"github.com/polymorfa/hypermeow/types/events"
	waLog "github.com/polymorfa/hypermeow/util/log"
	meowcaller "github.com/purpshell/meowcaller"
	"github.com/rs/zerolog"
	"github.com/skip2/go-qrcode"
	"google.golang.org/protobuf/proto"

	_ "modernc.org/sqlite"
)

const usage = `wa-sip bridges WhatsApp 1:1 voice calls to SIP.

Usage:
  wa-sip pair [-store FILE]   link this gateway as a WhatsApp device (prints a QR)
  wa-sip echo [-store FILE]   answer incoming calls and play the caller's voice back
  wa-sip serve [flags]        bridge calls to one registered SIP phone
  wa-sip status [flags]       report whether serve is running and a call is live

Run "wa-sip <command> -h" for a command's flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.TimeOnly}).With().Timestamp().Logger()
	ctx = log.WithContext(ctx)

	var err error
	switch os.Args[1] {
	case "pair":
		err = runPair(ctx, os.Args[2:])
	case "echo":
		err = runEcho(ctx, os.Args[2:])
	case "serve":
		err = runServe(ctx, os.Args[2:])
	case "status":
		os.Exit(runStatus(os.Args[2:]))
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "wa-sip: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "wa-sip:", err)
		os.Exit(1)
	}
}

var verbose bool

func storeFlags(name, about, example string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	storePath := fs.String("store", "wa-sip.db", "SQLite file holding the WhatsApp device session")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "%s\n\nUsage: wa-sip %s [flags]\n\nFlags:\n", about, name)
		fs.PrintDefaults()
		fmt.Fprintf(fs.Output(), "\nExample:\n  %s\n", example)
	}
	return fs, storePath
}

func newFlags(name, about, example string) (*flag.FlagSet, *string) {
	fs, storePath := storeFlags(name, about, example)
	fs.BoolVar(&verbose, "v", false, "log WhatsApp protocol debug output and the per-packet audio trace (TRC, ~16,000 lines a minute in a call)")
	return fs, storePath
}

// setLogLevel keeps the per-packet audio trace (TRC, from meowcaller and the
// bridge) out of the log unless -v: one call wrote ~16,000 TRC lines a minute
// into a journal goonzo shares with every other service.
func setLogLevel(verbose bool) {
	if verbose {
		zerolog.SetGlobalLevel(zerolog.TraceLevel)
		return
	}
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
}

func runPair(ctx context.Context, args []string) error {
	fs, storePath := newFlags("pair",
		"Link this gateway as a device of your WhatsApp account. Prints a QR code to scan\nin WhatsApp > Linked devices. Does nothing if the store is already paired.",
		"wa-sip pair -store state/wa-sip.db")
	fs.Parse(args)

	wa, err := openClient(ctx, *storePath)
	if err != nil {
		return err
	}
	defer wa.Disconnect()
	if wa.Store.ID != nil {
		fmt.Println("already paired as", wa.Store.ID.String())
		return nil
	}
	qr, _ := wa.GetQRChannel(ctx)
	if err := wa.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	for evt := range qr {
		switch evt.Event {
		case "code":
			q, err := qrcode.New(evt.Code, qrcode.Low)
			if err != nil {
				return err
			}
			fmt.Println(q.ToSmallString(false))
			fmt.Printf("scan in WhatsApp > Linked devices (valid %ds)\n", int(evt.Timeout.Seconds()))
		case "success":
		default:
			return fmt.Errorf("pairing failed: %s", evt.Event)
		}
	}
	if err := waitUntilReady(ctx, wa, time.Minute); err != nil {
		return err
	}
	fmt.Println("paired as", wa.Store.ID.String())
	return nil
}

func runEcho(ctx context.Context, args []string) error {
	fs, storePath := newFlags("echo",
		"Answer every incoming 1:1 call and play the caller's voice back about one second\nlater. Hearing yourself proves audio flows both ways. One call at a time; others are rejected.",
		"wa-sip echo -store state/wa-sip.db")
	fs.Parse(args)
	log := zerolog.Ctx(ctx)

	wa, mc, err := connect(ctx, *storePath, func(wa *whatsmeow.Client, offer meowcaller.IncomingOffer) bool {
		if offer.Group {
			log.Info().Str("call", offer.CallID).Msg("group call, ignoring")
			return false
		}
		if isOwnAccount(offerCreator(offer), wa.Store.GetLID(), wa.Store.GetJID()) {
			log.Info().Str("call", offer.CallID).Msg("own-account call, ignoring")
			return false
		}
		return true
	})
	if err != nil {
		return err
	}
	defer wa.Disconnect()

	busy := make(chan struct{}, 1)
	mc.OnIncomingCall(func(call *meowcaller.Call) {
		l := log.With().Str("call", call.ID()).Str("peer", call.Peer().String()).Logger()
		l.Info().Msg("incoming call; answering")
		select {
		case busy <- struct{}{}:
		default:
			l.Info().Msg("busy, rejecting")
			_ = call.Reject()
			return
		}
		call.OnReady(func() { l.Info().Msg("media flowing; speak and listen for the echo") })
		call.OnEnd(func(reason string) {
			l.Info().Str("reason", reason).Msg("call ended")
			<-busy
		})
		e := newFrameQueue(echoDelayFrames)
		call.Receive(e)
		call.Play(e)
		if err := call.Answer(); err != nil {
			l.Error().Err(err).Msg("answer failed")
			<-busy
		}
	})
	log.Info().Msg("waiting for calls; Ctrl+C to stop")
	<-ctx.Done()
	return ctx.Err()
}

func openClient(ctx context.Context, storePath string) (*whatsmeow.Client, error) {
	// Read at pairing time: the linked-device list shows "Google Chrome (Mac OS)".
	store.DeviceProps.Os = proto.String("Mac OS")
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	refreshWAVersion(ctx)

	setLogLevel(verbose)
	level := zerolog.InfoLevel
	if verbose {
		level = zerolog.DebugLevel
	}
	waLogger := waLog.Zerolog(zerolog.Ctx(ctx).Level(level))
	dsn := "file:" + storePath + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	container, err := sqlstore.New(ctx, "sqlite", dsn, waLogger.Sub("db"))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("load device: %w", err)
	}
	return whatsmeow.NewClient(device, waLogger.Sub("wa")), nil
}

// connect logs in an already-paired store and announces presence, without which the
// server does not deliver call signaling. meowcaller must hook the client before it
// connects, so the call client is built here.
func connect(ctx context.Context, storePath string, gate func(*whatsmeow.Client, meowcaller.IncomingOffer) bool) (*whatsmeow.Client, *meowcaller.Client, error) {
	wa, err := openClient(ctx, storePath)
	if err != nil {
		return nil, nil, err
	}
	if wa.Store.ID == nil {
		return nil, nil, fmt.Errorf("%s is not paired; run: wa-sip pair -store %s", storePath, storePath)
	}
	// Offers from a LID carry the caller's phone number (caller_pn). Store the pair so
	// caller ID works for contacts the device has never synced; registered before
	// meowcaller so the mapping is there when it hands us the call.
	wa.AddEventHandler(func(evt any) {
		switch o := evt.(type) {
		case *events.CallOffer:
			wa.StoreLIDPNMapping(ctx, o.CallCreator.ToNonAD(), o.CallCreatorAlt.ToNonAD())
		case *events.ClientOutdated:
			// whatsmeow stops reconnecting after a 405; WhatsApp Web bumps its revision often.
			if reconnecting.CompareAndSwap(false, true) {
				go func() { defer reconnecting.Store(false); reconnectOutdated(ctx, wa) }()
			}
		}
	})
	opts := []meowcaller.Option{meowcaller.WithLogger(*zerolog.Ctx(ctx))}
	if gate != nil {
		opts = append(opts, meowcaller.WithOfferGate(func(offer meowcaller.IncomingOffer) bool {
			return gate(wa, offer)
		}))
	}
	mc := meowcaller.NewClient(wa, opts...)
	if err := wa.Connect(); err != nil {
		return nil, nil, fmt.Errorf("connect: %w", err)
	}
	if err := waitUntilReady(ctx, wa, time.Minute); err != nil {
		wa.Disconnect()
		return nil, nil, err
	}
	if wa.Store.PushName == "" {
		wa.Store.PushName = "wa-sip" // presence needs a push name
	}
	if err := wa.SendPresence(ctx, types.PresenceAvailable); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("send presence failed; calls may not arrive")
	}
	return wa, mc, nil
}

// refreshWAVersion sends WhatsApp Web's current revision instead of the one
// compiled into whatsmeow, which the server rejects with 405 once it ages out.
func refreshWAVersion(ctx context.Context) bool {
	v, err := whatsmeow.GetLatestVersion(ctx, nil)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("fetching the WhatsApp Web version failed; using the built-in one")
		return false
	}
	store.SetWAVersion(*v)
	zerolog.Ctx(ctx).Info().Str("version", v.String()).Msg("whatsapp web version")
	return true
}

// reconnecting keeps a failed retry's own 405 from starting a second loop.
var reconnecting atomic.Bool

func reconnectOutdated(ctx context.Context, wa *whatsmeow.Client) {
	l := zerolog.Ctx(ctx)
	l.Error().Msg("whatsapp says the client is outdated; refreshing the version and reconnecting")
	for delay := time.Minute; ctx.Err() == nil; delay = min(2*delay, time.Hour) {
		if refreshWAVersion(ctx) {
			wa.Disconnect()
			if err := wa.Connect(); err == nil && waitUntilReady(ctx, wa, time.Minute) == nil {
				if err := wa.SendPresence(ctx, types.PresenceAvailable); err != nil {
					l.Warn().Err(err).Msg("send presence failed; calls may not arrive")
				}
				l.Info().Msg("reconnected to whatsapp")
				return
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func offerCreator(offer meowcaller.IncomingOffer) types.JID {
	if !offer.Creator.IsEmpty() {
		return offer.Creator
	}
	return offer.From
}

func isOwnAccount(jid types.JID, self ...types.JID) bool {
	target := jid.ToNonAD()
	if target.IsEmpty() {
		return false
	}
	for _, s := range self {
		if s = s.ToNonAD(); !s.IsEmpty() && s == target {
			return true
		}
	}
	return false
}

// waitUntilReady waits for events.Connected, which survives the expected disconnect
// whatsmeow does right after pairing (WaitForConnection would bail on it).
func waitUntilReady(ctx context.Context, wa *whatsmeow.Client, timeout time.Duration) error {
	ready := make(chan struct{}, 1)
	id := wa.AddEventHandler(func(evt any) {
		if _, ok := evt.(*events.Connected); ok {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	})
	defer wa.RemoveEventHandler(id)
	deadline := time.After(timeout)
	for !(wa.IsConnected() && wa.IsLoggedIn()) {
		select {
		case <-ready:
		case <-deadline:
			return errors.New("timed out waiting for the WhatsApp connection")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
