# Liner 注册机（platform.liner.com）

**位置**：控制台顶部 `Liner` 标签（`pool='liner'`），侧栏「Liner 注册机」与「Liner 注册设置」。
**当前只实现注册机，没有 Liner 推理号池，也没有自动入池。** 完成后用「导出已完成」拿到 `email<TAB>api_key<TAB>余额`。

**代码**：
- `tools/liner/liner_signup.py` — 协议核心（curl_cffi 会话、Turnstile、收信、验证、建 Key、promo、余额）
- `tools/liner/worker.py` — Go 服务调用的 stdin/stdout worker
- `tools/liner/cli.py` — 独立 CLI（run / batch / test-mail / test-captcha / test-proxy）
- `internal/linersignupstore` — 候选行与设置存储（`<data>/liner-signup.json`，0600）
- `internal/server/liner_registration.go` — runner + API
- `internal/server/web/liner.js` — 前端

## 一、抓包实录（2026-12-14，手动注册 HAR `platform.liner.com.har`）

| 步骤 | 请求 | 说明 |
|---|---|---|
| 1 | `GET https://hey.liner.com/azr7vwx` → 302 → `GET /redeem?code=LNR-PW6Y-JAZD&...` | **赠金入口**：先访问活动短链并跟随重定向；落地 URL 的 `code` 与投放参数（`utm_source` 等）随会话带入。`/redeem` 页面取 `__env`（含 `VITE_TURNSTILE_SITE_KEY`） |
| 2 | `POST /api/auth/login-methods` | `{"email":"..."}` → `{"methods":["magic_link","google"]}` |
| 3 | Turnstile 打码 | siteKey `0x4AAAAAAFh6RSQt-8ocmVs5`，action **`magic-link-request`** |
| 4 | `POST /api/auth/magic-link/request` | `{"email","entryType":"enter_service_domain","promotionType":"sales_promo_code","promotionCode":"LNR-PW6Y-JAZD","deviceId":"<uuid>","source":"x","touchLandingEventPage":"/redeem","turnstileToken":"..."}` → `{"requestId","expiresInMinutes":30}`，同时 `Set-Cookie: ml_poll=<requestId>:<secret>` |
| 5 | `GET /api/auth/magic-link/poll` | 返回 `pending` / `authenticated` / `blocked` / `expired` / `no_session`；前端 2s 一次 |
| 6 | 邮箱 | 主题 `Sign in to Liner`，正文含 6 位验证码（30 分钟过期），发件人 `liner_at_linerteam_com_*@icloud.com` |
| 7 | `POST /api/auth/magic-link/verify-code` | `{"code":"123456"}` → `{"status":"authenticated"}`；响应 `Set-Cookie: access_token`（30 分钟，Path=/api）、`refresh_token`（30 天，Path=/api/auth，Domain=.liner.com） |
| 8 | `GET /api/me` | `userId` / `accountId` / `teams[].teamId` |
| 9 | `POST /api/keys` | `{"name":"liner-reg","creationMethod":"platform_page_key_create_page","eventPage":"/playground"}` → 201，明文 `key` 只在这一次响应出现 |
| 10 | `POST /api/billing/promo-codes/LNR-PW6Y-JAZD/redeem` | `{"entry":"qr","triggerType":"promo_code_link"}` → 200，实测 `$20.000000`（`Gemini JP Post RT`，14 天） |
| 11 | `GET /api/billing/balance` | `balance=20000000`、`balanceDisplay="$20.000000"`、`usableByProduct.{searchApi,router}=20000000`、`modelApi=0` |
| 12 | 可选 | `GET /api/billing/free-quota`、`/api/billing/credit-history?size=100` |

推理端点（用拿到的 Key 实测）：
- `GET https://platform.liner.com/api/v1/models`，头 `x-api-key: sk_live_...` → 列出 `liner-mark-1.x`、`liner-gemini-router-1.x`、`liner-gpt-router-1.x`、`liner-claude-router-1.x` 等。
- `POST https://platform.liner.com/api/v1/chat/completions`，`{"model":"liner-gemini-router-1.0",...}` → 200，返回正常补全。

## 二、关键结论（全部实测）

