package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dlm/internal/engine"
)

func buildClientWSFrame(fin bool, rsv byte, opcode byte, masked bool, payload []byte) []byte {
	var b bytes.Buffer
	first := opcode & 0x0F
	if fin {
		first |= 0x80
	}
	first |= rsv & 0x70
	b.WriteByte(first)

	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	n := len(payload)
	switch {
	case n < 126:
		b.WriteByte(maskBit | byte(n))
	case n <= 65535:
		b.WriteByte(maskBit | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		b.Write(ext[:])
	default:
		b.WriteByte(maskBit | 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		b.Write(ext[:])
	}

	if masked {
		maskKey := [4]byte{0x12, 0x34, 0x56, 0x78}
		b.Write(maskKey[:])
		maskedPayload := make([]byte, n)
		for i := 0; i < n; i++ {
			maskedPayload[i] = payload[i] ^ maskKey[i%4]
		}
		b.Write(maskedPayload)
	} else {
		b.Write(payload)
	}
	return b.Bytes()
}

func dialTestWSConn(t *testing.T, baseURL, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	u, _ := url.Parse(baseURL)
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatalf("WS TCP dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	u.Path = "/api/ws"
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Origin: " + baseURL + "\r\n" +
		"Sec-WebSocket-Protocol: velox, auth." + token + "\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("WS write failed: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols, got %q (err=%v)", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading WS headers failed: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	op, _, err := readWSFrame(br)
	if err != nil || op != 0x1 {
		t.Fatalf("expected initial state frame, got op=%d err=%v", op, err)
	}
	return conn, br
}

func TestWSClientInputValidationAndKeepalive(t *testing.T) {
	const token = "ws-test-token"
	tmp := t.TempDir()
	mgr, err := engine.NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	srv, err := NewServer(mgr, token)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	t.Run("valid masked ping and control ping", func(t *testing.T) {
		conn, br := dialTestWSConn(t, apiSrv.URL, token)

		if _, err := conn.Write(buildClientWSFrame(true, 0, 0x1, true, []byte("ping"))); err != nil {
			t.Fatal(err)
		}
		op, payload, err := readWSFrame(br)
		if err != nil || op != 0x1 || string(payload) != `{"type":"pong"}` {
			t.Fatalf("unexpected text pong: op=%d payload=%q err=%v", op, payload, err)
		}

		if _, err := conn.Write(buildClientWSFrame(true, 0, 0x9, true, []byte("hello"))); err != nil {
			t.Fatal(err)
		}
		op, payload, err = readWSFrame(br)
		if err != nil || op != 0xA || string(payload) != "hello" {
			t.Fatalf("unexpected control pong: op=%d payload=%q err=%v", op, payload, err)
		}

		if _, err := conn.Write(buildClientWSFrame(true, 0, 0x8, true, wsClosePayload(1000))); err != nil {
			t.Fatal(err)
		}
		op, payload, err = readWSFrame(br)
		if err != nil || op != 0x8 || binary.BigEndian.Uint16(payload) != 1000 {
			t.Fatalf("unexpected close reply: op=%d payload=%x err=%v", op, payload, err)
		}
	})

	invalidCases := []struct {
		name     string
		frame    []byte
		wantCode uint16
	}{
		{
			name:     "unmasked text frame",
			frame:    buildClientWSFrame(true, 0, 0x1, false, []byte("ping")),
			wantCode: 1002,
		},
		{
			name:     "oversized client frame header",
			frame:    []byte{0x81, 0x80 | 127, 0, 0, 0, 0, 0, 1, 0, 1, 1, 2, 3, 4}, // 65537 bytes > 64 KiB
			wantCode: 1009,
		},
		{
			name:     "fragmented control frame",
			frame:    buildClientWSFrame(false, 0, 0x9, true, []byte("hi")),
			wantCode: 1002,
		},
		{
			name:     "oversized control frame header",
			frame:    []byte{0x89, 0x80 | 126, 0, 126, 1, 2, 3, 4},
			wantCode: 1002,
		},
		{
			name:     "reserved control opcode",
			frame:    buildClientWSFrame(true, 0, 0xB, true, nil),
			wantCode: 1002,
		},
		{
			name:     "non-zero RSV bits",
			frame:    buildClientWSFrame(true, 0x40, 0x9, true, nil),
			wantCode: 1002,
		},
		{
			name:     "1-byte close payload",
			frame:    buildClientWSFrame(true, 0, 0x8, true, []byte{0x03}),
			wantCode: 1002,
		},
		{
			name:     "invalid close code 1005",
			frame:    buildClientWSFrame(true, 0, 0x8, true, wsClosePayload(1005)),
			wantCode: 1002,
		},
		{
			name:     "unexpected continuation frame",
			frame:    buildClientWSFrame(true, 0, 0x0, true, []byte("orphan")),
			wantCode: 1002,
		},
		{
			name: "fragmented message exceeding size limit",
			frame: append(
				buildClientWSFrame(false, 0, 0x1, true, bytes.Repeat([]byte("a"), 40*1024)),
				buildClientWSFrame(true, 0, 0x0, true, bytes.Repeat([]byte("b"), 30*1024))...,
			),
			wantCode: 1009,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			conn, br := dialTestWSConn(t, apiSrv.URL, token)
			if _, err := conn.Write(tc.frame); err != nil {
				t.Fatal(err)
			}
			op, payload, err := readWSFrame(br)
			if err != nil {
				t.Fatalf("expected close frame, got read err=%v", err)
			}
			if op != 0x8 || len(payload) < 2 || binary.BigEndian.Uint16(payload[:2]) != tc.wantCode {
				t.Fatalf("expected close code %d, got op=%d payload=%x", tc.wantCode, op, payload)
			}
			// Server must close connection immediately after rejecting invalid input.
			if _, _, err := readWSFrame(br); !errors.Is(err, io.EOF) {
				t.Fatalf("expected EOF after protocol close, got %v", err)
			}
		})
	}
}

func TestWSReadDeadlineRefreshedOnPong(t *testing.T) {
	tmp := t.TempDir()
	mgr, err := engine.NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	hub := &WSHub{
		manager:      mgr,
		clients:      make(map[*wsClient]struct{}),
		stopCh:       make(chan struct{}),
		pingInterval: 25 * time.Millisecond,
		pongWait:     80 * time.Millisecond,
	}
	subID, events := mgr.Subscribe()
	go hub.run(subID, events)
	defer hub.Close()

	attachPipe := func(t *testing.T) (net.Conn, *bufio.Reader, <-chan struct{}) {
		t.Helper()
		serverConn, peerConn := net.Pipe()
		t.Cleanup(func() {
			_ = peerConn.Close()
			_ = serverConn.Close()
		})
		client := &wsClient{
			conn: serverConn,
			send: make(chan *wsMessage, 16),
		}
		hub.addClient(client)
		go client.writePump(hub)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			client.readPump(bufio.NewReader(serverConn), hub)
		}()

		br := bufio.NewReader(peerConn)
		op, _, err := readWSFrame(br)
		if err != nil || op != 0x1 {
			t.Fatalf("expected initial state frame, got op=%d err=%v", op, err)
		}
		return peerConn, br, readDone
	}

	t.Run("silent client times out after pongWait", func(t *testing.T) {
		_, br, readDone := attachPipe(t)
		doneReading := make(chan struct{})
		go func() {
			defer close(doneReading)
			for {
				if _, _, err := readWSFrame(br); err != nil {
					return
				}
			}
		}()

		select {
		case <-readDone:
		case <-time.After(time.Second):
			t.Fatal("silent client was not disconnected after pongWait")
		}
		<-doneReading
	})

	t.Run("client sending masked pong survives past pongWait", func(t *testing.T) {
		peerConn, br, readDone := attachPipe(t)

		// Exchange pongs across ~220ms (> 2.5x pongWait), proving Pong refreshes read deadline.
		keepAliveUntil := time.Now().Add(220 * time.Millisecond)
		pongsSent := 0
		for time.Now().Before(keepAliveUntil) {
			_ = peerConn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			op, payload, err := readWSFrame(br)
			if err != nil {
				t.Fatalf("connection closed unexpectedly while ponging (pongsSent=%d): %v", pongsSent, err)
			}
			if op == 0x9 {
				if _, err := peerConn.Write(buildClientWSFrame(true, 0, 0xA, true, payload)); err != nil {
					t.Fatalf("write masked pong: %v", err)
				}
				pongsSent++
			}
		}
		if pongsSent < 3 {
			t.Fatalf("expected at least 3 ping/pong cycles, got %d", pongsSent)
		}
		select {
		case <-readDone:
			t.Fatal("readPump exited while client was sending pongs")
		default:
		}

		// Stop replying with Pong; connection must now time out cleanly.
		_ = peerConn.SetReadDeadline(time.Time{})
		go func() {
			for {
				if _, _, err := readWSFrame(br); err != nil {
					return
				}
			}
		}()
		select {
		case <-readDone:
		case <-time.After(time.Second):
			t.Fatal("client was not disconnected after stopping pongs")
		}
	})
}
