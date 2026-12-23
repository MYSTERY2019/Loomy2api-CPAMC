# 单一源码树与发版规则（2026-11-20 立）

## 唯一源码树

    GitHub MYSTERY2019/Loomy2api-CPAMC main    ← v1.0.12 起源码与发版的唯一真值；六平台产物由 GitHub Actions release.yml 构建
    /home/ubuntu/loomy-build-vision    ← 旧的本机编译树（历史）；部署机只做备份、替换 .so、重启验证
    /home/ubuntu/loomy-verify.deprecated-20261120  ← 已废弃，不要再改、不要再部署

## 为什么立这条

2026-11-18～20 期间，两个 DSH 会话各用一棵源码树编译同一个插件，而部署是**整文件替换**
`plugins/linux/arm64/loomy-v*.so`。后发版的一方会把前一方的补丁整片覆盖——v1.0.7 的超时补丁
就是这样被 v1.0.8 冲掉的，排查方向也被带偏了一整天。

## 发版流程

1. 只改本仓库；改完必须过：`go vet ./... && go test -count=1 ./...`
2. 编译：`go build -buildmode=c-shared -trimpath -o build/loomy-<ver>-arm64.so .`（build/ 不入库）
3. 改 `plugin/main.go` 的 `pluginVer`，写 CHANGELOG，提交并打 tag `vX.Y.Z`
4. 备份并部署：
       BK=$HOME/cliproxy/plugin-backups/release-$(date +%Y%m%d%H%M%S)
       mkdir -p $BK && cp $HOME/cliproxy/config.yaml $BK/
       mv $HOME/cliproxy/plugins/linux/arm64/loomy-v*.so $BK/   # 旧件归档
       install -m0755 build/loomy-<ver>-arm64.so $HOME/cliproxy/plugins/linux/arm64/loomy-v<ver>.so
       sudo systemctl restart cliproxy
5. 验证：`journalctl -u cliproxy` 或 cliproxy.err.log 出现
   `plugin registered plugin_id=loomy ... version=<ver>`

## 版本号规则

一个 tag 只对应一次真实发布。调试、试错一律用 `build/` 下的临时文件名，
不要为每次尝试递增版本号——2026-11-20 当天曾一路编到 1.0.12，纯属返工噪声。

## 当前生产状态（2026-12-23 18:25 UTC+8）

- 部署：`loomy-v1.0.12.so`（tag `v1.0.12`，commit `a010f8e`，GitHub Release `loomy_1.0.12_linux_arm64.zip` 的 `loomy.so`，sha256 `74ef66d2ed3c…`）
- 部署时间：2026-12-23 18:23:55 CST，`sudo systemctl restart cliproxy`；加载自 `.shadow/cliproxy-plugin-loomy-74ef66d2….so`
- CPA 配置：`plugins.configs.loomy.stream-mode: live`、`enabled: true`、`routing.retry.request-retry: 0`、`requests.streaming.send-keepalive-before-ft: true`、`routing.session-affinity: true`
- 回滚基线：`$HOME/cliproxy/plugin-backups/release-20261223102355/`（`loomy-v1.0.11.so` + 当时的 config.yaml）
- v1.0.12 行为默认值：`hedge-max: 0`（默认关闭跨账号对冲/抢跑，可显式 `hedge-max: 1..5` 开启）；繁忙 429/503 同账号退避 5 秒重试 1 次，`Retry-After: 60`；模型级 503 `no_provider_error` 不换号；对话头带 `X-Loomy-Client: loomy-desktop/2.0.0` / `X-Loomy-Kernel: pi/1.4.0`
- 时间上限：插件 `maxStreamDuration` 30 分钟 + `streamIdleTimeout` 3 分钟空闲守卫；客户端 DSH `streamIdleTimeoutMs: 1800000`
- 已知上游特性：`loomyad.xunfei.cn` 同一模型响应耗时 2～90 秒波动；2026-12-23 实测上游集群 `iflytek-spark-loomy-2` 繁忙时对大上下文（~12 万 token）全账号 3~6 秒回 429「模型服务当前繁忙」，缓存命中 99.7% 的大请求首字仍要 20~64 秒；HTTP/2 常挂死，故强制 1.1
