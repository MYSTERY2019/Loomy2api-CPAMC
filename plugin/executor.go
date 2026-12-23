package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// maxStreamDuration is the ceiling for one whole upstream turn, not a liveness
// check. Measured gateway speed is 25-40 tok/s, so a long answer or a long
// reasoning pass needs 12k-19k output tokens - well past 8 minutes. Cutting the
// turn there turned a slow success into a 502 (context deadline exceeded).
const maxStreamDuration = 30 * time.Minute

// firstEventTimeout bounds the wait for the first SSE event in the live-stream
// path, so a stalled upstream fails fast instead of hanging for maxStreamDuration.
const firstEventTimeout = 150 * time.Second

// streamIdleTimeout aborts a read that stops delivering bytes. Without it the only
// thing standing between a hung socket and a slow answer would be maxStreamDuration,
// which is why that ceiling had to stay short.
const streamIdleTimeout = 3 * time.Minute

type execRequest struct {
	AuthID       string
	Model        string
	Stream       bool
	Payload      []byte
	StorageJSON  []byte
	StreamID     string `json:"stream_id"`
	Format       string
	SourceFormat string
	Headers      http.Header
	Metadata     map[string]any
}

func handleExecute(body []byte, stream bool) []byte {
	var req execRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return errorEnvelope("bad_request", err.Error(), 400)
	}
	if isImageExecution(req) {
		return handleImageExecute(req, stream)
	}

	auth, err := parseAuthJSON(req.StorageJSON)
	if err != nil || auth.Session == "" {
		return errorEnvelope("invalid_auth", "selected auth has no session", 401)
	}

	rec := &reqRecord{
		TS:      time.Now().UnixMilli(),
		Account: maskPhone(auth.Phone),
		AuthID:  req.AuthID,
		Model:   strings.TrimPrefix(req.Model, modelPrefix),
		Stream:  stream,
		Status:  200,
	}
	started := time.Now()
	guardSession := auth.Session // the account that actually answered (hedging may move it)
	finish := func(status int, errMsg string) {
		if status == 200 {
			markGuardStale(guardSession)
		}
		rec.Status = status
		rec.Error = truncate(errMsg, 300)
		rec.MS = time.Since(started).Milliseconds()
		recordRequest(*rec)
	}

	// An open pool-wide breaker must not cause a fresh catalogue request either.
	if pauseRemaining() > 0 {
		if env, msg := guardBlock(auth.Session, rec.Model); env != nil {
			rec.Local = true
			finish(429, msg)
			return env
		}
	}

	// CPA's model.for_auth registration is account-bound. Recheck here too, since
	// the host can retain a static or stale registration until its next refresh.
	models, catalogErr := fetchGatewayModels(auth.Session, false)
	if catalogErr != nil {
		rec.Local = true
		var upstream *catalogRequestError
		if errors.As(catalogErr, &upstream) && (upstream.status == 401 || upstream.status == 403 || upstream.status == 429) {
			finish(upstream.status, "模型目录鉴权或上游限制")
			return upstreamHTTPError(upstream.status, []byte("model catalogue authentication or upstream limit"))
		}
		// The gateway was unreachable (no auth or business answer): another
		// account's verified catalogue is a better guide than refusing outright,
		// and the chat call itself will still reject an unsupported model.
		if union := cachedModelUnion(); !errors.As(catalogErr, &upstream) && len(union) > 0 {
			logEvent("warn", "models", "本账号模型目录暂不可达，按其他账号已验证的目录放行", truncate(catalogErr.Error(), 300))
			models = union
			rec.Local = false
		} else {
			finish(502, "无法确认当前账号支持的模型")
			return errorEnvelope("model_catalog_unavailable", "cannot verify selected account model catalogue", 502)
		}
	}
	requestedModel := rec.Model
	resolved, supported := resolveChatModel(requestedModel, models)
	vision := false
	if supported {
		if resolved.ID != requestedModel {
			noteAlias(requestedModel, resolved.ID)
			rec.Model = resolved.ID
		}
		// The catalogue's vision flag is a claim, not a measurement: when the
		// gateway has already dropped an image for this model, stop trusting it.
		vision = resolved.Capabilities.Vision && !visionDegraded(resolved.ID)
	}
	if !supported {
		rec.Local = true
		finish(404, "当前账号不支持此模型")
		return errorEnvelope("model_not_found", "selected account does not support this chat model", 404)
	}

	if env, msg := guardBlock(auth.Session, rec.Model); env != nil {
		rec.Local = true
		finish(429, msg)
		return env
	}

	chatBody := applyDefaultEffort(stripModelPrefix(normalizeChatPayload(req.Payload, vision)))
	if rec.Model != requestedModel {
		chatBody = setPayloadModel(chatBody, rec.Model)
	}
	// An operator pin beats the automatic fallback: some backends only ever accept
	// the tag form, and spending a refused request first is wasteful.
	if prefersImageTag(rec.Model) {
		if tagged, ok := rewriteImagesToTags(chatBody); ok {
			chatBody = tagged
		}
	}
	payload := escapeNonASCII(chatBody)
	ctx, cancel := context.WithTimeout(context.Background(), maxStreamDuration)
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway(chatPath), bytes.NewReader(payload))
	if err != nil {
		cancel()
		finish(500, err.Error())
		return errorEnvelope("bad_request", err.Error(), 500)
	}
	upReq.Header.Set("Content-Type", "application/json")
	if stream {
		upReq.Header.Set("Accept", "text/event-stream")
	} else {
		upReq.Header.Set("Accept", "application/json")
	}
	setAuthHeaders(upReq, auth.Session)
	// An image only reaches the model on the vision route: measured on loomyad, the
	// same body without this header is answered from text alone (the image is
	// replaced by a "[IMAGE: … not readable by this text-only model]" note and the
	// prompt grows by ~40 tokens instead of ~145).
	imageRequest := hasImagePart(chatBody)
	if imageRequest {
		upReq.Header.Set(purposeHeader, purposeVision)
	}
	setConversationHeaders(upReq, req.Headers, req.Payload, imageRequest)

	// Text turns go through the hedged dispatcher (hedge.go). Image turns keep the
	// single-account path below: their tag-form retry is tied to one account.
	if hc := currentConfig(); !imageRequest && hc.HedgeMax > 0 {
		cancel() // upReq is only a header template from here on
		headerWait := headerWaitFor(len(payload))
		firstWait := firstEventTimeout
		if headerWait > firstWait {
			firstWait = headerWait
		}
		live := stream && req.StreamID != "" && hc.StreamMode == "live"
		onLoser := func(a *attemptResult) {
			r := reqRecord{TS: a.sentAt.UnixMilli(), Account: maskPhone(a.acct.phone), AuthID: a.acct.authID, Model: rec.Model, Stream: stream, MS: time.Since(a.sentAt).Milliseconds()}
			switch {
			case a.ok() || errors.Is(a.err, context.Canceled):
				r.Status, r.Error = 499, "抢跑落选，已取消"
			case a.err != nil:
				r.Status, r.Error = 502, truncate(a.err.Error(), 300)
			case a.bizCode != "":
				r.Status, r.Error = businessStatus(a.bizCode, a.bizDesc), truncate(a.bizCode+" "+a.bizDesc, 300)
			default:
				r.Status, r.Error = a.status, truncate(string(a.msg), 300)
			}
			recordRequest(r)
		}
		primary := hedgeAcct{session: auth.Session, phone: auth.Phone, authID: req.AuthID}
		win, fail := raceChat(primary, hedgePlan{
			tmpl: upReq, payload: payload, model: rec.Model,
			headerWait: headerWait, peek: live, firstWait: firstWait,
			delay: hc.HedgeDelay, maxExtra: hc.HedgeMax,
		}, onLoser)
		if win == nil {
			rec.Account, rec.AuthID = maskPhone(fail.acct.phone), fail.acct.authID
			switch {
			case fail.err != nil:
				finish(502, fail.err.Error())
				return errorEnvelope("upstream_error", fail.err.Error(), 502)
			case fail.bizCode != "":
				if isRiskRejection(0, fail.bizCode, fail.bizDesc) {
					noteRisk(rec.Account, fail.bizCode+" "+fail.bizDesc)
				}
				finish(businessStatus(fail.bizCode, fail.bizDesc), fail.bizCode+" "+fail.bizDesc)
				return businessError(fail.bizCode, fail.bizDesc)
			}
			env := upstreamHTTPError(fail.status, fail.msg)
			if upstreamBusy(fail.status, fail.msg) {
				env = busyError(fail.status, fail.msg)
			}
			if code, _ := appErr(fail.msg); isRiskRejection(fail.status, code, string(fail.msg)) {
				noteRisk(rec.Account, string(fail.msg))
			}
			finish(fail.status, string(fail.msg))
			return env
		}
		if win.acct.session != auth.Session {
			guardSession = win.acct.session
			rec.Account, rec.AuthID = maskPhone(win.acct.phone), win.acct.authID
			logEvent("info", "chat", fmt.Sprintf("%s 由 %s 接手作答（%.0fs 出首字）", rec.Model, rec.Account, time.Since(started).Seconds()), "")
		}
		if win.reader != nil {
			rec.TTFB = time.Since(started).Milliseconds()
			goSafe("stream-pump", func() {
				defer win.cancel()
				defer win.resp.Body.Close()
				status, errMsg := pumpStream(req.StreamID, win.first, win.reader, rec, win.idle)
				finish(status, errMsg)
			})
			return okEnvelope(map[string]any{"headers": map[string][]string{"content-type": {"text/event-stream"}}})
		}
		return bufferedReply(win.resp, win.cancel, rec, stream, finish)
	}

	// Both modes are bounded by ctx (maxStreamDuration) plus idleWatch, so a client
	// timeout here could only ever be the smaller, wrong bound.
	client := httpClient(0)
	headerWait := headerWaitFor(len(payload))
	resp, err := doWithHeaderWait(client, upReq, cancel, headerWait)
	if err != nil {
		cancel()
		finish(502, err.Error())
		return errorEnvelope("upstream_error", err.Error(), 502)
	}

	busyRetried := false
	for attempt := 0; ; attempt++ {
		if resp.StatusCode < 400 {
			break
		}
		// The envelope is small, but read a little more than a status line so the
		// image-shape refusal can be recognised reliably.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		// "模型服务当前繁忙" is the gateway shedding load, answered in well under a
		// second and before any work: one short wait usually clears it, where
		// handing it to CPA would cool a healthy account for a minute.
		if !busyRetried && upstreamBusy(resp.StatusCode, msg) {
			busyRetried = true
			select {
			case <-ctx.Done():
			case <-time.After(busyRetryDelay):
				if retried, sendErr := sendTagged(client, ctx, cancel, headerWait, payload, upReq); sendErr == nil {
					resp = retried
					logEvent("info", "chat", rec.Model+" 上游繁忙，等待后重发一次", "")
					continue
				}
			}
		}
		// First-party backends reject the native image part with an opaque 400 while
		// accepting the same bytes as an <image_base64> tag. Retry once (a second
		// billed request, hence only on a real refusal) before handing the caller an
		// error it cannot act on.
		if attempt == 0 && currentConfig().ImageTagRetry && imageFormatRefusal(resp.StatusCode, msg) {
			if tagged, ok := rewriteImagesToTags(chatBody); ok {
				if retried, sendErr := sendTagged(client, ctx, cancel, headerWait, tagged, upReq); sendErr == nil {
					chatBody = tagged
					resp = retried
					logEvent("info", "vision", rec.Model+" 原生图片形态被上游拒绝，已按 <image_base64> 标记重发一次", "")
					continue
				}
			}
		}
		cancel()
		env := upstreamHTTPError(resp.StatusCode, msg)
		if upstreamBusy(resp.StatusCode, msg) {
			env = busyError(resp.StatusCode, msg)
		}
		code, _ := appErr(msg)
		if isRiskRejection(resp.StatusCode, code, string(msg)) {
			noteRisk(rec.Account, string(msg))
		}
		finish(resp.StatusCode, string(msg))
		return env
	}

	isSSE := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "event-stream")
	if stream && isSSE && req.StreamID != "" && currentConfig().StreamMode == "live" {
		// Peek the first event synchronously so business errors still map to a
		// proper HTTP status (and CPA cooldown) before we commit to streaming.
		idle := newIdleWatch(streamIdleTimeout, func() { resp.Body.Close() })
		reader := bufio.NewReaderSize(progressReader{r: resp.Body, w: idle}, 64*1024)
		type sseRead struct {
			data []byte
			err  error
		}
		firstCh := make(chan sseRead, 1)
		firstWait := firstEventTimeout
		if headerWait > firstWait {
			firstWait = headerWait
		}
		go func() { d, e := readSSEEvent(reader); firstCh <- sseRead{d, e} }()
		var first []byte
		var errFirst error
		select {
		case r := <-firstCh:
			first, errFirst = r.data, r.err
		case <-time.After(firstWait):
			idle.stop()
			resp.Body.Close()
			cancel()
			finish(502, "upstream first event timeout")
			return errorEnvelope("upstream_error", "upstream stream stalled: no event within "+firstWait.String(), 502)
		}
		if errFirst != nil && len(first) == 0 {
			idle.stop()
			resp.Body.Close()
			cancel()
			finish(502, "empty upstream stream: "+errFirst.Error())
			return errorEnvelope("upstream_error", "empty upstream stream", 502)
		}
		if code, desc := appErr(sseData(first)); code != "" {
			if isRiskRejection(0, code, desc) {
				noteRisk(rec.Account, code+" "+desc)
			}
			idle.stop()
			resp.Body.Close()
			cancel()
			finish(businessStatus(code, desc), code+" "+desc)
			return businessError(code, desc)
		}
		rec.TTFB = time.Since(started).Milliseconds()
		goSafe("stream-pump", func() {
			defer cancel()
			defer resp.Body.Close()
			status, errMsg := pumpStream(req.StreamID, first, reader, rec, idle)
			finish(status, errMsg)
		})
		return okEnvelope(map[string]any{"headers": map[string][]string{"content-type": {"text/event-stream"}}})
	}

	return bufferedReply(resp, cancel, rec, stream, finish)
}

