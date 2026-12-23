# Changelog

## v1.0.12 - 2026-12-23

Production 实测（2026-12-23）：Loomy 网关把上游集群 `iflytek-spark-loomy-2` 的过载直接透传成 HTTP 429「模型服务当前繁忙」。VPS 直连 4 个账号实测：~525KB（约 12 万 token）的 prompt 全部在 3~6 秒被 429 拒绝，而小/中 prompt 正常；能排进队列的 10 万+ token 请求即使缓存命中 99.7%，首字仍需 20~64 秒。这是集群容量/排队问题，不是账号额度或单号被封。

v1.0.11 的对冲（hedging）恰好在最坏时刻放大了拥塞：429 零退避连换 3 个号、末尾再重试主号（一次失败打 4 份大 payload），随后 CPA 又按 429 轮换 4 个凭证，客户端侧失败率在晚高峰达到 67.6%。

### Reliability
- **默认关闭跨账号对冲（hedge-max 默认 0）**：上游繁忙是集群级拒绝，换号没有收益；需要时仍可显式设 `hedge-max: 1..5` 开启。显式开启时，繁忙 429 也不再换号。
- **繁忙 429 改为「原账号退避 5 秒后最多重试 1 次」**：重试后仍繁忙立即把 429 交还 CPA（不再有第二层换号循环），Retry-After 从 10s 提到 60s，避免短时间内反复打满上游。
- **模型级 503（no_provider_error「该模型服务暂时不可用」）不换号**：所有账号看到的是同一个模型故障。
- **补齐 2.0 客户端身份头**：`X-Loomy-Client: loomy-desktop/2.0.0`、`X-Loomy-Kernel: pi/1.4.0`（低风险对齐，不改动风控相关凭证）。

## v1.0.11 - 2026-12-10

- 模型别名：上游把 DeepSeek-V4.1-Flash 改名为 deepseek-v4.1-flash-1017 后，旧名不再本地 404（会连带冷却账号），自动转到新 id；也会在 /v1/models 里继续列出旧名。规则：精确 id → 大小写不同 → 去掉版本尾号（如 -1017）后唯一匹配；有歧义时不转。

Measured on production (requests.jsonl, 2026-11-23 to 12-07): median prompt ~290k
tokens, median first-token wait 22.7s; failures were mostly TLS handshake timeouts
(23), header waits cut at 150s (19) and the gateway's own "模型服务当前繁忙" 429 (31).

### Latency
- **TLS handshake back to 5s, with an automatic redial.** The 20s set in 1.0.9
  contradicted its own comment. A failed dial or handshake is now retried up to twice
  in the plugin (nothing was written, so nothing was billed); detection uses
  `httptrace.GotConn`, so a dropped handshake that surfaces as a bare `EOF` counts too.
- **One shared transport.** Every client used its own connection pool, so a warm
  connection opened by a catalogue call could not serve a chat turn.
- **Catalogue refresh no longer blocks a turn.** An expired (30 min) but verified
  catalogue answers at once and refreshes in the background.

### Reliability
- **Header wait scales with the prompt:** 150s under 256 KiB, 210s under 1 MiB,
  300s above. The first-event wait follows. Pair with CPA
  `requests.streaming.send-keepalive-before-ft` so clients stay connected.
- **Gateway overload is retried once** after 2s on the same account. If it is still
  busy the caller gets 429 with a 10s cooldown instead of 60s: the overload is shared
  by every account.
- **Context overflow is a 400.** It previously fell through to 502 (or to 429 when the
  text contained "limit"), so CPA rotated or cooled healthy accounts for it.
- **Catalogue outage falls back to other accounts' verified catalogues** instead of a
  local 502 "无法确认当前账号支持的模型".

## v1.0.10 - 2026-11-21

### Reliability
- **A slow turn no longer dies at 8 minutes.** `maxStreamDuration` bounds one whole
  upstream turn, and at the gateway's measured 25–40 tok/s an answer of 12k–19k
  output tokens needs more than the old 480s. The cap therefore arrived mid-answer
  as `context deadline exceeded` (502) on exactly the turns that were working. The
  ceiling is now 30 minutes.
