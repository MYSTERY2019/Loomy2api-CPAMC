package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Hedged chat dispatch.
//
// Measured on loomyad (2026-12-10): time to first byte for the same request
// swings from under a minute to over five minutes depending on which account
// (and which backend queue) it lands on, and a stuck request gives no sign of
// life until the header wait runs out. The prefix cache is shared across
// accounts (an account that never saw a prompt still reported cached tokens),
// so moving a turn to another account costs no cache.
//
// So instead of waiting out one account, a chat turn that has produced nothing
// after hedgeDelay is also sent on another healthy account, and whichever
// answers first is used; the others are cancelled. A transport failure, a
// timeout or an account-level refusal moves the turn to the next account
// instead of handing a 502 back to CPA.
//
// Never hedged, and never failed over:
//   - the gateway's "模型服务当前繁忙" 429/503. Measured on 2026-12-23: a
//     ~120k-token prompt got that answer from iflytek-spark-loomy-2 on all four
//     accounts within 3-6s, while small prompts passed, and a large turn that
//     did get a slot still took 20-64s to first token. It is cluster-wide
//     admission backpressure, not an account problem, so another account gets
//     the same refusal. The turn is retried once on the same account after
//     busyRetryDelay and then handed back as a 429 with a 60s cooldown.
//   - model-level 503 "该模型服务暂时不可用" (no_provider_error): the same
//     model fails on every account, so moving the turn cannot help either.
//   - risk-control rejections (spreading them would get more accounts flagged)
//     and request-shaped errors such as 400 (every account would refuse the
//     same body).
//
// Default off (defaultHedgeMax = 0): CPA's own rotation already moves a failed
// turn to another credential, and the parallel race only multiplied load while
// the gateway was saturated. Opt in with hedge-max / hedge-delay-seconds.

const (
	defaultHedgeDelay = 60 * time.Second
	defaultHedgeMax   = 0
	hedgeCandidateTTL = 20 * time.Second
)

type hedgeAcct struct {
	session string
	phone   string
	authID  string
}

// attemptResult is one upstream try. Exactly one of three shapes:
// ok (resp != nil), upstream refusal (status/bizCode set), transport failure (err).
type attemptResult struct {
	id     int
	acct   hedgeAcct
	resp   *http.Response
	cancel context.CancelFunc
	sentAt time.Time

	// live-stream peek (only when peek was requested and the reply is SSE)
	reader *bufio.Reader
	idle   *idleWatch
	first  []byte

	status  int
	msg     []byte
	bizCode string
	bizDesc string
	err     error
}

func (a *attemptResult) ok() bool { return a.resp != nil }

// release frees everything an attempt holds. Safe on any shape.
func (a *attemptResult) release() {
	if a.idle != nil {
		a.idle.stop()
	}
	if a.resp != nil {
		a.resp.Body.Close()
	}
	if a.cancel != nil {
		a.cancel()
	}
}

// failureText is what the request log shows for a failed attempt.
func (a *attemptResult) failureText() string {
	switch {
	case a.err != nil:
		return a.err.Error()
	case a.bizCode != "":
		return a.bizCode + " " + a.bizDesc
	default:
		return string(a.msg)
	}
}

// retryElsewhere reports whether another account could plausibly answer.
func (a *attemptResult) retryElsewhere() bool {
	if a.err != nil {
		return true
	}
	// Cluster-wide backpressure and a model-level outage answer every account
	// the same way; sending the same large payload to another credential only
	// adds load to the already saturated backend.
	if a.busy() || modelUnavailable(a.status, a.msg) {
		return false
	}
	if a.bizCode != "" {
		if isRiskRejection(0, a.bizCode, a.bizDesc) || isContextTooLong(a.bizDesc) {
			return false
		}
		if isAuthCode(a.bizCode) {
			return true
		}
		s := businessStatus(a.bizCode, a.bizDesc)
		return s == 401 || s == 403 || s == 429 || s >= 500
	}
	code, desc := appErr(a.msg)
	if isRiskRejection(a.status, code, string(a.msg)) || isContextTooLong(desc) || isContextTooLong(string(a.msg)) {
		return false
	}
	switch {
	case a.status == 401 || a.status == 403 || a.status == 408 || a.status == 429:
		return true
	case a.status >= 500:
		return true
	}
	return false
}

func (a *attemptResult) busy() bool {
	return a.err == nil && a.bizCode == "" && upstreamBusy(a.status, a.msg)
}

