package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

// Conversation headers the official client sends on every chat call.
//
// The Electron path (llm-completion.js) sends ChatId / MsgId / TurnId /
// InvokeOrigin / X-Loomy-Request-Purpose; the opencode path sends
// x-session-affinity, which the gateway uses to keep one conversation on one
// backend (and so on one prefix cache). Without any of them every turn of a long
// harness session looks like a brand-new conversation to the gateway.
const (
	purposeChat       = "chat.message"
	chatIDHeader      = "ChatId"
	msgIDHeader       = "MsgId"
	turnIDHeader      = "TurnId"
	invokeOrigin      = "InvokeOrigin"
	affinityHeader    = "x-session-affinity"
	clientHeader      = "X-Loomy-Client"
	kernelHeader      = "X-Loomy-Kernel"
	clientValue       = "loomy-desktop/2.0.0"
	kernelValue       = "pi/1.4.0"
	sessionKeyMaxRead = 4096
)

// incomingSessionHeaders are client-supplied conversation ids, in priority order.
var incomingSessionHeaders = []string{
	"x-session-affinity", "x-session-id", "session_id", "session-id",
	"x-conversation-id", "conversation_id", "x-claude-code-session-id",
}

// conversationKey returns a stable key for the conversation a chat payload
// belongs to: a client-supplied session id when there is one, else the model
// plus the opening system and user messages (which a harness keeps fixed while
// it appends turns). Empty when nothing stable can be found.
func conversationKey(h http.Header, payload []byte) string {
	for _, name := range incomingSessionHeaders {
		if v := strings.TrimSpace(h.Get(name)); v != "" {
			return "h:" + v
		}
	}
	var probe struct {
		PromptCacheKey string `json:"prompt_cache_key"`
		User           string `json:"user"`
		Metadata       struct {
			SessionID string `json:"session_id"`
			UserID    string `json:"user_id"`
		} `json:"metadata"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(payload, &probe) != nil {
		return ""
	}
	switch {
	case probe.PromptCacheKey != "":
		return "k:" + probe.PromptCacheKey
	case probe.Metadata.SessionID != "":
		return "s:" + probe.Metadata.SessionID
	}
	var b strings.Builder
	sawUser := false
	for _, m := range probe.Messages {
		if m.Role != "system" && m.Role != "developer" && m.Role != "user" {
			continue
		}
		c := m.Content
		if len(c) > sessionKeyMaxRead {
			c = c[:sessionKeyMaxRead]
		}
		b.WriteString(m.Role)
		b.WriteByte(0)
		b.Write(c)
		b.WriteByte(0)
		if m.Role == "user" {
			sawUser = true
			break
		}
	}
	if !sawUser {
		return ""
	}
	return "m:" + b.String()
}

func keyHex(prefix, key string) string {
	sum := sha256.Sum256([]byte(prefix + "|" + key))
	return hex.EncodeToString(sum[:])
}

func hexUUID(h string) string {
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// setConversationHeaders adds the official chat-call headers. vision keeps the
// kb.vision purpose that image requests already need.
func setConversationHeaders(req *http.Request, incoming http.Header, payload []byte, vision bool) {
	if !vision {
		req.Header.Set(purposeHeader, purposeChat)
	}
	req.Header.Set(invokeOrigin, "user")
	req.Header.Set(clientHeader, clientValue)
	req.Header.Set(kernelHeader, kernelValue)
	msg := "msg-" + uuidish()
	req.Header.Set(msgIDHeader, msg)
	req.Header.Set(turnIDHeader, msg)
	key := conversationKey(incoming, payload)
	if key == "" {
		req.Header.Set(chatIDHeader, "chat-"+uuidish())
		return
	}
	req.Header.Set(chatIDHeader, "chat-"+hexUUID(keyHex("chat", key)))
	req.Header.Set(affinityHeader, "ses_"+keyHex("aff", key)[:26])
}
