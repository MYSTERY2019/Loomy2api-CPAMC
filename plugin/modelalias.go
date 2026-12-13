package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"sync"
)

// legacyModelIDs are names clients were configured with before the gateway
// renamed the model. Loomy renamed DeepSeek-V4.1-Flash to
// deepseek-v4.1-flash-1017 around 2026-12-07; clients still sending the old
// name got a local 404, and CPA then cooled every account for that model.
var legacyModelIDs = []string{"DeepSeek-V4.1-Flash"}

// versionSuffix is the dated build tag the gateway appends ("-1017").
var versionSuffix = regexp.MustCompile(`-\d{3,8}$`)

// resolveChatModel finds the catalogue chat model a requested id stands for:
// the exact id, else the same id in another case, else the one model whose id
// is the requested name plus a version tag. Ambiguity resolves to nothing, so
// a request never lands on a model the client did not mean.
func resolveChatModel(requested string, models []gatewayModel) (gatewayModel, bool) {
	isChat := func(m gatewayModel) bool { return !strings.EqualFold(m.Type, "image") }
	for _, m := range models {
		if m.ID == requested && isChat(m) {
			return m, true
		}
	}
	var hit gatewayModel
	n := 0
	for _, m := range models {
		if isChat(m) && strings.EqualFold(m.ID, requested) {
			hit, n = m, n+1
		}
	}
	if n == 1 {
		return hit, true
	}
	n = 0
	for _, m := range models {
		if isChat(m) && versionSuffix.MatchString(m.ID) && strings.EqualFold(versionSuffix.ReplaceAllString(m.ID, ""), requested) {
			hit, n = m, n+1
		}
	}
	return hit, n == 1
}

// aliasEntries registers each legacy name the live catalogue no longer lists
// but can still serve, so CPA routes the old name to this provider.
func aliasEntries(models []gatewayModel) []map[string]any {
	var out []map[string]any
	for _, old := range legacyModelIDs {
		m, ok := resolveChatModel(old, models)
		if !ok || m.ID == old {
			continue
		}
		e := modelEntry(old, m.ContextLength, m.Capabilities.Vision, m.Name, m.ReasoningEfforts...)
		e["Name"] = old
		out = append(out, e)
	}
	return out
}

var aliasNoted sync.Map

// noteAlias logs each old→new mapping once per process.
func noteAlias(requested, resolved string) {
	if _, seen := aliasNoted.LoadOrStore(requested+"\x00"+resolved, true); !seen {
		logEvent("info", "models", "模型 "+requested+" 已按别名转到 "+resolved, "")
	}
}

// setPayloadModel rewrites the body's model to the gateway's id.
func setPayloadModel(raw []byte, model string) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return raw
	}
	if _, ok := fields["model"]; !ok {
		return raw
	}
	enc, _ := json.Marshal(model)
	fields["model"] = enc
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}
