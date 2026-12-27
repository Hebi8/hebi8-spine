package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const wsIdleReadTimeout = 90 * time.Second

type wsClient struct {
	token      string
	send       chan []byte
	stopOnce   sync.Once
	stopCh     chan struct{}
	stopReason atomic.Int32 // 0=normal closing, 1=expired/revoked (1008 PolicyViolation)
}

func (c *wsClient) stop(reason int32) {
	if reason != 0 {
		c.stopReason.Store(reason)
	}
	c.stopOnce.Do(func() { close(c.stopCh) })
}

type wsHub struct {
	mu       sync.Mutex
	closed   bool
	clients  map[*wsClient]struct{}
	baseCtx  context.Context
	cancelFn context.CancelFunc
	wg       sync.WaitGroup
}

func newWSHub() *wsHub {
	ctx, cancel := context.WithCancel(context.Background())
	return &wsHub{
		clients:  map[*wsClient]struct{}{},
		baseCtx:  ctx,
		cancelFn: cancel,
	}
}

func (h *wsHub) acceptPreAuth() (context.Context, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false
	}
	h.wg.Add(1)
	return h.baseCtx, true
}

func (h *wsHub) donePreAuth() { h.wg.Done() }

func (h *wsHub) register(c *wsClient, checkValid func() (time.Time, bool)) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return time.Time{}, false
	}
	exp, ok := checkValid()
	if !ok {
		return time.Time{}, false
	}
	h.clients[c] = struct{}{}
	return exp, true
}

func (h *wsHub) remove(c *wsClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
	c.stop(0)
}

func (h *wsHub) revokeToken(tok string) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return
	}
	h.mu.Lock()
	var targets []*wsClient
	for c := range h.clients {
		if c.token == tok {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		c.stop(1)
	}
}

func (h *wsHub) broadcast(payload any) int {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delivered := 0
	for c := range h.clients {
		select {
		case c.send <- raw:
			delivered++
		default:
		}
	}
	return delivered
}

func (h *wsHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

func (h *wsHub) closeAll() {
	h.mu.Lock()
	h.closed = true
	targets := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		c.stop(0)
	}
	h.cancelFn()
	h.wg.Wait()
}

func closeWS(baseCtx context.Context, conn *websocket.Conn, code websocket.StatusCode, reason string) {
	if baseCtx.Err() != nil {
		_ = conn.CloseNow()
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = conn.Close(code, reason)
	}()
	select {
	case <-done:
	case <-baseCtx.Done():
		_ = conn.CloseNow()
		<-done
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if !checkRequestOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	baseCtx, ok := s.ws.acceptPreAuth()
	if !ok {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	defer s.ws.donePreAuth()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 * 1024)

	readCtx, cancelRead := context.WithCancel(baseCtx)
	defer cancelRead()

	var authTimedOut atomic.Bool
	authTimer := time.AfterFunc(5*time.Second, func() {
		authTimedOut.Store(true)
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "auth timeout")
		cancelRead()
	})
	_, rawAuth, err := conn.Read(readCtx)
	authTimer.Stop()
	if err != nil {
		if !authTimedOut.Load() && baseCtx.Err() == nil {
			closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "auth timeout")
		}
		return
	}

	var authMsg struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}
	tok := ""
	if json.Unmarshal(rawAuth, &authMsg) == nil {
		tok = strings.TrimSpace(authMsg.Token)
	}
	if authMsg.Type != "auth" || tok == "" {
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "unauthorized")
		return
	}

	client := &wsClient{
		token:  tok,
		send:   make(chan []byte, 32),
		stopCh: make(chan struct{}),
	}
	exp, ok := s.ws.register(client, func() (time.Time, bool) {
		return s.validTokenWithExpiry(tok)
	})
	if !ok {
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	defer s.ws.remove(client)

	if !exp.IsZero() {
		timer := time.AfterFunc(time.Until(exp), func() { client.stop(1) })
		defer timer.Stop()
	}

	readyBytes := []byte(`{"type":"ready"}`)
	select {
	case client.send <- readyBytes:
	case <-client.stopCh:
		closeWS(baseCtx, conn, websocket.StatusPolicyViolation, "session expired")
		return
	case <-readCtx.Done():
		return
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-client.stopCh:
				code, reason := websocket.StatusNormalClosure, "closing"
				if client.stopReason.Load() != 0 || (strings.HasPrefix(tok, "sps_") && !s.validToken(tok)) {
					code, reason = websocket.StatusPolicyViolation, "session expired"
				}
				closeWS(baseCtx, conn, code, reason)
				cancelRead()
				return
			case msg := <-client.send:
				wCtx, wCancel := context.WithTimeout(readCtx, 5*time.Second)
				err := conn.Write(wCtx, websocket.MessageText, msg)
				wCancel()
				if err != nil {
					client.stop(0)
					cancelRead()
					return
				}
			}
		}
	}()
	defer func() {
		client.stop(0)
		cancelRead()
		<-writerDone
	}()

	pongBytes := []byte(`{"type":"pong"}`)
	for {
		rCtx, rCancel := context.WithTimeout(readCtx, wsIdleReadTimeout)
		_, data, rerr := conn.Read(rCtx)
		rCancel()
		if rerr != nil {
			return
		}
		var frame struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Type != "heartbeat" {
			continue
		}
		if !s.validToken(tok) {
			client.stop(1)
			<-writerDone
			return
		}
		select {
		case client.send <- pongBytes:
		case <-client.stopCh:
			return
		case <-readCtx.Done():
			return
		default:
		}
	}
}
