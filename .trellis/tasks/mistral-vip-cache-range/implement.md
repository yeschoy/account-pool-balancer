# 实施清单
1. [x] config：常量、`IsMistralFamily`、`MistralFor`、VIP 块/规则/默认路由、Providers/ManagedPools、账号校验/ResolveProvider、CacheRange/MaxSessionsPerAccount 校验；config 测试。
2. [x] pool：族判断、VIP 独立绑定容量、持久化校验、MaxBoundSessions、Deprioritized；pool 测试。
3. [x] quota：族判断、按 provider 取块、工作区复用同 provider。
4. [x] server：proxy/admin/overview/detail/resources/transport/layout/request/registration 族改造；admin 设置 VIP 分支；cache-rate reset 白名单。
5. [x] 会话缓存率区间模块 + 改写钩子 + 日志字段 + 概览数据；单测与 mock HTTP 端到端（JSON/SSE、Chat/Responses、边界、隔离）。
6. [x] 前端：VIP 标签、族判断、设置区、概览面板、日志显示；Node 测试。
7. [x] 质量门禁：gofmt、go test ./...、-race、vet、build、node 测试；本地浏览器验证。
8. [x] spec（新增 `.trellis/spec/backend/mistral-vip.md`，更新 index）、docs、提交（不推送不部署，除非用户授权）。

本地验证（未部署）：go test ./...、-race（server/pool/config/quota）、vet、build 全绿；18 个 node web 测试通过；本地 mock 上游 + 浏览器验证 VIP 概览/设置保存重载/请求日志/原池隔离。