// bufferedReply reads a whole upstream reply (JSON, or SSE when live streaming
// is off or unavailable) and hands it to the host in one envelope.
func bufferedReply(resp *http.Response, cancel context.CancelFunc, rec *reqRecord, stream bool, finish func(int, string)) []byte {
	started := time.UnixMilli(rec.TS)
	defer cancel()
	defer resp.Body.Close()
	idle := newIdleWatch(streamIdleTimeout, func() { resp.Body.Close() })
	defer idle.stop()
	raw, err := io.ReadAll(io.LimitReader(progressReader{r: resp.Body, w: idle}, 32<<20))
	if err != nil {
		msg := err.Error()
		if idle.fired() {
			msg = "upstream read stalled: no bytes within " + streamIdleTimeout.String()
		}
		finish(502, msg)
		return errorEnvelope("read_error", msg, 502)
	}
	rec.TTFB = time.Since(started).Milliseconds()
	if code, desc := appErr(firstJSON(raw)); code != "" {
		if isRiskRejection(0, code, desc) {
			noteRisk(rec.Account, code+" "+desc)
		}
		finish(businessStatus(code, desc), code+" "+desc)
		return businessError(code, desc)
	}
	rec.PromptTokens, rec.CompletionTokens = usageFrom(raw)
	// A buffered body carries the whole transcript, so the degradation marker is
	// visible here for both the JSON and the buffered-SSE fallback.
	observeVisionMarker(raw, rec.Model)

	if !stream {
		finish(200, "")
		return okEnvelope(map[string]any{
			"Payload": raw,
			"Headers": map[string][]string{"content-type": {contentType(resp)}},
		})
	}
	// buffered fallback (stream-mode: buffered, or host without stream_id)
	chunks := make([]map[string]any, 0, 16)
	for _, part := range splitSSE(raw) {
		chunks = append(chunks, map[string]any{"Payload": part})
	}
	finish(200, "")
	return okEnvelope(map[string]any{
		"headers": map[string][]string{"content-type": {"text/event-stream"}},
		"chunks":  chunks,
	})
}

