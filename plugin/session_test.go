package main

import (
	"net/http"
	"strings"
	"testing"
)

func convReq(t *testing.T, h http.Header, body string, vision bool) http.Header {
	t.Helper()
	r, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	setConversationHeaders(r, h, []byte(body), vision)
	return r.Header
}

func TestConversationHeadersStableAcrossTurns(t *testing.T) {
	turn1 := `{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"hi"}]}`
	turn2 := `{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"hi"},{"role":"assistant","content":"yo"},{"role":"user","content":"again"}]}`
	a, b := convReq(t, nil, turn1, false), convReq(t, nil, turn2, false)
	if a.Get("ChatId") == "" || a.Get("ChatId") != b.Get("ChatId") {
		t.Fatalf("ChatId not stable: %q vs %q", a.Get("ChatId"), b.Get("ChatId"))
	}
	if a.Get("x-session-affinity") == "" || a.Get("x-session-affinity") != b.Get("x-session-affinity") {
		t.Fatalf("affinity not stable")
	}
	if a.Get("MsgId") == b.Get("MsgId") || a.Get("MsgId") != a.Get("TurnId") {
		t.Fatalf("MsgId should be per call and equal TurnId")
	}
	if a.Get("X-Loomy-Request-Purpose") != "chat.message" || a.Get("InvokeOrigin") != "user" {
		t.Fatalf("purpose/origin missing: %v", a)
	}
	if a.Get("X-Loomy-Client") != "loomy-desktop/2.0.0" || a.Get("X-Loomy-Kernel") != "pi/1.4.0" {
		t.Fatalf("client identity headers missing: %v", a)
	}
	if !strings.HasPrefix(a.Get("ChatId"), "chat-") || len(a.Get("ChatId")) != 41 {
		t.Fatalf("bad ChatId %q", a.Get("ChatId"))
	}
	other := convReq(t, nil, `{"messages":[{"role":"system","content":"S2"},{"role":"user","content":"hi"}]}`, false)
	if other.Get("ChatId") == a.Get("ChatId") {
		t.Fatal("different conversations share ChatId")
	}
}

func TestConversationHeadersPreferClientSession(t *testing.T) {
	h := http.Header{}
	h.Set("X-Session-Id", "abc")
	a := convReq(t, h, `{"messages":[{"role":"user","content":"1"}]}`, false)
	b := convReq(t, h, `{"messages":[{"role":"user","content":"2"}]}`, false)
	if a.Get("ChatId") != b.Get("ChatId") {
		t.Fatal("client session id should win over message hash")
	}
	k := convReq(t, nil, `{"prompt_cache_key":"k1","messages":[{"role":"user","content":"x"}]}`, false)
	k2 := convReq(t, nil, `{"prompt_cache_key":"k1","messages":[{"role":"user","content":"y"}]}`, false)
	if k.Get("ChatId") != k2.Get("ChatId") {
		t.Fatal("prompt_cache_key should key the conversation")
	}
}

func TestConversationHeadersVisionKeepsPurposeAndNoKey(t *testing.T) {
	r, _ := http.NewRequest(http.MethodPost, "http://x", nil)
	r.Header.Set("X-Loomy-Request-Purpose", "kb.vision")
	setConversationHeaders(r, nil, []byte(`{"messages":[]}`), true)
	if r.Header.Get("X-Loomy-Request-Purpose") != "kb.vision" {
		t.Fatal("vision purpose overwritten")
	}
	if r.Header.Get("ChatId") == "" || r.Header.Get("x-session-affinity") != "" {
		t.Fatal("no stable key: random ChatId and no affinity expected")
	}
}
