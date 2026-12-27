package p2p

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestKeepWarmURL(t *testing.T) {
	cases := map[string]string{
		"wss://opensave-relay.onrender.com":  "https://opensave-relay.onrender.com/health",
		"wss://opensave-relay.onrender.com/": "https://opensave-relay.onrender.com/health",
		"ws://127.0.0.1:8386":                "http://127.0.0.1:8386/health",
		"https://relay.example.com":          "https://relay.example.com/health",
	}
	for in, want := range cases {
		if got := keepWarmURL(in); got != want {
			t.Errorf("keepWarmURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// The relay host sleeps an instance that stops receiving HTTP requests, and
// WebSocket frames don't reset that timer — so a connected client has to poke
// /health itself or the relay disappears underneath it every ~15 minutes.
func TestKeepWarmPingsHealthEndpoint(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			hits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The interval is passed in, so nothing here mutates state the goroutine
	// reads concurrently.
	w := &WanClient{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.keepWarm(ctx, srv.URL, 10*time.Millisecond)
	}()

	deadline := time.After(3 * time.Second)
	for hits.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("keepWarm made %d /health requests, want at least 3", hits.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Cancelling the connection context must stop the pings: otherwise every
	// reconnect would leak another warmer goroutine for the process lifetime.
	//
	// Returning is the whole assertion. Nothing else pings this server, so a
	// goroutine that has exited cannot still be sending. Counting requests
	// after the cancel instead would be flaky by construction: a request
	// already in flight is recorded by the handler whenever it happens to
	// arrive, which can be after the goroutine is gone.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("keepWarm did not return after its context was cancelled — every reconnect would leak one of these")
	}
}

func TestReconnectDelayBacksOffAndCaps(t *testing.T) {
	// Jitter makes each call random within [delay/2, delay), so assert on
	// bounds rather than exact values.
	for _, tc := range []struct {
		failures         int
		minWant, maxWant time.Duration
	}{
		{0, 2500 * time.Millisecond, 5 * time.Second},
		{1, 5 * time.Second, 10 * time.Second},
		{2, 10 * time.Second, 20 * time.Second},
		{3, 20 * time.Second, 40 * time.Second},
		{4, 30 * time.Second, 60 * time.Second},  // capped
		{20, 30 * time.Second, 60 * time.Second}, // still capped, no overflow
	} {
		for i := 0; i < 50; i++ {
			got := reconnectDelay(tc.failures)
			if got < tc.minWant || got >= tc.maxWant {
				t.Fatalf("reconnectDelay(%d) = %v, want within [%v, %v)",
					tc.failures, got, tc.minWant, tc.maxWant)
			}
		}
	}
}

// Every client in every room drops at the same instant when the relay cycles.
// Without jitter they would all retry in lockstep and stampede the instance
// while it is still cold.
func TestReconnectDelayIsJittered(t *testing.T) {
	seen := map[time.Duration]bool{}
	for i := 0; i < 100; i++ {
		seen[reconnectDelay(3)] = true
	}
	if len(seen) < 10 {
		t.Errorf("reconnectDelay produced only %d distinct values over 100 calls — jitter looks broken", len(seen))
	}
}

func TestWanClientDisconnectFailsPendingRequests(t *testing.T) {
	srvDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		<-srvDone
	}))
	defer func() {
		close(srvDone)
		srv.Close()
	}()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	dialCtx, cancelDial := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDial()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial error = %v", err)
	}
	defer conn.CloseNow()

	w, _, _ := newPresenceTestClient(t)
	w.mu.Lock()
	w.conn = conn
	w.state = "connected"
	w.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		_, _, exchErr := w.exchange(context.Background(), "peer-1", "/ping", "GET", nil, nil)
		errCh <- exchErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		w.mu.Lock()
		n := len(w.pending)
		w.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending request was not registered in time")
		}
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	w.Disconnect()

	select {
	case exchErr := <-errCh:
		if exchErr == nil || !strings.Contains(exchErr.Error(), "connection lost") {
			t.Fatalf("exchange err = %v, want connection lost error", exchErr)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Disconnect took %v to unblock pending exchange, expected fast failure", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending exchange stayed blocked after Disconnect")
	}
}