// runAttempt sends payload on one account. When peek is set and the reply is a
// stream, it also waits for the first event so that a stream that opens and
// then says nothing (or opens with a business error) counts as a failure here,
// where another account can still take over.
func runAttempt(ctx context.Context, cancel context.CancelFunc, tmpl *http.Request, payload []byte, acct hedgeAcct, headerWait time.Duration, peek bool, firstWait time.Duration) *attemptResult {
	res := &attemptResult{acct: acct, cancel: cancel, sentAt: time.Now()}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway(chatPath), bytes.NewReader(payload))
	if err != nil {
		res.err = err
		cancel()
		return res
	}
	req.Header = tmpl.Header.Clone()
	setAuthHeaders(req, acct.session)
	resp, err := doWithHeaderWait(httpClient(0), req, cancel, headerWait)
	if err != nil {
		res.err = err
		cancel()
		return res
	}
	if resp.StatusCode >= 400 {
		res.status = resp.StatusCode
		res.msg, _ = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel()
		return res
	}
	isSSE := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "event-stream")
	if !peek || !isSSE {
		res.resp = resp
		return res
	}
	idle := newIdleWatch(streamIdleTimeout, func() { resp.Body.Close() })
	reader := bufio.NewReaderSize(progressReader{r: resp.Body, w: idle}, 64*1024)
	type sseRead struct {
		data []byte
		err  error
	}
	firstCh := make(chan sseRead, 1)
	go func() { d, e := readSSEEvent(reader); firstCh <- sseRead{d, e} }()
	var r sseRead
	select {
	case r = <-firstCh:
	case <-time.After(firstWait):
		idle.stop()
		resp.Body.Close()
		cancel()
		res.err = fmt.Errorf("upstream stream stalled: no event within %s", firstWait)
		return res
	case <-ctx.Done():
		idle.stop()
		resp.Body.Close()
		res.err = ctx.Err()
		return res
	}
	if r.err != nil && len(r.data) == 0 {
		idle.stop()
		resp.Body.Close()
		cancel()
		res.err = fmt.Errorf("empty upstream stream: %v", r.err)
		return res
	}
	if code, desc := appErr(sseData(r.data)); code != "" {
		idle.stop()
		resp.Body.Close()
		cancel()
		res.bizCode, res.bizDesc = code, desc
		return res
	}
	res.resp, res.reader, res.idle, res.first = resp, reader, idle, r.data
	return res
}

// hedgeCandidates lists other loomy accounts that could take this turn right
// now, in random order so parallel hedges spread over the pool.
var (
	hedgeCacheMu  sync.Mutex
	hedgeCacheAt  time.Time
	hedgeCacheAll []hedgeAcct
)

var listHedgeAccounts = func() []hedgeAcct {
	hedgeCacheMu.Lock()
	defer hedgeCacheMu.Unlock()
	if time.Since(hedgeCacheAt) < hedgeCandidateTTL && hedgeCacheAll != nil {
		return append([]hedgeAcct(nil), hedgeCacheAll...)
	}
	files, err := loomyFiles()
	if err != nil {
		return nil
	}
	now := time.Now()
	out := make([]hedgeAcct, 0, len(files))
	for _, f := range files {
		if f.Disabled || f.Unavailable || now.Before(f.NextRetryAfter) {
			continue
		}
		auth, _, _, err := getLoomyAuth(f.AuthIndex)
		if err != nil || auth.Session == "" {
			continue
		}
		id := f.ID
		if id == "" {
			id = auth.Phone
		}
		out = append(out, hedgeAcct{session: auth.Session, phone: auth.Phone, authID: id})
	}
	hedgeCacheAll, hedgeCacheAt = out, now
	return append([]hedgeAcct(nil), out...)
}

