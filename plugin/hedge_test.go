package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// hedgeServer answers per session: "slow" never answers in time, "busy" sheds
// load, "bad" rejects the body, anything else streams one event at once.
func hedgeServer(t *testing.T) (*httptest.Server, *sync.Map) {
	hits := &sync.Map{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := r.Header.Get("token")
		n, _ := hits.LoadOrStore(s, new(int))
		*(n.(*int))++
		switch s {
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		case "busy":
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"code":"10001","message":"模型服务当前繁忙"}`))
			return
		case "bad":
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid body"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok-" + s + "\"}}]}\n\n"))
	}))
	t.Cleanup(srv.Close)
	cfgMu.Lock()
	old := cfg
	cfg.BaseURL = srv.URL
	cfgMu.Unlock()
	t.Cleanup(func() { cfgMu.Lock(); cfg = old; cfgMu.Unlock() })
	return srv, hits
}

func withCandidates(t *testing.T, sessions ...string) {
	old := hedgeCandidates
	hedgeCandidates = func(primary hedgeAcct, model string) []hedgeAcct {
		out := []hedgeAcct{}
		for _, s := range sessions {
			out = append(out, hedgeAcct{session: s, phone: "1380000" + s, authID: s})
		}
		return out
	}
	t.Cleanup(func() { hedgeCandidates = old })
}

func plan(delay time.Duration) hedgePlan {
	tmpl, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	tmpl.Header.Set("Content-Type", "application/json")
	return hedgePlan{tmpl: tmpl, payload: []byte(`{}`), model: "m", headerWait: 3 * time.Second,
		peek: true, firstWait: 3 * time.Second, delay: delay, maxExtra: 2}
}

type loserLog struct {
	mu sync.Mutex
	rs []*attemptResult
}

func (l *loserLog) add(a *attemptResult) { l.mu.Lock(); l.rs = append(l.rs, a); l.mu.Unlock() }
func (l *loserLog) n() int               { l.mu.Lock(); defer l.mu.Unlock(); return len(l.rs) }

func TestHedgeRacesSlowAccount(t *testing.T) {
	hedgeServer(t)
	withCandidates(t, "fast")
	var losers loserLog
	start := time.Now()
	win, fail := raceChat(hedgeAcct{session: "slow"}, plan(150*time.Millisecond), losers.add)
	if win == nil {
		t.Fatalf("no winner: %+v", fail)
	}
	defer win.release()
	if win.acct.session != "fast" || !strings.Contains(string(win.first), "ok-fast") {
		t.Fatalf("winner %q first %q", win.acct.session, win.first)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s, hedge did not fire", d)
	}
	deadline := time.Now().Add(2 * time.Second)
	for losers.n() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if losers.n() != 1 {
		t.Fatalf("slow attempt not logged as loser (%d)", losers.n())
	}
}

// A cluster-wide busy answer ("模型服务当前繁忙") must not be spread to another
// account: every account gets the same refusal, and re-sending a large prompt
// only adds load to the saturated backend.
func TestHedgeBusyDoesNotFailOverToOtherAccount(t *testing.T) {
	_, hits := hedgeServer(t)
	withCandidates(t, "fast")
	old := busyRetryDelay
	busyRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { busyRetryDelay = old })
	win, fail := raceChat(hedgeAcct{session: "busy"}, plan(30*time.Second), nil)
	if win != nil {
		win.release()
		t.Fatal("a cluster-wide busy answer must not be answered by another account")
	}
	if fail == nil || fail.status != 503 {
		t.Fatalf("want the busy 503 back, got %+v", fail)
	}
	if _, ok := hits.Load("fast"); ok {
		t.Fatal("busy answer was sent to another account")
	}
	n, _ := hits.Load("busy")
	if got := *(n.(*int)); got != 2 {
		t.Fatalf("busy account tried %d times, want 2 (initial + one backoff retry)", got)
	}
}

func TestDefaultHedgeIsOff(t *testing.T) {
	if defaultHedgeMax != 0 {
		t.Fatalf("defaultHedgeMax = %d, want 0", defaultHedgeMax)
	}
	saved := currentConfig()
	t.Cleanup(func() { cfgMu.Lock(); cfg = saved; cfgMu.Unlock() })

	parseConfig([]byte(`{"config_yaml":""}`))
	if c := currentConfig(); c.HedgeMax != 0 {
		t.Fatalf("default config enables hedging: hedge-max=%d", c.HedgeMax)
	}
	env, _ := json.Marshal(map[string]any{"config_yaml": []byte("hedge-max: 1\nhedge-delay-seconds: 20\n")})
	parseConfig(env)
	if c := currentConfig(); c.HedgeMax != 1 || c.HedgeDelay != 20*time.Second {
		t.Fatalf("opt-in config ignored: hedge-max=%d delay=%s", c.HedgeMax, c.HedgeDelay)
	}
}

func TestHedgeDoesNotSpreadBadRequest(t *testing.T) {
	_, hits := hedgeServer(t)
	withCandidates(t, "fast")
	win, fail := raceChat(hedgeAcct{session: "bad"}, plan(30*time.Second), nil)
	if win != nil {
		win.release()
		t.Fatal("a 400 must not be answered by another account")
	}
	if fail == nil || fail.status != 400 {
		t.Fatalf("want the 400 back, got %+v", fail)
	}
	if _, ok := hits.Load("fast"); ok {
		t.Fatal("request-shaped error was sent to another account")
	}
}

func TestHedgeNoCandidatesBusyRetriesOnce(t *testing.T) {
	_, hits := hedgeServer(t)
	withCandidates(t)
	old := busyRetryDelay
	busyRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { busyRetryDelay = old })
	win, fail := raceChat(hedgeAcct{session: "busy"}, plan(30*time.Second), nil)
	if win != nil {
		win.release()
		t.Fatal("busy upstream cannot win")
	}
	if fail == nil || fail.status != 503 {
		t.Fatalf("want 503 back, got %+v", fail)
	}
	n, _ := hits.Load("busy")
	if got := *(n.(*int)); got != 2 {
		t.Fatalf("busy account tried %d times, want 2", got)
	}
}
