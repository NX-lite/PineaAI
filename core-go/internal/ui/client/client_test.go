package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGatewayClientJSONAndSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"active_session_id":"ses_1"}`))
		case "/api/v1/video/snapshot":
			w.Header().Set("X-Frame-Width", "1280")
			w.Header().Set("X-Frame-Height", "720")
			w.Header().Set("X-Video-Source", "gud")
			_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xd9})
		case "/api/v1/chat/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "id: 7\nevent: permission_requested\ndata: {\"perm_id\":\"perm_1\",\"label\":\"截屏\"}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := New(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	st, err := cli.GetState(ctx)
	if err != nil || st["active_session_id"] != "ses_1" {
		t.Fatalf("GetState unexpected: %+v err=%v", st, err)
	}

	frame, err := cli.GetVideoSnapshot(ctx)
	if err != nil || frame.Width != 1280 || frame.Height != 720 || frame.Source != "gud" {
		t.Fatalf("GetVideoSnapshot unexpected: %+v err=%v", frame, err)
	}

	evCh := make(chan SSEEvent, 4)
	go cli.SubscribeSSE(ctx, evCh, nil)
	select {
	case ev := <-evCh:
		if ev.ID != "7" || ev.Event != "permission_requested" || ev.Data["perm_id"] != "perm_1" {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE event")
	}
}
