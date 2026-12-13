package server

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dlm/internal/engine"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	maxWSClientFrameBytes = 64 * 1024
	defaultWSPingInterval = 25 * time.Second
	defaultWSPongWait     = 60 * time.Second
)

var (
	errWSProtocol      = errors.New("websocket protocol error")
	errWSFrameTooLarge = errors.New("websocket frame too large")
)

type wsMessage struct {
	payload []byte
	state   bool
	open    *engine.AwaitRefreshState
}

type wsClient struct {
	conn         net.Conn
	send         chan *wsMessage
	pendingState *wsMessage
	background   bool
	sendMu       sync.Mutex
	writeMu      sync.Mutex
	closed       bool
}

// WSHub manages connected WebSocket clients and broadcasts engine events.
type WSHub struct {
	manager      *engine.Manager
	mu           sync.Mutex
	clients      map[*wsClient]struct{}
	pendingOpen  *wsMessage
	stopCh       chan struct{}
	pingInterval time.Duration
	pongWait     time.Duration
}

// NewWSHub creates a WebSocket hub subscribed to engine events.
func NewWSHub(m *engine.Manager) *WSHub {
	hub := &WSHub{
		manager:      m,
		clients:      make(map[*wsClient]struct{}),
		stopCh:       make(chan struct{}),
		pingInterval: defaultWSPingInterval,
		pongWait:     defaultWSPongWait,
	}
	subID, events := m.Subscribe()
	go hub.run(subID, events)
	return hub
}

func (h *WSHub) pingPeriod() time.Duration {
	if h != nil && h.pingInterval > 0 {
		return h.pingInterval
	}
	return defaultWSPingInterval
}

func (h *WSHub) readTimeout() time.Duration {
	if h != nil && h.pongWait > 0 {
		return h.pongWait
	}
	return defaultWSPongWait
}

func (h *WSHub) run(subID uint64, ch <-chan engine.Event) {
	defer h.manager.Unsubscribe(subID)

	for {
		select {
		case <-h.stopCh:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			// Collapse only adjacent snapshots already buffered by the engine.
			// Bound the batch so continuous progress cannot starve delivery.
			for n := len(ch); n > 0 && ev.Type == "state"; n-- {
				select {
				case next, ok := <-ch:
					if !ok {
						return
					}
					if next.Type != "state" {
						h.dispatch(ev)
					}
					ev = next
				default:
					n = 0
				}
			}
			h.dispatch(ev)
		}
	}
}

func (h *WSHub) dispatch(ev engine.Event) {
	if ev.Type == "state" {
		h.mu.Lock()
		idle := len(h.clients) == 0
		h.mu.Unlock()
		if idle {
			return // addClient takes a fresh snapshot.
		}
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	msg := wsMessage{payload: payload, state: ev.Type == "state"}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch ev.Type {
	case "open_refresh_page":
		state := ev.Data.(engine.AwaitRefreshState)
		msg.open = &state
		h.pendingOpen = &msg
	case "await_refresh":
		if h.pendingOpen != nil && *h.pendingOpen.open != ev.Data.(engine.AwaitRefreshState) {
			h.pendingOpen = nil
		}
	}
	for c := range h.clients {
		c.enqueue(msg)
	}
}

// Close shuts down the hub and closes all connected WebSocket clients.
func (h *WSHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.stopCh:
		return
	default:
		close(h.stopCh)
	}

	for c := range h.clients {
		c.closeConn()
		delete(h.clients, c)
	}
}

func (c *wsClient) enqueue(msg wsMessage) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return
	}
	// Coalesce adjacent progress snapshots. Control frames keep their FIFO position.
	if msg.state && c.pendingState != nil {
		c.pendingState.payload = msg.payload
		return
	}
	select {
	case c.send <- &msg:
		c.pendingState = nil
		if msg.state {
			c.pendingState = &msg
		}
	default:
		// A client backed up on control frames reconnects with a fresh snapshot.
		// An undelivered page-open request stays available to the extension.
		c.closeLocked()
	}
}

