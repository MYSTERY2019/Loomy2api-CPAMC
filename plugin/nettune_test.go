package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// flakyListener misbehaves on the first n accepted connections, the way the
// gateway's TLS front end does in bursts.
type flakyListener struct {
	net.Listener
	n    int32
	seen atomic.Int32
	mode string // "close" drops the socket at once, "hang" never answers the handshake
	held []net.Conn
	mu   sync.Mutex
}

func (l *flakyListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.seen.Add(1) > l.n {
			return c, nil
		}
		if l.mode == "hang" {
			l.mu.Lock()
			l.held = append(l.held, c)
			l.mu.Unlock()
			continue
		}
		c.Close()
	}
}

func (l *flakyListener) Close() error {
	l.mu.Lock()
	for _, c := range l.held {
		c.Close()
	}
	l.mu.Unlock()
	return l.Listener.Close()
}

func tlsServerWith(t *testing.T, mode string, bad int32, h http.HandlerFunc) (*httptest.Server, *flakyListener) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	fl := &flakyListener{Listener: srv.Listener, n: bad, mode: mode}
	srv.Listener = fl
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, fl
}

func retryingClient(srv *httptest.Server, handshake time.Duration) *http.Client {
	base := srv.Client().Transport.(*http.Transport).Clone()
	base.TLSHandshakeTimeout = handshake
	base.DisableKeepAlives = true
	return &http.Client{Transport: preWriteRetry{base: base, attempts: preWriteRetries}}
}

func shortBackoff(t *testing.T) {
	t.Helper()
	old := preWriteBackoff
	preWriteBackoff = 5 * time.Millisecond
	t.Cleanup(func() { preWriteBackoff = old })
}

// A handshake that is dropped before any byte of the request leaves must be
// redialled, and the body must arrive whole on the retry.
func TestPreWriteRetryRecoversDroppedHandshake(t *testing.T) {
	shortBackoff(t)
	var hits atomic.Int32
	var got string
	srv, fl := tlsServerWith(t, "close", 2, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		_, _ = w.Write([]byte("ok"))
	})
	body := strings.Repeat("长上下文", 5000)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/chat/completions", strings.NewReader(body))
	resp, err := retryingClient(srv, 2*time.Second).Do(req)
	if err != nil {
		t.Fatalf("request failed despite retries: %v", err)
	}
	resp.Body.Close()
	if hits.Load() != 1 || got != body {
		t.Fatalf("hits=%d bodyIntact=%v", hits.Load(), got == body)
	}
	if fl.seen.Load() != 3 {
		t.Fatalf("expected 3 dials (2 dropped + 1 good), got %d", fl.seen.Load())
	}
}

// A handshake that never completes is cut at the handshake timeout and redialled,
// so one stuck socket costs seconds, not the old 20s plus a failed turn.
func TestPreWriteRetryRecoversHungHandshake(t *testing.T) {
	shortBackoff(t)
	srv, _ := tlsServerWith(t, "hang", 1, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	start := time.Now()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/x", strings.NewReader("{}"))
	resp, err := retryingClient(srv, 200*time.Millisecond).Do(req)
	if err != nil {
		t.Fatalf("hung handshake not recovered: %v", err)
	}
	resp.Body.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("recovery took %s", d)
	}
}

// Once the request has been written the gateway may already be generating (and
// billing) an answer, so a failure after that point is never replayed.
func TestPreWriteRetryNeverReplaysWrittenRequest(t *testing.T) {
	shortBackoff(t)
	var hits atomic.Int32
	srv, _ := tlsServerWith(t, "close", 0, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body)
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close()
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/x", strings.NewReader("{}"))
	_, err := retryingClient(srv, time.Second).Do(req)
	if err == nil {
		t.Fatal("expected an error")
	}
	if hits.Load() != 1 {
		t.Fatalf("written request replayed: %d hits", hits.Load())
	}
}

