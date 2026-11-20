# 单一源码树与发版规则（2026-11-20 立）

## 唯一源码树

    /home/ubuntu/loomy-build-vision    ← 只在这里改、只在这里编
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

## 当前生产状态（2026-11-21 05:44 UTC+8）

- 部署：`loomy-v1.0.10.so`（本仓库 main `9ec5faf`，**tag 尚未打**）
- CPA 配置：`plugins.configs.loomy.stream-mode: buffered`（**本次刻意不改**）、`routing.retry.request-retry: 1`
- 回滚基线：`$HOME/cliproxy/plugin-backups/release-20261120214426/`（v1.0.9 的 .so + 当时的 config.yaml）
- 时间上限：插件 `maxStreamDuration` 30 分钟 + `streamIdleTimeout` 3 分钟空闲守卫；客户端 DSH
  `streamIdleTimeoutMs` 同步抬到 `1800000`。buffered 下整轮收完才回字节，客户端上限小于插件上限
  就会先于插件报错——两者必须一起看
- 暂不改 live 的理由：live 走 `host.stream.emit` + `stream_id` 实时转发，2026-11-19/20 期间 `lm` 路由
  在这条路径上出现过「stream=true 长时间零字节、客户端转圈」。一次只动一个变量，先验超时再验 live
- 已知上游特性：`loomyad.xunfei.cn` 同一模型响应耗时 2～90 秒波动，偶发 429/503；HTTP/2 常挂死，故强制 1.1