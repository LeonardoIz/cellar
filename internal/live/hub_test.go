package live

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/LeonardoIz/cellar/internal/core"
	"github.com/LeonardoIz/cellar/internal/store"
)

// A stream that cannot keep up is dropped instead of blocking writers or growing without bound.
func TestSlowStreamIsDropped(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := core.New(db)
	token, err := svc.BootstrapOwner(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	h := New(svc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {srv.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth","token":"`+token+`"}`))
	if _, b, err := c.Read(ctx); err != nil || !strings.Contains(string(b), "ready") {
		t.Fatalf("ready: %s %v", b, err)
	}
	start := time.Now()
	for range 100 * queueSize { // the stream checks the token per notice, far slower than this loop
		h.publish(core.Event{Kind: "projects"})
	}
	if time.Since(start) > time.Second {
		t.Fatal("publish blocked on a slow stream")
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		if _, _, err := c.Read(rctx); err != nil {
			if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
				t.Fatalf("want 1013, got %v", err)
			}
			break
		}
	}
	if h.mu.Lock(); len(h.subs) != 0 {
		t.Fatal("dropped stream still subscribed")
	}
	h.mu.Unlock()
}