0. **赠金必须从活动入口进入**：`https://hey.liner.com/azr7vwx` 会 302 到 `https://platform.liner.com/redeem?code=LNR-PW6Y-JAZD&airbridge_referrer=...&utm_source=x...`。注册机设置页 `entryUrl` 默认就是该短链；worker 先访问它、跟随重定向、从落地 URL 解析 `code`，用同一会话把 `promotionCode` 带入 `magic-link/request`，并在建 Key 后 `POST /api/billing/promo-codes/<code>/redeem`。直接打开 `/redeem` 会丢失入口/投放参数，可能拿不到赠金；`promoCode` 设置只在入口未带 code 时兜底。
1. **必须浏览器 TLS 指纹**。同一 Turnstile token、同一套 Chrome 请求头：
   - Python `requests`（LibreSSL）提交 `magic-link/request` → `403 {"error":{"code":"HUMAN_VERIFICATION_FAILED"}}`
   - `curl_cffi`（`impersonate="chrome"`）→ `200 {"requestId":...}`
   - 因此平台请求只能用 `tools/liner/worker.py` 的 curl_cffi 会话；Go 侧只负责编排与存储。
2. **Turnstile 必须带 action**：`magic-link-request`；缺 action 的 token 会被拒。siteKey 来自 `/__env` 的 `VITE_TURNSTILE_SITE_KEY`。
3. **验证码必须按基线过滤**：发码前先取收件箱邮件 id 集合，只认之后新到达的 Liner 邮件；旧验证码在重新发码后失效。
4. **ml_poll 会话 cookie 必须保留**：`magic-link/request` → `verify-code` 用同一个 curl_cffi Session；验证成功后才会下发 `access_token`/`refresh_token`。
5. **API Key 明文只出现一次**：列表/详情只在签名后显示前缀；「复制 Key」是显式动作。
6. **promo 额度不是长期保证**：`LNR-PW6Y-JAZD` 在 2026-12-15 实测每个新账号 `$20`、14 天过期；以实际 `balance` 为准。promo 领取失败不影响注册成功（记录在 `promoError`）。
7. **余额接口需要会话而不是 API Key**：`/api/billing/*` 依赖 `access_token`；注册机已把 `refresh_token` 存入候选行（0600 明文），供未来号池额度刷新使用，当前没有刷新 UI/调度。


## 二点五、绑卡（Paddle card setup，2026-12-15 实测）

Liner Billing 页的 「Payment method」 按钮会：

1. `POST https://platform.liner.com/api/billing/payment-method/register`（带 Liner 会话 cookie）
   → `{"checkoutUrl":"https://app.liner.com/?_ptxn=txn_...","transactionId":"txn_..."}`。
2. 前端用 Paddle.js 打开 inline checkout（iframe `buy.paddle.com/checkout/che_...`）。
   该 checkout 是 **card setup only**：按钮文案是 **Save card**，页面没有金额，不扣款。
3. 表单字段：`cardHolder`、`cardNumber`、`expiry`（MM/YY）、`cvv`、`countryCode`（Paddle 原生 select，默认美国）、`postcode`。
4. 点 Save card 前 Paddle 会先算税；过早点击会出现 `Tax calculated! Click 'Save card' to try again.`，需要再点一次。
5. 提交后 `POST checkout-service.paddle.com/transaction-checkout/che_.../pay`。
   若卡需要 3DS，会进入 `We are contacting your bank...` / `authentication-devices.checkout.com` → `api.checkout.com/3ds/sid_...`，
   自动（frictionless）完成后回到 Paddle；本模块等待它完成，不做人工 OTP。
6. 成功后 `GET /api/billing/payment-method` 从 `{"registered":false}` 变成
   `{"registered":true,"type":"card","cardType":"mastercard","cardLast4":"1879"}`（示例值来自 HAR）。
7. 绑卡不等于首充：`GET /api/promotions/first-payment-bonus/me` 在绑卡后仍是 `state:"OFFER"`，
   `grantAmount=10000000`（$10）、`minChargeAmount=10000000`；需要实际充值/扣款才会触发，绑卡本身不发 $10。

### 实现与硬约束

- 控制台设置页新增：`bindCard`、`cards`（卡池）、`cardholder`、`cardCountry`、`cardPostal`、`bindTimeoutSec`；
  候选行新增 `cardBound/cardType/cardLast4/cardError/bonusState`。绑卡失败**不撤销注册**，行仍为 `keyed`，只记录 `cardError`。