func (h *WSHub) addClient(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.stopCh:
		c.closeConn()
		return
	default:
	}
	snapshot := h.manager.Snapshot()
	initial, _ := json.Marshal(engine.Event{Type: "state", Data: snapshot})
	c.enqueue(wsMessage{payload: initial, state: true})
	if c.background && h.pendingOpen != nil && *h.pendingOpen.open == snapshot.AwaitRefresh {
		c.enqueue(*h.pendingOpen)
	}
	h.clients[c] = struct{}{}
}

func (h *WSHub) removeClient(c *wsClient) {
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
	}
	h.mu.Unlock()
	c.closeConn()
}

func (c *wsClient) closeConn() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.closeLocked()
}

func (c *wsClient) closeLocked() {
	if !c.closed {
		c.closed = true
		close(c.send)
		_ = c.conn.Close()
	}
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	length := len(payload)

	var header []byte
	switch {
	case length < 126:
		header = []byte{0x80 | opcode, byte(length)}
	case length <= 65535:
		header = make([]byte, 4)
		header[0] = 0x80 | opcode
		header[1] = 126
		binary.BigEndian.PutUint16(header[2:4], uint16(length))
	default:
		header = make([]byte, 10)
		header[0] = 0x80 | opcode
		header[1] = 127
		binary.BigEndian.PutUint64(header[2:10], uint64(length))
	}

	if _, err := c.conn.Write(header); err != nil {
		return err
	}
	if length > 0 {
		if _, err := c.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (c *wsClient) writePump(hub *WSHub) {
	pingTicker := time.NewTicker(hub.pingPeriod())
	defer pingTicker.Stop()
	defer hub.removeClient(c)

	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				return
			}
			c.sendMu.Lock()
			if c.pendingState == msg {
				c.pendingState = nil
			}
			payload := msg.payload
			c.sendMu.Unlock()
			if err := c.writeFrame(0x1, payload); err != nil {
				return
			}
			if c.background && msg.open != nil {
				hub.mu.Lock()
				if hub.pendingOpen != nil && hub.pendingOpen.open == msg.open {
					hub.pendingOpen = nil
				}
				hub.mu.Unlock()
			}
		case <-pingTicker.C:
			if err := c.writeFrame(0x9, []byte("ping")); err != nil {
				return
			}
		}
	}
}

func wsClosePayload(code uint16) []byte {
	var buf [2]byte
	binary.BigEndian.PutUint16(buf[:], code)
	return buf[:]
}

func validWSClosePayload(payload []byte) bool {
	if len(payload) == 0 {
		return true
	}
	if len(payload) == 1 {
		return false
	}
	code := binary.BigEndian.Uint16(payload[:2])
	validCode := (code >= 1000 && code <= 1003) ||
		(code >= 1007 && code <= 1014) ||
		(code >= 3000 && code <= 4999)
	if !validCode {
		return false
	}
	return utf8.Valid(payload[2:])
}

func (c *wsClient) readPump(br *bufio.Reader, hub *WSHub) {
	defer hub.removeClient(c)

	readTimeout := hub.readTimeout()
	_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout))

	var fragOpcode byte
	var fragBuf []byte

	for {
		fin, opcode, payload, err := readWSFrameOpts(br, true, maxWSClientFrameBytes)
		if err != nil {
			switch {
			case errors.Is(err, errWSFrameTooLarge):
				_ = c.writeFrame(0x8, wsClosePayload(1009))
			case errors.Is(err, errWSProtocol):
				_ = c.writeFrame(0x8, wsClosePayload(1002))
			}
			return
		}
		switch opcode {
		case 0x8: // Close
			var reply []byte
			if len(payload) >= 2 {
				reply = payload[:2]
			}
			_ = c.writeFrame(0x8, reply)
			return
		case 0x9: // Ping
			if err := c.writeFrame(0xA, payload); err != nil {
				return
			}
		case 0xA: // Pong
			_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout))
		case 0x1, 0x2: // Text / Binary
			if fragOpcode != 0 {
				_ = c.writeFrame(0x8, wsClosePayload(1002))
				return
			}
			if !fin {
				fragOpcode = opcode
				fragBuf = append(fragBuf[:0], payload...)
				continue
			}
			if opcode == 0x1 && string(payload) == "ping" {
				if err := c.writeFrame(0x1, []byte(`{"type":"pong"}`)); err != nil {
					return
				}
			}
		case 0x0: // Continuation
			if fragOpcode == 0 {
				_ = c.writeFrame(0x8, wsClosePayload(1002))
				return
			}
			if uint64(len(fragBuf))+uint64(len(payload)) > maxWSClientFrameBytes {
				_ = c.writeFrame(0x8, wsClosePayload(1009))
				return
			}
			fragBuf = append(fragBuf, payload...)
			if fin {
				if fragOpcode == 0x1 && string(fragBuf) == "ping" {
					if err := c.writeFrame(0x1, []byte(`{"type":"pong"}`)); err != nil {
						return
					}
				}
				fragOpcode = 0
				fragBuf = nil
			}
		}
	}
}

