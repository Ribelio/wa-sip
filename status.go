package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

// serveState is what serve answers on its status socket: one JSON object per
// connection, written as soon as the client connects.
type serveState struct {
	Running           bool       `json:"running"`
	CallLive          bool       `json:"call_live"`
	Call              *liveCall  `json:"call"`
	PhoneRegisteredAt *time.Time `json:"phone_registered_at"`
	Reason            string     `json:"reason,omitempty"` // why serve is not reachable
}

type liveCall struct {
	Dir   string    `json:"dir"` // "in" from WhatsApp, "out" from the phone
	Peer  string    `json:"peer"`
	Since time.Time `json:"since"`
}

const statusTimeout = 2 * time.Second

func runStatus(args []string) int {
	fs, storePath := storeFlags("status",
		"Ask the running serve for its state, through the socket next to its store.\nExit 0: running, no call live. 1: a call is live. 2: serve not reachable.",
		"wa-sip status -store state/wa-sip.db --json")
	asJSON := fs.Bool("json", false, "print the state as JSON")
	fs.Parse(args)
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "wa-sip status: unexpected argument %q (pass -store FILE)\n", fs.Arg(0))
		return 2
	}
	return status(*storePath+".sock", *asJSON, os.Stdout)
}

// status prints serve's state read from sock and returns the exit code:
// 0 idle, 1 call live, 2 serve not reachable.
func status(sock string, asJSON bool, out io.Writer) int {
	st, err := probe(sock)
	if err != nil {
		st = serveState{Reason: err.Error()}
	}
	if asJSON {
		_ = json.NewEncoder(out).Encode(st)
	} else {
		fmt.Fprintln(out, st.line(time.Now()))
	}
	switch {
	case !st.Running:
		return 2
	case st.CallLive:
		return 1
	}
	return 0
}

func probe(sock string) (serveState, error) {
	var st serveState
	c, err := net.DialTimeout("unix", sock, statusTimeout)
	if err != nil {
		return st, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(statusTimeout))
	if err := json.NewDecoder(c).Decode(&st); err != nil {
		return serveState{}, fmt.Errorf("read %s: %w", sock, err)
	}
	return st, nil
}

func (st serveState) line(now time.Time) string {
	if !st.Running {
		if st.Reason == "" {
			return "not running"
		}
		return "not running: " + st.Reason
	}
	if st.CallLive && st.Call != nil {
		party := "from"
		if st.Call.Dir == "out" {
			party = "to"
		}
		return fmt.Sprintf("call live: dir=%s %s=%s since %s", st.Call.Dir, party, st.Call.Peer, st.Call.Since.Local().Format(time.TimeOnly))
	}
	if st.CallLive {
		return "call live"
	}
	if st.PhoneRegisteredAt == nil {
		return "idle; no phone registered"
	}
	return fmt.Sprintf("idle; phone registered %s ago", shortAge(now.Sub(*st.PhoneRegisteredAt)))
}

func shortAge(d time.Duration) string {
	switch {
	case d < time.Second:
		return "0s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
}

// listenStatus answers status probes on sock until the listener is closed, which
// also removes the socket. A stale socket left by a serve that died is replaced;
// a socket a running serve still answers on is an error.
func listenStatus(sock string, state func() serveState) (net.Listener, error) {
	if fi, err := os.Lstat(sock); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", sock)
		}
		if c, err := net.DialTimeout("unix", sock, statusTimeout); err == nil {
			c.Close()
			return nil, fmt.Errorf("another serve answers on %s", sock)
		}
		if err := os.Remove(sock); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return // closed
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetWriteDeadline(time.Now().Add(statusTimeout))
				_ = json.NewEncoder(c).Encode(state())
			}(c)
		}
	}()
	return ln, nil
}