- 卡池每行：`卡号----MM/YY----CVV----持卡人----邮编`（后两项可省）。卡号/CVV 只保存于 `<data>/liner-signup.json`（0600），
  控制台只回掩码；设置页不回显卡号。随机按候选行 id 哈希分配卡，尽量让并发任务分散到不同卡。
- worker 在注册完成后用 Liner `access_token/refresh_token` 启动 **headed Chrome**（Linux 容器里自动起 Xvfb），
  填表并提交；卡绑定需要可用的美国/干净代理（设置页代理池；Go 会为每行固定一个并传给 worker）。
- 实测 Cloudflare 行为：同一请求在 **headless Chrome**、**OVH 直连 headed Chrome** 下，`POST .../pay` 的 preflight 都被
  Cloudflare 403（浏览器 console 报 CORS blocked / ERR_FAILED）；**美国住宅代理（zooproxy）+ headed Chrome** 下 preflight 通过。
  所以线上必须同时满足 headed Chrome 和可用代理，否则 cardError 会提示 Paddle 预检被拦截。
- 浏览器依赖：Liner worker venv 增加 `playwright`；镜像已有 Chrome/Xvfb（与 Mistral worker 复用）。
- 测试边界：已完整验证到 Paddle 表单和 `POST .../pay`；用 HAR 中卡和线上配置卡分别测试，Paddle 都返回
  `401 transaction-checkout-payment-error`（“We are unable to take payment...”），因此**真实绑卡成功尚未完成验收**，
  需要用户提供一张在当前代理出口可用的卡（或更换卡池）后再跑一轮确认 `registered:true`。
- 代理补充：zooproxy 在 OVH 上可正常工作（`curl_cffi` proxy 实测出口为美国 IP），卡绑定走同一代理池；本机 IP 仍被网关拒绝。

## 三、代理

- 注册机设置页可填代理池；一个账号导入/启动时按最小负载绑定一个代理并写入该行，重试沿用同一出口。
- zooproxy 的 `socks5://...` URL 实际是 HTTP CONNECT 网关：worker 会先尝试 `http://`，再尝试原 `socks5://`（`proxy_candidates`），不会写死协议。
- **本次提供的 30 个代理在本机全部被网关拒绝**：`403 Forbidden: msg: forbidden ip=222.125.148.62 not supported`（出口 IP 白名单）。这属于代理侧限制，不是注册链路问题；本次真实注册全部直连完成（`egress_ip=222.125.148.62`）。代理不可用时该行直接失败并显示原因，不会偷偷退回直连。
- Cloudflare 真 5s 盾（`Just a moment` / `cf-chl` / `challenge-platform`）会尝试用 captcha.run 的 `CloudFlare5s` 解；该方式要求传上游代理且解码出口与提交出口一致，直连无法解，会给出明确错误。

## 四、使用

### 控制台

1. 顶部切到 **Liner** → 侧栏「Liner 注册设置」。
2. 填 **打码令牌**（captcha.run，只保存不回显）。默认值已带：entryUrl `https://hey.liner.com/azr7vwx`、siteKey `0x4AAAAAAFh6RSQt-8ocmVs5`、action `magic-link-request`、entryType `enter_service_domain`、promotionType `sales_promo_code`、promoCode `LNR-PW6Y-JAZD`、keyName `liner-reg`。**不要改掉 entryUrl**，否则赠金入口丢失。
3. 可选填代理池（每行一个）。代理不可用会导致对应行失败。
4. 回到「Liner 注册机」，粘贴：
   ```
   user@icloud.com----https://icloud.mida.vip/messages/user%40icloud.com?token=XXXX
   ```
   点「导入」→「批量注册」。进度：`mail_baseline → captcha → magic_link → mail_wait → verify → me → key → promo → billing → done`。
5. 完成后点「复制 Key」或「导出已完成」（`email<TAB>api_key<TAB>余额`）。

### 独立 CLI