func TestIsPreWriteError(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"handshake timeout": {errors.New(`Post "https://loomyad.xunfei.cn/api/v1/chat/completions": net/http: TLS handshake timeout`), true},
		"dial":              {&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		"read reset":        {&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, false},
		"header timeout":    {errors.New("net/http: timeout awaiting response headers"), false},
		"canceled":          {context.Canceled, false},
		"tls alert":         {errors.New("remote error: tls: handshake failure"), true},
	}
	for name, c := range cases {
		if got := isPreWriteError(c.err); got != c.want {
			t.Errorf("%s: got %v want %v", name, got, c.want)
		}
	}
}

func TestHeaderWaitScalesWithPrompt(t *testing.T) {
	if headerWaitFor(10<<10) != 150*time.Second {
		t.Fatal("small prompt should keep 150s")
	}
	if headerWaitFor(600<<10) != 210*time.Second {
		t.Fatal("medium prompt should get 210s")
	}
	if headerWaitFor(3<<20) != 300*time.Second {
		t.Fatal("~300k-token prompt should get 300s")
	}
}

func TestDoWithHeaderWait(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	_, err := doWithHeaderWait(srv.Client(), req, cancel, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timeout awaiting response headers after 50ms") {
		t.Fatalf("short wait: %v", err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL, nil)
	resp, err := doWithHeaderWait(srv.Client(), req2, cancel2, 2*time.Second)
	if err != nil {
		t.Fatalf("long wait: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok" {
		t.Fatalf("body %q", b)
	}
}

func TestErrorClassification(t *testing.T) {
	busy := []byte(`{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`)
	if !upstreamBusy(429, busy) || upstreamBusy(400, busy) || upstreamBusy(429, []byte(`{"msg":"积分不足"}`)) {
		t.Fatal("busy detection")
	}
	if businessStatus("40001", "This model's maximum context length is 1048576 tokens") != 400 {
		t.Fatal("context overflow must be 400, not a cooldown status")
	}
	if businessStatus("40001", "请求上下文超出模型限制 limit") != 400 {
		t.Fatal("Chinese context overflow (also containing 'limit') must be 400")
	}
	if businessStatus("40002", "积分不足") != 429 {
		t.Fatal("points exhaustion must stay 429")
	}
	var env envelope
	_ = json.Unmarshal(busyError(429, busy), &env)
	if env.Error == nil || env.Error.HTTPStatus != 429 || env.Error.RetryAfterSeconds != 60 {
		t.Fatalf("busy envelope: %+v", env.Error)
	}
	unavailable := []byte(`{"error":{"message":"该模型服务暂时不可用，请切换其他模型试试","type":"no_provider_error","code":503}}`)
	if !modelUnavailable(503, unavailable) || modelUnavailable(429, unavailable) || modelUnavailable(503, busy) {
		t.Fatal("model unavailability detection")
	}
}

// ---- end to end through handleExecute against a mock gateway ----

type mockGateway struct {
	chatHits   atomic.Int32
	modelsHits atomic.Int32
	chat       func(n int32, w http.ResponseWriter, r *http.Request)
	models     func(w http.ResponseWriter, r *http.Request) bool // false = use default
}

func startMockGateway(t *testing.T, g *mockGateway) {
	t.Helper()
	withCatalogServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, modelsPath):
			g.modelsHits.Add(1)
			if g.models != nil && g.models(w, r) {
				return
			}
			_, _ = w.Write([]byte(`[{"id":"DeepSeek-V4.1-Flash"}]`))
		case strings.HasSuffix(r.URL.Path, chatPath):
			n := g.chatHits.Add(1)
			_, _ = io.ReadAll(r.Body)
			g.chat(n, w, r)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})
	oldBusy := busyRetryDelay
	busyRetryDelay = 20 * time.Millisecond
	t.Cleanup(func() { busyRetryDelay = oldBusy })
}

func execBody(session string) []byte {
	storage, _ := json.Marshal(map[string]string{"type": providerKey, "session": session})
	b, _ := json.Marshal(map[string]any{
		"AuthID":      "a-" + session,
		"Model":       "DeepSeek-V4.1-Flash",
		"Payload":     []byte(`{"model":"DeepSeek-V4.1-Flash","messages":[{"role":"user","content":"你好"}]}`),
		"StorageJSON": storage,
	})
	return b
}

