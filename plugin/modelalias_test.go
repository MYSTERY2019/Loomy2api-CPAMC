package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func gm(id, typ string) gatewayModel { return gatewayModel{ID: id, Type: typ} }

func TestResolveChatModel(t *testing.T) {
	cat := []gatewayModel{gm("deepseek-v4.1-flash-1017", "chat"), gm("GLM-5.3-Flash", "chat"), gm("seedance-2-5", "image"), gm("seedance-2-0", "image")}
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"deepseek-v4.1-flash-1017", "deepseek-v4.1-flash-1017", true},
		{"DeepSeek-V4.1-Flash", "deepseek-v4.1-flash-1017", true},
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", true},
		{"glm-5.3-flash", "GLM-5.3-Flash", true},
		{"GLM-5.3-Flash", "GLM-5.3-Flash", true},
		{"seedance", "", false},     // image models never resolve as chat
		{"seedance-2-5", "", false}, // even by exact id
		{"DeepSeek-V4", "", false},  // prefix alone is not a match
		{"MiniMax-M3", "", false},
	}
	for _, c := range cases {
		m, ok := resolveChatModel(c.in, cat)
		if ok != c.ok || (ok && m.ID != c.want) {
			t.Errorf("%s: got %q %v, want %q %v", c.in, m.ID, ok, c.want, c.ok)
		}
	}
}

func TestResolveChatModelAmbiguousIsNoMatch(t *testing.T) {
	cat := []gatewayModel{gm("deepseek-v4.1-flash-1017", "chat"), gm("deepseek-v4.1-flash-1201", "chat")}
	if m, ok := resolveChatModel("DeepSeek-V4.1-Flash", cat); ok {
		t.Fatalf("ambiguous rename resolved to %s", m.ID)
	}
	// an exact id still wins over the ambiguity
	if m, ok := resolveChatModel("deepseek-v4.1-flash-1201", cat); !ok || m.ID != "deepseek-v4.1-flash-1201" {
		t.Fatalf("exact id lost: %s %v", m.ID, ok)
	}
}

func TestAliasEntriesOnlyWhenRenamed(t *testing.T) {
	renamed := []gatewayModel{{ID: "deepseek-v4.1-flash-1017", Type: "chat", Name: "DeepSeek V4.1 Flash(x2.0)", ContextLength: 1048576}}
	e := aliasEntries(renamed)
	if len(e) != 1 || e[0]["ID"] != modelPrefix+"DeepSeek-V4.1-Flash" || e[0]["ContextLength"] != int64(1048576) {
		t.Fatalf("alias entries %+v", e)
	}
	if e := aliasEntries([]gatewayModel{gm("DeepSeek-V4.1-Flash", "chat")}); len(e) != 0 {
		t.Fatalf("alias for a live id: %+v", e)
	}
	if e := aliasEntries([]gatewayModel{gm("GLM-5.3-Flash", "chat")}); len(e) != 0 {
		t.Fatalf("alias with no target: %+v", e)
	}
}

func TestModelsForAuthAdvertisesLegacyName(t *testing.T) {
	withCatalogServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"deepseek-v4.1-flash-1017","type":"chat"},{"id":"GLM-5.3-Flash"}]`))
	})
	storage, _ := json.Marshal(map[string]string{"type": providerKey, "session": "alias-models-session"})
	body, _ := json.Marshal(map[string]any{"AuthID": "a1", "StorageJSON": storage})
	raw := string(handleModelsForAuth(body))
	for _, want := range []string{`"lm/deepseek-v4.1-flash-1017"`, `"lm/DeepSeek-V4.1-Flash"`, `"lm/GLM-5.3-Flash"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
}

func TestExecuteLegacyNameReachesRenamedModel(t *testing.T) {
	var sent atomic.Value
	var chatHits atomic.Int32
	withCatalogServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, modelsPath):
			_, _ = w.Write([]byte(`[{"id":"deepseek-v4.1-flash-1017","type":"chat"}]`))
		case strings.HasSuffix(r.URL.Path, chatPath):
			chatHits.Add(1)
			b, _ := io.ReadAll(r.Body)
			sent.Store(string(b))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(okChat))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})
	env := decodeEnv(t, handleExecute(execBody("alias-exec-session"), false))
	if !env.OK {
		t.Fatalf("legacy name refused: %+v", env.Error)
	}
	got, _ := sent.Load().(string)
	if !strings.Contains(got, `"model":"deepseek-v4.1-flash-1017"`) {
		t.Fatalf("upstream got %s", got)
	}

	// a name that maps to nothing is still a local 404 and never reaches the gateway
	storage, _ := json.Marshal(map[string]string{"type": providerKey, "session": "alias-exec-session"})
	b, _ := json.Marshal(map[string]any{"AuthID": "a-x", "Model": "Nope-Model", "Payload": []byte(`{"model":"Nope-Model","messages":[]}`), "StorageJSON": storage})
	env = decodeEnv(t, handleExecute(b, false))
	if env.OK || env.Error.HTTPStatus != 404 || chatHits.Load() != 1 {
		t.Fatalf("unknown model: %+v hits=%d", env.Error, chatHits.Load())
	}
}