- **Liveness is a separate check again.** `streamIdleTimeout` (3 minutes) aborts a
  read that stops delivering bytes, in both the live and the buffered path, so the
  generous ceiling cannot hand a hung socket a 30-minute slot. That hang was the
  reason the ceiling was cut to 8 minutes in v1.0.9.
- Non-stream turns now share the streaming bound. The separate 300s client timeout
  made a non-stream call stricter than a streaming one while the context was already
  the real limit; both now rely on the context plus the idle watch.
- The first-event stall reports its real 150s instead of the stale 60s.

## v1.0.8 - 2026-11-20

### Reliability
- **TLS handshake timeout cut from 15s to 5s.** The gateway's handshake fails
  intermittently — roughly 2% of requests, and in bursts where three or four accounts
  fail at once. With a 15s per-attempt timeout a burst stalled a turn for ~45s before
  the host rotated to a healthy account (measured: 15.2s + 15.2s + 15.2s, then a 2.1s
  success). 5s bounds the same burst at ~15s and stays two orders of magnitude above
  the normal handshake time on the same host (~0.5s), so healthy requests are
  unaffected.

## v1.0.7 - 2026-11-20

### Vision
- **`lm/*` image turns now reach the model.** The gateway routes each request by its
  business-purpose header, `X-Loomy-Request-Purpose`. Without it, an inline image is
  replaced by a `[IMAGE: base64-encoded — not readable by this text-only model]` note
  and the turn is answered from text alone — which is why every `lm/*` model looked
  blind while the same picture worked through another provider. The plugin now sends
  `kb.vision` whenever the request body carries an inline image.
  Measured on `DeepSeek-V4.1-Flash` with one 512px JPEG: `prompt_tokens` 63 → 168, the
  model reads the code in the picture, first token in ~2s instead of ~80s.
- Unsupported part types are normalised before a request is spent: an `input_image`
  part (the Responses-API spelling) is rewritten to the classic `image_url` shape.
  Measured against `iflytek-spark-loomy-2`, that part type alone answers the opaque
  `400 请求有误`. Empty user text becomes `[空消息]`, a `tool` message without
  `tool_call_id` is dropped, and a non-`data:` image URL becomes a note instead of a
  guaranteed 400.
- Added the `<image_base64>` tag form other Loomy gateways fall back to: when a 400
  carries the image-shape refusal, the same body is retried once in tag form
  (`image-tag-retry`, default on), and `image-tag-models` pins chosen models to it.
  That retry is a second billed request, so it only runs on a real refusal.
- If the upstream still degrades an image, the model is remembered for the life of the
  process and later turns send a note instead of another wasted upload (`vision` event
  in the panel).

### Notes
- Image turns are declared under the `kb.vision` purpose — the same one the official
  desktop client uses for its own image analysis, so billing follows the vendor's
  existing split rather than inventing a new path.
- Recommended host config for interactive clients: `stream-mode: live`. With
  `buffered`, tokens are collected upstream and released when the turn finishes, which
  reads as "stuck, then a wall of text".

## v1.0.6 - 2026-11-17

### Reliability
- `lm/*` requests no longer answer `502 model_catalog_unavailable` when the
  upstream model catalogue cannot be refreshed. A catalogue that verified before
  keeps routing for a 60s grace window (`staleCatalogueGrace`), so a burst of TLS
  handshake timeouts or gateway 5xx answers no longer breaks requests for a model
  the account already supports. Auth (401/403) and rate-limit (429) answers still
  surface, and a cold cache still fails closed.
- The verified catalogue is reused for 30 minutes instead of 10
  (`catalogueFreshFor`), cutting catalogue refreshes - and the exposure to the
  gateway's intermittent TLS failures - by roughly two thirds.
- Tests cover both sides: a chat is forwarded when the catalogue refresh answers
  502 while that account's cache is warm, and the cold-cache path still fails
  closed with `model_catalog_unavailable`.

## v1.0.5 - 2026-11-15

- Per-account points are cached and shown in the console overview.
- Upstream points timeouts no longer surface as account errors.
- `verify-prod.sh` falls back to a real BASE_URL.