const okChat = `{"id":"x","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`

func decodeEnv(t *testing.T, raw []byte) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("bad envelope %s", raw)
	}
	return env
}

func TestExecuteRetriesBusyOnce(t *testing.T) {
	g := &mockGateway{chat: func(n int32, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChat))
	}}
	startMockGateway(t, g)
	env := decodeEnv(t, handleExecute(execBody("mock-busy-session-1"), false))
	if !env.OK {
		t.Fatalf("busy not absorbed: %+v", env.Error)
	}
	if g.chatHits.Load() != 2 {
		t.Fatalf("chat hits %d, want 2", g.chatHits.Load())
	}
}

func TestExecuteBusyTwiceGetsCooldown(t *testing.T) {
	g := &mockGateway{chat: func(n int32, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`))
	}}
	startMockGateway(t, g)
	env := decodeEnv(t, handleExecute(execBody("mock-busy-session-2"), false))
	if env.OK || env.Error.HTTPStatus != 429 || env.Error.RetryAfterSeconds != 60 {
		t.Fatalf("got %+v", env.Error)
	}
	if g.chatHits.Load() != 2 {
		t.Fatalf("chat hits %d, want exactly one retry", g.chatHits.Load())
	}
}

func TestExecuteContextOverflowIs400(t *testing.T) {
	g := &mockGateway{chat: func(n int32, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":"40001","desc":"This model's maximum context length is 1048576 tokens"}`))
	}}
	startMockGateway(t, g)
	env := decodeEnv(t, handleExecute(execBody("mock-overflow-session"), false))
	if env.OK || env.Error.HTTPStatus != 400 {
		t.Fatalf("got %+v", env.Error)
	}
}

// A catalogue the gateway cannot serve right now must not turn into a local 502
// when another account already verified the model.
func TestExecuteCatalogueOutageFallsBackToUnion(t *testing.T) {
	g := &mockGateway{
		chat: func(n int32, w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(okChat))
		},
		models: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Header.Get("token") != "mock-down-session" {
				return false
			}
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			c.Close()
			return true
		},
	}
	startMockGateway(t, g)
	if _, err := fetchGatewayModels("mock-healthy-session", false); err != nil {
		t.Fatal(err)
	}
	env := decodeEnv(t, handleExecute(execBody("mock-down-session"), false))
	if !env.OK {
		t.Fatalf("catalogue outage still refused the turn: %+v", env.Error)
	}
}

// An expired catalogue answers at once and refreshes in the background.
func TestCatalogueStaleWhileRevalidate(t *testing.T) {
	release := make(chan struct{})
	var slow atomic.Bool
	g := &mockGateway{
		chat: func(int32, http.ResponseWriter, *http.Request) {},
		models: func(w http.ResponseWriter, r *http.Request) bool {
			if slow.Load() {
				<-release
			}
			return false
		},
	}
	startMockGateway(t, g)
	if _, err := fetchGatewayModels("mock-swr-session", false); err != nil {
		t.Fatal(err)
	}
	e := accountCatalogCache("mock-swr-session")
	e.mu.Lock()
	e.at = time.Now().Add(-2 * catalogueFreshFor)
	e.mu.Unlock()
	slow.Store(true)

	start := time.Now()
	models, err := fetchGatewayModels("mock-swr-session", false)
	if err != nil || len(models) != 1 {
		t.Fatalf("%v %d", err, len(models))
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("stale catalogue blocked the turn for %s", d)
	}
	// A second turn during the refresh must not start another one.
	_, _ = fetchGatewayModels("mock-swr-session", false)
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		e.mu.Lock()
		done := !e.refreshing && time.Since(e.at) < time.Minute
		e.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh never completed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if g.modelsHits.Load() != 2 {
		t.Fatalf("models hits %d, want 2 (initial + one background refresh)", g.modelsHits.Load())
	}
}

var _ = bytes.NewReader
var _ = tls.VersionTLS12
