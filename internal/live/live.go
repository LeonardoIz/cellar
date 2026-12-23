// Package live pushes change notices to the owner's web view over WebSocket.
//
// A notice names what a committed write touched (see core.Event) and never carries
// content or credentials. The view reloads the affected data through the REST API,
// which applies the usual access checks. See docs/api.md for the protocol.
package live

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/LeonardoIz/cellar/internal/core"
)

const (
	MaxSubscribers = 16  // concurrent owner streams; more are refused with 1013
	queueSize      = 64  // pending notices per stream; overflowing it disconnects the stream
	maxMessage     = 512 // bytes; the only client message is the auth message

	// Application close codes, after the HTTP statuses they mirror.
	CloseUnauthenticated websocket.StatusCode = 4401
	CloseForbidden       websocket.StatusCode = 4403
)

// Hub fans committed-write events out to the owner's streams.
type Hub struct {
	// Timeouts, set by New. Change them only before serving.
	AuthTimeout  time.Duration // to send the auth message after the upgrade
	RecheckEvery time.Duration // re-authenticates the token, so rotation ends an idle stream
	WriteTimeout time.Duration // per message; a slower client is disconnected

	// Session, if set, authenticates an upgrade by its OIDC session cookie when the auth
	// message carries no token. It returns nil without a usable session, or a function
	// that rechecks the session. Set it only before serving.
	Session func(*http.Request) func(context.Context) (core.Principal, error)

	svc    *core.Service
	log    *slog.Logger
	mu     sync.Mutex
	subs   map[*sub]struct{}
	closed bool
}

type sub struct {
	events chan core.Event
	quit   chan struct{} // closed once, after code and reason are set
	code   websocket.StatusCode
	reason string
}

// New returns a hub that receives every committed write of svc.
func New(svc *core.Service, log *slog.Logger) *Hub {
	h := &Hub{AuthTimeout: 5 * time.Second, RecheckEvery: 15 * time.Second, WriteTimeout: 5 * time.Second,
		svc: svc, log: log, subs: map[*sub]struct{}{}}
	svc.OnCommit(h.publish)
	return h
}

// publish never blocks the writer: a stream whose queue is full is dropped, and the
// view refreshes everything when it reconnects.
func (h *Hub) publish(e core.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.events <- e:
		default:
			h.dropLocked(s, websocket.StatusTryAgainLater, "too slow, reconnect")
		}
	}
}

// Close ends every stream with 1001 and refuses new ones. Register it with
// http.Server.RegisterOnShutdown: Shutdown does not wait for hijacked connections.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for s := range h.subs {
		h.dropLocked(s, websocket.StatusGoingAway, "server shutting down")
	}
}

func (h *Hub) dropLocked(s *sub, code websocket.StatusCode, reason string) {
	delete(h.subs, s)
	s.code, s.reason = code, reason
	close(s.quit)
}

func (h *Hub) subscribe() *sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.subs) >= MaxSubscribers {
		return nil
	}
	s := &sub{events: make(chan core.Event, queueSize), quit: make(chan struct{})}
	h.subs[s] = struct{}{}
	return s
}

func (h *Hub) unsubscribe(s *sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; ok {
		delete(h.subs, s)
		close(s.quit)
	}
}

type message struct {
	Type string `json:"type"`
	*core.Event
}

// ServeHTTP upgrades a same-origin request and streams notices once the first message
// authenticates the owner: {"type":"auth","token":"..."}, or {"type":"auth"} to use the
// session cookie sent with the upgrade. The token never travels in the URL. A token field,
// even an empty or rejected one, always takes precedence over the cookie.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") == "" {
		http.Error(w, "browser origin required", http.StatusForbidden)
		return
	}
	// The server's read and write timeouts would cut a long-lived stream; WriteTimeout and pings bound it instead.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	var session func(context.Context) (core.Principal, error)
	if h.Session != nil {
		session = h.Session(r)
	}
	// Without OriginPatterns, Accept refuses an Origin whose host differs from the request's Host.
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has answered
	}
	defer c.CloseNow()
	c.SetReadLimit(maxMessage)
	ctx := r.Context()

	var auth struct {
		Type  string  `json:"type"`
		Token *string `json:"token"` // nil when absent or null: only then may the cookie apply
	}
	actx, cancel := context.WithTimeout(ctx, h.AuthTimeout)
	err = wsjson.Read(actx, c, &auth)
	cancel()
	if err != nil || auth.Type != "auth" {
		c.Close(websocket.StatusPolicyViolation, "send the auth message first")
		return
	}
	verify := session
	if auth.Token != nil || session == nil {
		token := ""
		if auth.Token != nil {
			token = *auth.Token
		}
		verify = func(ctx context.Context) (core.Principal, error) { return h.svc.Authenticate(ctx, token) }
	}
	if code, reason := h.check(ctx, verify); code != 0 {
		c.Close(code, reason)
		return
	}
	s := h.subscribe()
	if s == nil {
		c.Close(websocket.StatusTryAgainLater, "unavailable, reconnect later")
		return
	}
	defer h.unsubscribe(s)
	if h.write(ctx, c, message{Type: "ready"}) != nil {
		return
	}
	ctx = c.CloseRead(ctx) // answers pings and close frames; any further data message closes the stream

	tick := time.NewTicker(h.RecheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.quit:
			c.Close(s.code, s.reason)
			return
		case e := <-s.events:
			// Checked per notice too, so nothing reaches a token or session ended since the last tick.
			if code, reason := h.check(ctx, verify); code != 0 {
				c.Close(code, reason)
				return
			}
			if h.write(ctx, c, message{Type: "change", Event: &e}) != nil {
				return
			}
		case <-tick.C:
			if code, reason := h.check(ctx, verify); code != 0 {
				c.Close(code, reason)
				return
			}
			pctx, cancel := context.WithTimeout(ctx, h.WriteTimeout)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// check returns a close code when verify no longer authenticates the owner, 0 otherwise.
func (h *Hub) check(ctx context.Context, verify func(context.Context) (core.Principal, error)) (websocket.StatusCode, string) {
	p, err := verify(ctx)
	switch {
	case errors.Is(err, core.ErrUnauthenticated):
		return CloseUnauthenticated, "unauthenticated"
	case err != nil:
		if ctx.Err() == nil {
			h.log.Error("live: authenticate", "err", err)
		}
		return websocket.StatusInternalError, "internal error"
	case !p.IsOwner():
		return CloseForbidden, "owner only"
	}
	return 0, ""
}

func (h *Hub) write(ctx context.Context, c *websocket.Conn, m message) error {
	wctx, cancel := context.WithTimeout(ctx, h.WriteTimeout)
	defer cancel()
	return wsjson.Write(wctx, c, m)
}
