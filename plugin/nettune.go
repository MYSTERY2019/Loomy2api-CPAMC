package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
)

// tlsHandshakeTimeout bounds one handshake attempt. Measured from the VPS a good
// handshake takes ~0.5s; the bad ones never finish, so waiting longer only adds
// dead time before the redial.
var tlsHandshakeTimeout = 5 * time.Second

// preWriteRetries is how many extra attempts a request gets when it failed before
// a single byte of it reached the gateway (dial or TLS handshake). Nothing was
// sent, so nothing was billed and a redial is always safe.
const preWriteRetries = 2

// preWriteBackoff is the pause before each redial; tests shorten it.
var preWriteBackoff = 300 * time.Millisecond

type preWriteRetry struct {
	base     http.RoundTripper
	attempts int
}

func (p preWriteRetry) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err, connected := p.try(req)
	for i := 1; err != nil && i <= p.attempts && !connected && retryableBeforeWrite(err); i++ {
		if req.Context().Err() != nil {
			return nil, err
		}
		r := req
		if req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				return nil, err
			}
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return nil, err
			}
			r = req.Clone(req.Context())
			r.Body = body
		}
		select {
		case <-req.Context().Done():
			return nil, err
		case <-time.After(preWriteBackoff * time.Duration(i)):
		}
		logEvent("warn", "net", fmt.Sprintf("连接网关失败（第 %d 次），请求尚未发出，立即重连", i), truncate(err.Error(), 300))
		resp, err, connected = p.try(r)
	}
	return resp, err
}

// try runs one attempt and reports whether a usable connection was ever handed
// to the request. Until then not one byte of the request can have been written,
// whatever the error text says (a dropped handshake surfaces as a bare "EOF").
func (p preWriteRetry) try(req *http.Request) (*http.Response, error, bool) {
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	resp, err := p.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	return resp, err, connected.Load()
}

// retryableBeforeWrite excludes only the caller's own cancellation; every other
// failure before a connection existed is the network's.
func retryableBeforeWrite(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// isPreWriteError reports failures that happen before the request is written:
// the TCP dial and the TLS handshake. Anything later (a reset mid-body, a timeout
// awaiting headers) may already have reached the model and is never replayed.
func isPreWriteError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var rh tls.RecordHeaderError
	if errors.As(err, &rh) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "TLS handshake timeout") ||
		(strings.Contains(msg, "tls:") && strings.Contains(msg, "handshake")) ||
		strings.Contains(msg, "EOF during handshake")
}

// headerWaitFor is how long a chat turn may wait for the gateway's response
// headers. The gateway only answers once the model starts, and prompt
// processing grows with the prompt: on 2026-12-07, 19 turns with ~300k-token
// prompts were cut at a flat 150s. CPA's pre-first-token keep-alive keeps the
// client connection warm meanwhile.
func headerWaitFor(payloadBytes int) time.Duration {
	switch {
	case payloadBytes < 256<<10:
		return 150 * time.Second
	case payloadBytes < 1<<20:
		return 210 * time.Second
	default:
		return 300 * time.Second
	}
}

// doWithHeaderWait sends req and gives up once wait passes without response
// headers. cancel must cancel req's context; it is the only way to stop a
// blocked client.Do.
func doWithHeaderWait(client *http.Client, req *http.Request, cancel context.CancelFunc, wait time.Duration) (*http.Response, error) {
	var fired atomic.Bool
	timer := time.AfterFunc(wait, func() {
		fired.Store(true)
		cancel()
	})
	resp, err := client.Do(req)
	timer.Stop()
	if fired.Load() {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, fmt.Errorf("timeout awaiting response headers after %s", wait)
	}
	return resp, err
}

// upstreamBusy recognises the gateway's own overload answer ("模型服务当前繁忙").
// It is cluster-wide backpressure, not an account problem: measured on
// 2026-12-23, a ~120k-token prompt got it on every account within 3-6s while
// small prompts passed. It earns one backoff retry on the same account and
// then a 60s cooldown (busyError), never a spread across credentials.
func upstreamBusy(status int, msg []byte) bool {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return false
	}
	s := strings.ToLower(string(msg))
	return strings.Contains(s, "繁忙") || strings.Contains(s, `\u7e41\u5fd9`) || strings.Contains(s, "server is busy") || strings.Contains(s, "overloaded")
}

// busyRetryDelay is the pause before retrying a busy answer; tests shorten it.
// 5s lets a short admission peak pass without queuing behind it for a minute.
var busyRetryDelay = 5 * time.Second

// modelUnavailable recognises a model-level outage answer ("该模型服务暂时不可用",
// no_provider_error). It fails the same way on every account, so switching
// credentials cannot help and would only burn quota.
func modelUnavailable(status int, msg []byte) bool {
	if status != http.StatusServiceUnavailable {
		return false
	}
	s := strings.ToLower(string(msg))
	return strings.Contains(s, "no_provider_error") || strings.Contains(s, "暂时不可用") || strings.Contains(s, "no provider")
}

// isContextTooLong recognises a prompt the model cannot take. That is a property
// of the request, so it must reach the caller as a 400: as a 429 or 502 CPA
// would cool down or rotate a healthy account for it.
func isContextTooLong(desc string) bool {
	l := strings.ToLower(desc)
	for _, k := range []string{"context length", "context_length", "maximum context", "context window", "too many tokens", "prompt is too long", "input is too long", "上下文"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}
