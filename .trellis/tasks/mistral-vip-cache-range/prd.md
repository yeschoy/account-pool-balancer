# Mistral VIP 独立号池 + 会话缓存率区间

## 背景
大客户只用 GLM 5.3 / GLM 5.4（`zai-glm-5-3`、`zai-glm-5-3-flash`、`zai-glm-5-4`）经 Mistral 号池，真实缓存率偏低。用户要求：新顶部标签、独立管理的号池；按会话控制最近一段时间的缓存率（低于区间时上报虚拟缓存命中），同时做真实缓存改善。GLM 5.4 只有 Studio(API) Key 可调用，Vibe Key 返回 403/1912（见 6619ae8）。

## 需求
1. 新 provider `mistral-vip`（顶部标签「Mistral VIP」），复用 Mistral 全部请求/响应适配、额度、错误码处理；账号、分组、下游 Key、路由、错误/重试规则、额度轮询、统计、日志独立；按 `provider-onboarding.md` 完整交付。
2. 会话缓存率区间（默认关闭）：
   - 会话 = 下游带显式会话头（`X-Session-Id` 等既有识别）的同一会话；默认只处理显式会话。
   - 统计窗口默认 30 分钟（Mistral 官方未给缓存 TTL；实测 12/23 分钟间隔后曾零缓存）。
   - 窗口内此前已完成请求数 ≥ 指定次数（默认 5）且会话已过前 N 轮（默认 2）才介入。
   - 区间默认 80%–85%：把本次加入后窗口内上报缓存率低于下限时，把本次上报的 `cached_tokens` 补到恰好进入区间；单次上报占比不超过上限；真实值高于上限按真实上报。
   - 只改下游响应 usage 中的 cached_tokens（Chat `usage.prompt_tokens_details`、Responses `usage.input_tokens_details`），其他字节不变。
3. 真实缓存改善：VIP 默认严格粘性、绑定忙时等待原账号、较长绑定 TTL、每账号会话上限、近期“绑定命中却掉缓存”账号对新会话降权，已有会话不迁移。
4. 管理面板：真实 vs 上报缓存率、补贴成本、会话列表（不显示原始会话值）。

## 约束 / 不做
- 上报缓存永不低于真实值；prompt/completion/total tokens 保持真实；cached ≤ prompt。
- 号池内部统计、额度、请求日志一律记真实值；日志额外记录上报值与差价。
- 不删历史、不全局共用缓存键、不发付费预热请求。
- 不改原 Mistral 池行为；Mistral 注册机仍只给原池入号。
- 不部署（需用户另行授权）。

## 验收
- 本地：gofmt；`go test ./...`；`go test -race ./...`；`go vet ./...`；`go build ./cmd/odb`；Node web 测试。
- Mock HTTP：VIP 会话多轮 JSON/SSE，区间生效/不生效边界、上报 ≥ 真实、其他字节不变；原 Mistral 池同场景零改动。
- 本地浏览器：VIP 标签可见，设置保存/刷新/重启后保留，面板显示，跨池隔离。