func readWSFrame(r io.Reader) (byte, []byte, error) {
	_, opcode, payload, err := readWSFrameOpts(r, false, 16*1024*1024)
	return opcode, payload, err
}

func readWSFrameOpts(r io.Reader, requireMask bool, maxBytes uint64) (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return false, 0, nil, err
	}

	fin := (hdr[0] & 0x80) != 0
	rsv := hdr[0] & 0x70
	opcode := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	lengthField := uint64(hdr[1] & 0x7F)

	if rsv != 0 {
		return false, 0, nil, fmt.Errorf("%w: non-zero RSV bits", errWSProtocol)
	}
	if requireMask && !masked {
		return false, 0, nil, fmt.Errorf("%w: client frame must be masked", errWSProtocol)
	}

	switch opcode {
	case 0x0, 0x1, 0x2:
	case 0x8, 0x9, 0xA:
		if !fin {
			return false, 0, nil, fmt.Errorf("%w: control frame must not be fragmented", errWSProtocol)
		}
		if lengthField > 125 {
			return false, 0, nil, fmt.Errorf("%w: control frame payload exceeds 125 bytes", errWSProtocol)
		}
	default:
		return false, 0, nil, fmt.Errorf("%w: unsupported opcode 0x%x", errWSProtocol, opcode)
	}

	length := lengthField
	switch lengthField {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
		if length < 126 {
			return false, 0, nil, fmt.Errorf("%w: non-minimal 16-bit payload length", errWSProtocol)
		}
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
		if length <= 65535 || (length>>63) != 0 {
			return false, 0, nil, fmt.Errorf("%w: invalid 64-bit payload length", errWSProtocol)
		}
	}

	if length > maxBytes {
		return false, 0, nil, fmt.Errorf("%w: %d > %d", errWSFrameTooLarge, length, maxBytes)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := uint64(0); i < length; i++ {
				payload[i] ^= maskKey[i%4]
			}
		}
	}

	if opcode == 0x8 && !validWSClosePayload(payload) {
		return false, 0, nil, fmt.Errorf("%w: invalid close frame payload", errWSProtocol)
	}

	return fin, opcode, payload, nil
}

func headerContainsToken(headerVal, token string) bool {
	for _, part := range strings.Split(headerVal, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// ServeWS upgrades an HTTP connection to RFC 6455 WebSocket and streams real-time state.
func (h *WSHub) ServeWS(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!headerContainsToken(r.Header.Get("Connection"), "upgrade") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}

	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}

	conn, rw, err := hijacker.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n"
	if headerContainsToken(strings.Join(r.Header.Values("Sec-WebSocket-Protocol"), ","), "velox") {
		resp += "Sec-WebSocket-Protocol: velox\r\n"
	}
	resp += "\r\n"

	// The popup and side panel share the worker's origin but don't open
	// tabs. Only the background worker can consume a pending page request.
	client := &wsClient{
		conn:       conn,
		send:       make(chan *wsMessage, 32),
		background: extensionOrigin.MatchString(r.Header.Get("Origin")) && r.URL.Query().Get("client") == "background",
	}
	h.addClient(client)
	if _, err := conn.Write([]byte(resp)); err != nil {
		h.removeClient(client)
		return
	}

	go client.writePump(h)
	client.readPump(rw.Reader, h)
}
