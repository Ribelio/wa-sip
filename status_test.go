package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatus(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "wa-sip.db.sock")

	// No socket -> exit 2.
	var buf bytes.Buffer
	if code := status(sock, false, &buf); code != 2 || !strings.HasPrefix(buf.String(), "not running: ") {
		t.Fatalf("no socket human: code=%d out=%q", code, buf.String())
	}
	buf.Reset()
	if code := status(sock, true, &buf); code != 2 {
		t.Fatalf("no socket json: code=%d out=%q", code, buf.String())
	}
	var st serveState
	if err := json.Unmarshal(buf.Bytes(), &st); err != nil || st.Running || st.CallLive || st.Call != nil || st.PhoneRegisteredAt != nil || st.Reason == "" {
		t.Fatalf("no socket json decode: err=%v st=%+v raw=%q", err, st, buf.String())
	}

	g := &gateway{}
	ln, err := listenStatus(sock, g.state)
	if err != nil {
		t.Fatalf("listenStatus: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %04o, want 0600", perm)
	}

	// Another serve on the same socket must fail instead of replacing it.
	if dup, err := listenStatus(sock, g.state); err == nil {
		dup.Close()
		t.Fatal("expected second listenStatus on live socket to fail")
	}

	// Idle, no phone registered -> exit 0.
	buf.Reset()
	if code := status(sock, false, &buf); code != 0 || strings.TrimSpace(buf.String()) != "idle; no phone registered" {
		t.Fatalf("idle unregistered: code=%d out=%q", code, buf.String())
	}

	// Idle, phone registered -> exit 0.
	regAt := time.Now().UTC().Add(-4 * time.Minute).Truncate(time.Second)
	g.mu.Lock()
	g.registeredAt = regAt
	g.mu.Unlock()

	buf.Reset()
	if code := status(sock, false, &buf); code != 0 || strings.TrimSpace(buf.String()) != "idle; phone registered 4m ago" {
		t.Fatalf("idle registered: code=%d out=%q", code, buf.String())
	}
	buf.Reset()
	if code := status(sock, true, &buf); code != 0 {
		t.Fatalf("idle json: code=%d out=%q", code, buf.String())
	}
	st = serveState{}
	if err := json.Unmarshal(buf.Bytes(), &st); err != nil || !st.Running || st.CallLive || st.Call != nil || st.PhoneRegisteredAt == nil || !st.PhoneRegisteredAt.Equal(regAt) {
		t.Fatalf("idle json decode: err=%v st=%+v raw=%q", err, st, buf.String())
	}

	// Incoming call live -> exit 1; concurrent call rejected.
	if !g.startCall("in", "+15555550123") {
		t.Fatal("startCall(in) returned false")
	}
	if g.startCall("out", "+15551234567") {
		t.Fatal("concurrent startCall succeeded while call live")
	}
	buf.Reset()
	if code := status(sock, false, &buf); code != 1 || !strings.HasPrefix(buf.String(), "call live: dir=in from=+15555550123 since ") {
		t.Fatalf("call live in human: code=%d out=%q", code, buf.String())
	}
	buf.Reset()
	if code := status(sock, true, &buf); code != 1 {
		t.Fatalf("call live in json: code=%d out=%q", code, buf.String())
	}
	st = serveState{}
	if err := json.Unmarshal(buf.Bytes(), &st); err != nil || !st.Running || !st.CallLive || st.Call == nil || st.Call.Dir != "in" || st.Call.Peer != "+15555550123" || st.Call.Since.IsZero() {
		t.Fatalf("call live in json decode: err=%v st=%+v raw=%q", err, st, buf.String())
	}

	// End call -> back to idle, exit 0.
	g.endCall()
	buf.Reset()
	if code := status(sock, false, &buf); code != 0 || !strings.HasPrefix(buf.String(), "idle; phone registered ") {
		t.Fatalf("after endCall: code=%d out=%q", code, buf.String())
	}

	// Outgoing call live -> exit 1.
	if !g.startCall("out", "+15555550123") {
		t.Fatal("startCall(out) returned false")
	}
	buf.Reset()
	if code := status(sock, false, &buf); code != 1 || !strings.HasPrefix(buf.String(), "call live: dir=out to=+15555550123 since ") {
		t.Fatalf("call live out human: code=%d out=%q", code, buf.String())
	}
	g.endCall()

	// Closing listener removes the socket -> exit 2.
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still exists after close: err=%v", err)
	}
	buf.Reset()
	if code := status(sock, false, &buf); code != 2 {
		t.Fatalf("after close: code=%d out=%q", code, buf.String())
	}
}

func TestListenStatusRemovesStaleSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "wa-sip.db.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()

	var buf bytes.Buffer
	if code := status(sock, false, &buf); code != 2 || !strings.HasPrefix(buf.String(), "not running: ") {
		t.Fatalf("stale socket probe: code=%d out=%q", code, buf.String())
	}

	g := &gateway{}
	ln, err := listenStatus(sock, g.state)
	if err != nil {
		t.Fatalf("listenStatus over stale socket: %v", err)
	}
	defer ln.Close()

	buf.Reset()
	if code := status(sock, false, &buf); code != 0 {
		t.Fatalf("after replacing stale socket: code=%d out=%q", code, buf.String())
	}
}