var hedgeCandidates = func(primary hedgeAcct, model string) []hedgeAcct {
	all := listHedgeAccounts()
	out := make([]hedgeAcct, 0, len(all))
	for _, a := range all {
		if a.session == primary.session || (a.phone != "" && a.phone == primary.phone) {
			continue
		}
		if env, _ := guardBlock(a.session, model); env != nil {
			continue
		}
		if models, err := fetchGatewayModels(a.session, false); err == nil {
			if _, ok := resolveChatModel(model, models); !ok {
				continue
			}
		}
		out = append(out, a)
	}
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

type hedgePlan struct {
	tmpl       *http.Request
	payload    []byte
	model      string
	headerWait time.Duration
	peek       bool
	firstWait  time.Duration
	delay      time.Duration // 0 = only fail over, never race
	maxExtra   int
}

// raceChat runs the turn on primary and, as described above, on up to maxExtra
// other accounts. It returns the winning attempt, or the most telling failure
// when none succeeded. onLoser is called (possibly later, from another
// goroutine) for every other attempt, for the request log.
func raceChat(primary hedgeAcct, p hedgePlan, onLoser func(*attemptResult)) (winner *attemptResult, failed *attemptResult) {
	results := make(chan *attemptResult, p.maxExtra+2)
	var candMu sync.Mutex
	var cands []hedgeAcct
	candReady := make(chan struct{})
	listCandidates := hedgeCandidates
	goSafe("hedge-candidates", func() {
		c := listCandidates(primary, p.model)
		candMu.Lock()
		cands = c
		candMu.Unlock()
		close(candReady)
	})

	inFlight := 0
	launched := 0
	cancels := map[int]context.CancelFunc{}
	launch := func(a hedgeAcct, why string) {
		ctx, cancel := context.WithTimeout(context.Background(), maxStreamDuration)
		id := len(cancels)
		cancels[id] = cancel
		inFlight++
		launched++
		if launched > 1 {
			verb := "换号"
			if a.session == primary.session {
				verb = "重试"
			}
			logEvent("info", "chat", fmt.Sprintf("%s %s%s：%s", p.model, verb, why, maskPhone(a.phone)), "")
		}
		goSafe("hedge-attempt", func() {
			r := runAttempt(ctx, cancel, p.tmpl, p.payload, a, p.headerWait, p.peek, p.firstWait)
			r.id = id
			results <- r
		})
	}
	nextCandidate := func() (hedgeAcct, bool) {
		<-candReady
		candMu.Lock()
		defer candMu.Unlock()
		if len(cands) == 0 {
			return hedgeAcct{}, false
		}
		a := cands[0]
		cands = cands[1:]
		return a, true
	}

	launch(primary, "")
	var timer <-chan time.Time
	if p.delay > 0 && p.maxExtra > 0 {
		timer = time.After(p.delay)
	}
	busyRetried := false
	var busyAcct hedgeAcct
	var busyTimer <-chan time.Time
	var lastFail *attemptResult

	for inFlight > 0 || busyTimer != nil {
		select {
		case r := <-results:
			inFlight--
			if r.ok() {
				winner = r
				break
			}
			if lastFail == nil || r.err == nil {
				if lastFail != nil && onLoser != nil {
					onLoser(lastFail)
				}
				lastFail = r // a real upstream answer explains more than a timeout
			} else if onLoser != nil {
				onLoser(r)
			}
			// Gateway overload ("模型服务当前繁忙") is shared by every account.
			// Wait out the short backoff and retry ONCE on the same account; if
			// it is still busy, hand the 429 back instead of spreading it
			// across the pool.
			if r.busy() {
				if !busyRetried && inFlight == 0 {
					busyRetried = true
					busyAcct = r.acct
					busyTimer = time.After(busyRetryDelay)
					continue
				}
				if !busyRetried {
					continue // let the other in-flight attempt settle first
				}
				winner = nil
				failed = r
				break
			}
			if !r.retryElsewhere() {
				winner = nil
				failed = r
				break
			}
			if launched-1 < p.maxExtra {
				if a, ok := nextCandidate(); ok {
					launch(a, "（"+truncate(r.failureText(), 60)+"）")
					continue
				}
			}
			continue
		case <-timer:
			timer = nil
			if launched-1 < p.maxExtra {
				if a, ok := nextCandidate(); ok {
					launch(a, fmt.Sprintf("抢跑（%s 无回应）", p.delay))
				}
			}
			if launched-1 < p.maxExtra {
				timer = time.After(p.delay)
			}
			continue
		case <-busyTimer:
			busyTimer = nil
			launch(busyAcct, "（繁忙重试）")
			continue
		}
		break
	}

	// Whatever is still running lost: cancel it and log it once it unwinds.
	if inFlight > 0 {
		pending := inFlight
		for id, c := range cancels {
			if winner != nil && id == winner.id {
				continue // cancelling the winner's context would kill its stream
			}
			c()
		}
		goSafe("hedge-drain", func() {
			for i := 0; i < pending; i++ {
				r := <-results
				r.release()
				if onLoser != nil {
					onLoser(r)
				}
			}
		})
	}
	if winner == nil && failed == nil {
		failed = lastFail
	} else if lastFail != nil && lastFail != failed && onLoser != nil {
		onLoser(lastFail)
	}
	return winner, failed
}
