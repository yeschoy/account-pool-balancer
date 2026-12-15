# 项目工作约定

本文件补充上级 `AGENTS.md` 的 Trellis 和通用约定。

## 新增号池：完整交付门禁（用户明确要求，2026-11-08）

每新增一个号池，必须按 `.trellis/spec/backend/provider-onboarding.md` 完整验收，不能只接上推理、验证一个额度接口或写了文档就宣称接入完成。以 TokenHarbor 的完整管理能力为基线：账号管理/批量导入、分组和凭据隔离、额度刷新与持久化/展示、完整独立路由参数、错误规则、重试规则、日志与诊断、默认模型测试，以及前后端保存/刷新往返和跨池隔离验证。

- 新池的设置入口必须能看见、能修改、能保存、重载后保留并实际生效；包括选号、会话/粘性/TTL、并发/RPM和等待、账号尝试上限、健康、超时、请求体/模型缓存、轮询/刷新、错误处理与重试规则等，不只做字段或占位UI。
- 上游不支持的额度/协议/付费语义必须明确标为不支持或未知并说明原因，不能把可获取的数据长期硬编码为未知，也不能为了“功能齐全”放出无效参数或伪造余额。
- 交付报告区分“接口已验证”“已接入刷新和UI”“已提交”“已部署”“已验收”。未接入或未部署的部分必须显式列出；任何一项缺失都不得称为完整交付。

## 部署任务（开始前必读）

先读 `docs/ovh-deployment.md`，特别是“后续部署执行约定”。当前 OVH 旧工作树不是运行镜像的构建源码，禁止直接在旧目录 `docker compose up --build`。

- 普通部署、小修复不新建 Trellis 任务；不要把部署变成临时部署系统建设。
- 固定走“一次预检 → 构建 → 备份切换 → 一次验收”，合并只读检查，复用已验证流程；不重复设计多套一次性脚本。
- 目标版本已运行且验收通过时，不无故重建或重启。只改文档也不重新部署。
- **防止账号池整体断连**：必须保留 `ai-internal` 上的 `opendesign-balancer` 兼容别名；以线上 Compose 为基础仅覆盖 image，禁止用遗漏网络别名、healthcheck、资源参数的裸 `docker run` 替代。部署后必须从 `new-api` 容器分别验证 `http://account-pool-balancer:8790/healthz` 和 `http://opendesign-balancer:8790/healthz`，两者均成功才算入口验收通过；宿主机/公网200不够。没有 `Config.Healthcheck` 不得声称 Docker healthy。事故与恢复步骤见 `docs/ovh-deployment.md` 的2026-11-08内网别名故障记录。
- 保留旧镜像、必要的数据备份和健康/版本核验，不以提速为由省略安全边界；不覆盖在线配置、不强制抹平分叉、不擅自开启新功能。
- 缓存命中、无异常的单服务部署目标为 2–5 分钟，不是硬性 SLA。超过 5 分钟主动说明卡点，不能盲目等待或跳过保护措施。
- 服务上线并验收通过后立即告知用户；补文档、提交记录不应拖延上线反馈。
- 分别记录构建、切换、健康确认和验收时间；不要将整个操作时长或健康检查等待时间误报为停机时间。
- 凭证不回显、不写入脚本/日志/Git；**构建/部署产物及时清理**（用户明确要求，2026-12-16）：验收通过并反馈后，清理本次新增的 release 构建源副本（线上 bothpools 等未入库的生产独有改动仍保留运行基线发布目录）、服务器 `/tmp` 的构建日志/上传补丁/临时脚本、本地临时 worktree 与测试文件；保留正式数据备份、回退镜像、运行镜像、部署记录与 Trellis 记录。清理前核对绝对路径，不触碰线上数据；仍需保留的临时产物登记在 `_tmp_artifacts.md`。

## 50X AI 注册机

控制台新增 `50X AI` 顶部标签（`pool='x50'`），侧栏为「50X 注册机」与「50X 注册设置」。已实现独立推理号池及注册机批量入池/已入池隐藏、50X范围的推理代理批量重置、注册日志右下角浮层。推理合同见 `docs/x50-pool.md` 与 `.trellis/spec/backend/x50.md`，历史注册证据不是当前赠金保证。注册代码在 `internal/x50reg`（HTTP 流程）、`internal/x50signupstore`（存储）、`internal/server/x50_registration.go`（runner + API）、`internal/server/web/x50.js`（前端）；接线改动在 `app.js` 的 `POOLS`/`X50_PAGES`/`isX50` 与 `index.html` 的导航、标签、`/assets/x50.js`。注册验收与历史边界见 `docs/x50reg.md`；账号CRUD/路由/规则/额度/日志沿用通用管理页。推理配置 `Config.X50` 与注册设置/代理存储分离。

后台注册任务必须挂在服务级 context（`Server.x50BaseCtx()`）上，不能继承 `r.Context()`——否则 handler 返回即取消任务。关闭走 `stopX50()`。


## Liner 注册机

控制台新增 `Liner` 顶部标签（`pool='liner'`），侧栏为「Liner 注册机」与「Liner 注册设置」；当前**只实现注册机，没有 Liner 推理号池，也没有自动入池**。协议流程与边界见 `docs/linerreg.md`。代码：`tools/liner`（curl_cffi 协议核心 + worker + CLI）、`internal/linersignupstore`、`internal/server/liner_registration.go`、`internal/server/web/liner.js`；接线在 `app.js` 的 `POOLS`/`LINER_PAGES`/`isLiner`、`index.html` 导航与 `/assets/liner.js`。platform.liner.com 按 TLS 指纹拒绝普通 HTTP 客户端，注册必须经 Python worker（curl_cffi Chrome 指纹）；Turnstile 用 captcha.run，siteKey/action/promo 均可在设置页修改。后台任务挂服务级 context，关闭走 `stopLiner()`。 注册后可选 Paddle 绑卡（`bindCard`/卡池，card setup only 不扣款）：`tools/liner/liner_bind.py` 走 headed Chrome + Xvfb + 代理，失败仅记录 `cardError`、不撤销注册；详见 `docs/linerreg.md`「二点五」。