// sendTagged repeats the request with the <image_base64> form of the same body,
// reusing the headers of the original request (the session token lives there).
func sendTagged(client *http.Client, ctx context.Context, cancel context.CancelFunc, wait time.Duration, body []byte, tmpl *http.Request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway(chatPath), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = tmpl.Header.Clone()
	return doWithHeaderWait(client, req, cancel, wait)
}

// busyError hands a still-busy gateway back to CPA with a 60s cooldown. The
// overload is cluster-wide (all accounts 429 together), so a long-enough pause
// on the credential keeps the next request from immediately retrying into the
// same saturated backend.
func busyError(status int, msg []byte) []byte {
	text := strings.TrimSpace(string(msg))
	if code, desc := appErr(msg); code != "" {
		text = code + " " + desc
	}
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: "upstream_busy", Message: text, HTTPStatus: status, RetryAfterSeconds: 60}})
	return raw
}

// pumpStream forwards SSE events to the host one by one.
func pumpStream(streamID string, first []byte, reader *bufio.Reader, rec *reqRecord, idle *idleWatch) (int, string) {
	defer idle.stop()
	emit := func(ev []byte) error {
		_, err := callHost("host.stream.emit", map[string]any{"stream_id": streamID, "payload": ev})
		return err
	}
	closeStream := func(errMsg string, status int) {
		payload := map[string]any{"stream_id": streamID}
		if errMsg != "" {
			payload["error"] = errMsg
			payload["error_detail"] = envelopeError{Code: "upstream_stream_error", Message: errMsg, HTTPStatus: status}
		}
		_, _ = callHost("host.stream.close", payload)
	}
	ev := first
	var tail []byte
	for {
		if len(bytes.TrimSpace(ev)) > 0 {
			data := sseData(ev)
			if p, c := usageFrom(data); p > 0 || c > 0 {
				rec.PromptTokens, rec.CompletionTokens = p, c
			}
			// Content deltas can split the marker, so scan a rolling tail instead of
			// the individual event.
			tail = append(tail, data...)
			if len(tail) > 4096 {
				tail = append([]byte(nil), tail[len(tail)-4096:]...)
			}
			observeVisionMarker(tail, rec.Model)
			if err := emit(ev); err != nil {
				return 499, "client closed: " + err.Error()
			}
		}
		next, err := readSSEEvent(reader)
		if err != nil {
			if len(bytes.TrimSpace(next)) > 0 {
				_ = emit(next)
			}
			if errors.Is(err, io.EOF) {
				closeStream("", 0)
				return 200, ""
			}
			if idle.fired() {
				msg := "upstream stream idle: no bytes within " + streamIdleTimeout.String()
				closeStream(msg, 502)
				return 502, msg
			}
			closeStream(err.Error(), 502)
			return 502, "stream interrupted: " + err.Error()
		}
		ev = next
	}
}