```sh
cd tools/liner
export CAPTCHARUN_TOKEN='cdd2...'
python3 cli.py test-captcha
python3 cli.py test-proxy --proxy 'socks5://user:pass@host:5000'
python3 cli.py test-mail --email u@icloud.com --mailbox 'https://icloud.mida.vip/messages/...'

# 单账号
python3 cli.py run --email u@icloud.com \
  --mailbox 'https://icloud.mida.vip/messages/u%40icloud.com?token=...' \
  --entry-url 'https://hey.liner.com/azr7vwx' --key-name liner-reg

# 批量（accounts.txt 每行 email----mailbox_url；proxies.txt 每行一个）
python3 cli.py batch --accounts accounts.txt --proxies proxies.txt -c 2 \
  --out data/accounts.jsonl
```

依赖：`curl_cffi`（必须，浏览器 TLS 指纹）、`requests`（收件箱/打码 API 兼容）。

### worker 契约

stdin 单账号 JSON：`email, mailbox_url, proxy, captcha_token, site_key, turnstile_action, captcha_attempts, entry_type, promotion_type, promo_code, redeem_promo, key_name, mail_timeout_sec, mail_poll_sec, request_timeout_sec, pace_scale, entry_url, platform_base, mail_base, redeem_path`。
stdout 单行 JSON（`ok/api_key/key_id/user_id/account_id/team_id/balance/balance_display/promo/promo_error/refresh_token/access_token/egress_ip/error...`）。
stderr：进度日志；`STAGE <name> <message>` 行用于控制台进度。

## 五、后端接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/liner/candidates` | 行列表 + 设置（Key/令牌只给前缀/掩码） |
| POST | `/api/liner/candidates/bulk` | 批量导入（`text`；可选 `proxies` 覆盖代理池） |
| DELETE | `/api/liner/candidates/{id}` | 删除行（运行中会先取消） |
| POST | `/api/liner/candidates/{id}/register` | 单行注册 |
| POST | `/api/liner/candidates/{id}/retry` | 单行重试 |
| POST | `/api/liner/candidates/{id}/cancel` | 取消行 |
| POST | `/api/liner/candidates/bulk-register` | 注册所有可重试行 |
| POST | `/api/liner/candidates/clear-finished` | 清理已完成/失败/取消 |
| GET | `/api/liner/candidates/{id}/key` | 取完整 Key（显式动作） |
| GET | `/api/liner/status` | 队列计数 + 行 + 设置 |
| GET | `/api/liner/logs` | 最近 400 条运行日志 |
| GET/PUT | `/api/liner/settings` | 设置读写（打码令牌只回掩码；空令牌表示保持） |
| GET | `/api/liner/export` | `email<TAB>api_key<TAB>balance` 文本 |

存储：`<data>/liner-signup.json`（0600，明文）。服务重启时，遗留的 `running/waiting/verified` 行会被标成 `failed`（“服务重启中断，可重试”），避免永久卡住。后台任务挂在服务级 context；关闭走 `stopLiner()`。

## 六、验证记录（2026-12-15，本地）

- **真实注册 4 个试用 iCloud 账号**：四个均拿到 `sk_live_...` Key、`$20.000000` promo、`balance=20000000`（router/searchApi 可用，modelApi=0）。前 3 个分别经独立 worker 与控制台 API（Go 子进程 worker）；第 4 个按新入口流程注册，日志显示 `[entry] 经活动入口 hey.liner.com/azr7vwx 进入，落地 code=LNR-PW6Y-JAZD`、`[entry] 入口优惠 $20.000000`，建 Key 后实际领取 `$20.000000`。该次首个 Turnstile token 被拒（403 `HUMAN_VERIFICATION_FAILED`），自动换新 token 后第 2 次成功，证明换 token 重试有效。
- **推理验证**：用拿到的 Key 调 `/api/v1/models` 与 `/api/v1/chat/completions`（`liner-gemini-router-1.0`），返回正常。
- **Go 测试**：`go test ./internal/config ./internal/linersignupstore ./internal/server` 通过；`internal/server/pool_navigation_web_test.js` 通过（17 个池）。
- **浏览器操作**：本地启动服务，登录后切到 Liner 标签，页面落在 `#linerreg`；账号行显示；进入「Liner 注册设置」保存 `paceScale=0.7`，刷新页面后值保留、打码令牌仍显示掩码，无新增业务 JS 报错。
- **未做**：没有部署到线上，没有加 Liner 推理号池，没有接入额度刷新/自动入池；提供的 zooproxy 代理因 IP 白名单在本机不可用，未做代理出口实测。