// idleWatch aborts an upstream read once it stops delivering bytes. It is what
// keeps maxStreamDuration free to be generous: a dead socket still dies in
// streamIdleTimeout, and only a turn that keeps producing tokens may use the
// whole ceiling.
type idleWatch struct {
	timer *time.Timer
	d     time.Duration
	hit   atomic.Bool
}

func newIdleWatch(d time.Duration, abort func()) *idleWatch {
	w := &idleWatch{d: d}
	w.timer = time.AfterFunc(d, func() {
		w.hit.Store(true)
		abort()
	})
	return w
}

func (w *idleWatch) touch() { w.timer.Reset(w.d) }
func (w *idleWatch) stop()  { w.timer.Stop() }
func (w *idleWatch) fired() bool {
	return w.hit.Load()
}

// progressReader refreshes an idleWatch whenever the upstream actually hands over
// bytes, so waiting is measured against evidence of life rather than the clock.
type progressReader struct {
	r io.Reader
	w *idleWatch
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.w.touch()
	}
	return n, err
}

// readSSEEvent reads one "\n\n"-terminated event (tolerating \r\n) and returns
// it normalised with a trailing blank line.
func readSSEEvent(r *bufio.Reader) ([]byte, error) {
	var buf bytes.Buffer
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimRight(line, "\r\n")
			if len(trimmed) == 0 {
				if buf.Len() > 0 {
					buf.WriteByte('\n')
					return buf.Bytes(), nil
				}
			} else {
				buf.Write(trimmed)
				buf.WriteByte('\n')
			}
		}
		if err != nil {
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			return buf.Bytes(), err
		}
	}
}

// sseData extracts the joined data: payload of one event (or the raw bytes if
// the "event" is actually a bare JSON body).
func sseData(ev []byte) []byte {
	t := bytes.TrimSpace(ev)
	if len(t) > 0 && t[0] == '{' {
		return t
	}
	var out [][]byte
	for _, line := range bytes.Split(ev, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) {
			out = append(out, bytes.TrimSpace(line[5:]))
		}
	}
	return bytes.Join(out, []byte("\n"))
}

func firstJSON(raw []byte) []byte {
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && t[0] == '{' {
		return t
	}
	parts := splitSSE(raw)
	if len(parts) > 0 {
		return sseData(parts[0])
	}
	return nil
}

func usageFrom(raw []byte) (int64, int64) {
	if !bytes.Contains(raw, []byte(`"usage"`)) {
		return 0, 0
	}
	var p struct {
		Usage *struct {
			Prompt     int64 `json:"prompt_tokens"`
			Completion int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	t := bytes.TrimSpace(raw)
	if len(t) > 0 && t[0] == '{' {
		if json.Unmarshal(t, &p) == nil && p.Usage != nil {
			return p.Usage.Prompt, p.Usage.Completion
		}
		return 0, 0
	}
	// buffered SSE: last event carrying usage wins
	var pr, co int64
	for _, part := range splitSSE(raw) {
		if a, b := usageFrom(sseData(part)); a > 0 || b > 0 {
			pr, co = a, b
		}
	}
	return pr, co
}

func upstreamHTTPError(status int, msg []byte) []byte {
	text := strings.TrimSpace(string(msg))
	if code, desc := appErr(msg); code != "" {
		text = code + " " + desc
	}
	switch {
	case status == http.StatusForbidden:
		// risk control, not an expired session: let CPA cool the account down
		// instead of triggering a re-login (which would add more traffic)
		return errorEnvelope("risk_blocked", text, status)
	case status == http.StatusUnauthorized:
		return errorEnvelope("auth_failed", text, status)
	case status == http.StatusTooManyRequests:
		raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: "rate_limited", Message: text, HTTPStatus: 429, RetryAfterSeconds: 60}})
		return raw
	default:
		return errorEnvelope("upstream_error", text, status)
	}
}

// businessStatus maps gateway business codes to the HTTP status CPA acts on:
// 401 → credential refresh/cooldown, 429 → rotate to the next account.
func businessStatus(code, desc string) int {
	if isAuthCode(code) {
		return http.StatusUnauthorized
	}
	if isContextTooLong(desc) {
		return http.StatusBadRequest
	}
	if strings.Contains(desc, "积分") || strings.Contains(desc, "余额") || strings.Contains(desc, "额度") ||
		strings.Contains(desc, "频繁") || strings.Contains(strings.ToLower(desc), "limit") {
		return http.StatusTooManyRequests
	}
	return http.StatusBadGateway
}

func businessError(code, desc string) []byte {
	status := businessStatus(code, desc)
	e := &envelopeError{Code: "upstream_" + code, Message: fmt.Sprintf("loomy %s: %s", code, desc), HTTPStatus: status}
	if status == http.StatusTooManyRequests {
		e.RetryAfterSeconds = 600
	}
	raw, _ := json.Marshal(envelope{OK: false, Error: e})
	return raw
}

// applyDefaultEffort injects reasoning_effort when the client did not set one.
// Configured with plugins.configs.loomy.default-reasoning-effort; empty means
// the gateway decides. A client that already sent reasoning_effort or a
// thinking block always wins.
func applyDefaultEffort(raw []byte) []byte {
	effort := strings.ToLower(strings.TrimSpace(currentConfig().DefaultEffort))
	if effort == "" {
		return raw
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return raw
	}
	if _, ok := fields["reasoning_effort"]; ok {
		return raw
	}
	if _, ok := fields["thinking"]; ok {
		return raw
	}
	encoded, err := json.Marshal(effort)
	if err != nil {
		return raw
	}
	fields["reasoning_effort"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// stripModelPrefix removes the "lm/" routing prefix from the payload model.
// Only "model" is touched.
func stripModelPrefix(raw []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return raw
	}
	modelRaw, ok := fields["model"]
	if !ok {
		return raw
	}
	var model string
	if err := json.Unmarshal(modelRaw, &model); err != nil || !strings.HasPrefix(model, modelPrefix) {
		return raw
	}
	bare, _ := json.Marshal(strings.TrimPrefix(model, modelPrefix))
	fields["model"] = bare
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// escapeNonASCII rewrites raw UTF-8 into \uXXXX escapes. The Loomy gateway
// answers 400 "请求参数错误" for raw multibyte characters in the JSON body.
// Non-ASCII bytes only legally appear inside JSON strings, so this is safe.
func escapeNonASCII(in []byte) []byte {
	ascii := true
	for _, b := range in {
		if b >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return in
	}
	var out bytes.Buffer
	out.Grow(len(in) * 2)
	for i := 0; i < len(in); {
		if in[i] < 0x80 {
			out.WriteByte(in[i])
			i++
			continue
		}
		r, size := utf8.DecodeRune(in[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			out.WriteString(`\ufffd`)
			continue
		}
		if r > 0xFFFF {
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, "\\u%04x\\u%04x", hi, lo)
		} else {
			fmt.Fprintf(&out, "\\u%04x", r)
		}
	}
	return out.Bytes()
}

func splitSSE(raw []byte) [][]byte {
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	parts := bytes.Split(raw, []byte("\n\n"))
	out := make([][]byte, 0, len(parts))
	for _, part := range parts {
		if len(bytes.TrimSpace(part)) == 0 {
			continue
		}
		out = append(out, append(append([]byte{}, part...), '\n', '\n'))
	}
	if len(out) == 0 && len(bytes.TrimSpace(raw)) > 0 {
		out = append(out, raw)
	}
	return out
}

func contentType(resp *http.Response) string {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		return ct
	}
	return "application/json"
}
