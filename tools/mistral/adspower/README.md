# Mistral 注册 + MISTRALVIBE 绑卡（AdsPower 独立脚本）

> 这个目录是**新增的独立脚本**，没有改造 `tools/mistral/signup/` 下的旧注册机。
> 目标：账号文本、代理文本、CVV 文本放好，一条命令自动完成
> 「注册 → iCloud 接码 → 邮箱验证 → MISTRALVIBE 兑换 → Stripe 填卡 → 激活 Pro」。

## 1. 旧注册机还能用吗？

`tools/mistral/signup/` 的 UI 版主流程（`runner.py` + `subscribe.py`）**不能按原样用了**，
原因是 Mistral 登录/注册页在 2026-11 改版了：

| 旧代码假设 | 现在的实际页面 |
|---|---|
| 点 `Continue` 按钮进入下一步 | 邮箱框填完后，提交按钮默认隐藏；需要用表单 submit / 回车 |
| 按钮文案是英文 `Continue` / `Signup` | 出口在德国时页面是德语：`Fortfahren` / `Registrieren` |
| 注册后还要手动点「Send me a code by email」 | 现在提交注册**自动发验证码**，直接进 6 位数字输入页 |
| `subscribe.py` 的「勾 ToS → Subscribe」 | 现在走 `/subscription/upgrade/redeem?redeem_code=MISTRALVIBE`，先绑卡再「Abo aktivieren」 |

Kratos / admin 的 HTTP 接口本身还通，但旧 UI 脚本的定位和订阅流程已经过期。
本目录脚本按当前页面重写，并已实测跑通。

## 2. 环境要求

- Python 3.9+
- `requests`
- `playwright`（只用 CDP 连接 AdsPower，不需要 `playwright install` 下载浏览器）
- AdsPower 客户端已启动，本地 API `http://local.adspower.net:50325` 可访问
- 本机需要一个能出海的「第一跳」代理（例如 sing-box 的 `127.0.0.1:10809`）。
  脚本会自动探测常见端口，也可以用 `--pre-proxy` 显式指定。

安装依赖：

```bash
python3 -m pip install requests playwright
```

> 你提供的 zooproxy 链接写的是 `socks5://...:5000`，但该端口实际是 **HTTP CONNECT**。
> 脚本会自动发 SOCKS5 greeting 探测并识别，不需要手动把链接改成 `http://`。
> 从国内直连 zooproxy 会被拒绝（`forbidden ip=...`），所以默认链路是：
> `AdsPower → 本地 SOCKS5 网关 → 本地第一跳(sing-box) → zooproxy → Mistral`。

## 3. 文件

| 文件 | 作用 |
|---|---|
| `mistral_adspower.py` | 主脚本（单文件，独立运行） |
| `accounts.txt` | 每行 `邮箱----iCloud接码链接` |
| `proxies.txt` | 每行一个代理（`socks5://` 或 `http://`） |
| `cards.txt` | 每行 `卡号----有效期----CVV` |
| `cvv.txt` | 只放 CVV（配合 `--card-number` / `--card-expiry` 使用） |
| `config.json` | AdsPower API key、默认参数（**已被 .gitignore 忽略**） |
| `data/state.json` | 账号状态、卡使用次数（**不要删**，删了会失去防重复绑卡保护） |
| `data/keys.json` | 导出的 Studio / Vibe Key（JSON，**含明文，已 gitignore**） |
| `data/keys.csv` | 导出的 Key（CSV，**含明文，已 gitignore**） |
| `data/keys/*.txt` | 每个账号一个 txt，含 Studio/Vibe Key |
| `runs/` | 日志、失败截图 |

`config.json` 示例（不要提交到 Git；密码也放这里，脚本本身不含密码）：

```json
{
  "adspower_base": "http://local.adspower.net:50325",
  "adspower_api_key": "YOUR_KEY",
  "group_name": "mistral",
  "password": "你的统一密码",
  "redeem_code": "MISTRALVIBE",
  "max_card_uses": 3,
  "pre_proxy": ""
}
```

## 4. 快速开始

```bash
cd tools/mistral/adspower

# 1) 体检：AdsPower、文件、代理链、接码
python3 mistral_adspower.py doctor --check-proxy --check-mail

# 2) 注册 + 绑卡（默认最多处理 1 个账号）
python3 mistral_adspower.py run --limit 3

# 3) 只注册（不碰卡）
python3 mistral_adspower.py register --limit 5

# 4) 只给已注册账号绑卡
python3 mistral_adspower.py bind --limit 3

# 5) 只补 Studio / Vibe Key（已激活账号）
python3 mistral_adspower.py keys --limit 3

# 6) 卡台虚拟卡模式（一张卡绑 3 次后自动销卡退余额）
python3 mistral_adspower.py run --card-source amzkeys --limit 3

# 7) 查看状态 / 卡使用次数
python3 mistral_adspower.py status
```

常用参数：

```bash
--only note-scruple6x          # 只处理邮箱里包含该字符串的账号
--limit 3                      # 最多处理几个账号
--bind-limit 3                 # 最多绑几个
--max-card-uses 3              # 一张卡最多几个账号（默认 3）
--pre-proxy socks5h://127.0.0.1:10809
--retry                        # 重试 failed 的账号
--dry-run                      # 只打印计划，不启动浏览器
--debug                        # 调试日志
```

## 5. 流程细节

1. **创建/复用 AdsPower 环境**
   - 每个账号一个独立环境；环境名 `mistral-<邮箱前缀>-<hash>`
   - 桌面 UA；时区/语言跟随代理出口
   - 环境代理固定指向脚本启动的本地 SOCKS5 网关
2. **注册**
   - `v2.auth.mistral.ai/login` → 填邮箱 → 表单 submit
   - 出现注册表单则填 `config.json` 里的统一密码 + 姓名；出现密码登录表单则按已有账号登录
   - 提交后自动进入 6 位验证码页
3. **接码**
   - 注册前先取邮件基线，只认之后新到达的 Mistral 邮件
   - 从 `textContent` 提取 6 位码，逐个字符输入（OTP 满 6 位自动提交）
4. **兑换**
   - 打开 `admin.mistral.ai/subscription/upgrade/redeem?redeem_code=MISTRALVIBE`
   - 点优惠码卡片 → `Belohnung anzeigen` / `Preview reward`
   - `Weiter` → 填账单地址 → `Weiter`
5. **Stripe 填卡**
   - 通过 `iframe[src*='elements-inner-accessory-target']` 定位 Stripe 表单
   - 卡号 / `MM/YY` / CVC / 账单国家
   - 提交后等待 `setup_intent` 成功
6. **激活**
   - 等支付方式加载完；必要时再点一次 `Absenden`
   - 勾选条款（隐藏 checkbox，点 label）→ `Abo aktivieren`
   - 用 `billing.subscriptions.get?planType=CHAT` 确认 `status=A` 和 `free_until`
7. **生成 Key**
   - Studio Key：`/api/billing/api-keys`
   - Vibe Key：先接受 Vibe ToS，再 `apiKey.generateApiKey`（已有则 `rotateApiKey`）
   - 导出到 `data/keys.json` / `data/keys.csv` / `data/keys/<邮箱>.txt`
8. **落库**
   - `data/state.json` 记录 status、profile_id、代理、卡 last4、Pro 到期时间、两把 Key
   - 卡使用次数按 last4 单独计数，达到上限直接拒绝

## 6. Studio / Vibe Key 生成与导出

绑卡激活成功后，脚本会**自动**生成两把 Key；已经激活的账号也可以单独补：

```bash
python3 mistral_adspower.py keys --limit 3
```

两把 Key 的来源：

| Key | 位置 | 接口 |
|---|---|---|
| Studio Key | `admin.mistral.ai/organization/api-keys` | `POST https://admin.mistral.ai/api/billing/api-keys` |
| Vibe Key | `chat.mistral.ai/code/extensions` | `POST https://chat.mistral.ai/api/code-trpc/apiKey.generateApiKey?batch=1` |

实现细节：

- Studio Key 用 `workspace_uuid` + `name` + `primitive_access_scope=personal_and_shared` 创建，响应里的 `key` 只返回一次，脚本立刻落盘。
- Vibe Key 先调用 `POST /api/trpc/user.acceptToS?batch=1` 接受 Vibe ToS（幂等），再调用 `apiKey.generateApiKey`；如果账号已有 Key（返回 400），自动改用 `apiKey.rotateApiKey` 拿新的明文。
- 请求头必须带 `trpc-accept: application/jsonl`，否则 Vibe 接口会返回 `400 Bad request`。
- 导出位置：
  - `data/keys.json`：全部账号的完整 Key
  - `data/keys.csv`：Excel 可直接打开
  - `data/keys/<邮箱>.txt`：单账号文本

> Key 是明文凭证，`data/` 已被 `.gitignore` 忽略；不要提交、不要发群。日志里只显示 `mstrl_xxxxxxxx****last4`。

## 6.1 卡台虚拟卡模式（AmzKeys）

`--card-source amzkeys` 时不再使用 `cards.txt`，而是走 [tools/cardplatform](../../cardplatform/README.md)：

- 开一张虚拟卡 → 绑 3 个 Mistral 账号 → 第 3 次成功后自动 `invalid` 销卡 → `getInvalidDetail` 核对退回余额 → 再开下一张
- 进程退出时销毁未满 3 次的当前卡，避免余额留在卡上
- 默认读 `tools/cardplatform/config.test.json`；测试环境 Host `https://testapi.amzkeys.com`
- 当前测试环境返回 nginx **403**，需要在卡台后台把调用方公网 IP 加白后才能真实开卡；签名、`ram`、AES 解密和租约状态机已本地自测通过
- 生产 `app_key` 仍是 `APPKEY` 占位，切生产前必须补真实值

### ActCard 卡密模式

`--card-source actcard` 使用 [ActCard](https://actcard.xyz/api-docs) 的卡密激活接口：

```bash
python3 mistral_adspower.py run --card-source actcard --limit 1
```

- 默认读 `tools/cardplatform/config.actcard.json`，卡密池 `secrets/actcard_codes.txt`
- 每次 `GET /api/public/channels` 选有库存渠道 → `POST /api/activate` 激活一个卡密 → 拿到卡号/有效期/CVC/账单地址
- 默认 `max_binds=1`：一个卡密一张卡，只绑 1 个账号；ActCard 没有销卡/退款接口，卡按 `expires_at` 自然到期
- 卡台返回的账单地址会自动覆盖 `--billing-*`（ActCard 的地址必须与卡匹配）
- 只读接口 `health/channels/query` 已实际验证；`activate` 会消耗卡密，测试前先确认卡密池

## 7. 卡次数保护（重要）

- `data/state.json` 里 `cards.<last4>.uses` 每成功绑一个账号记一条。
- 默认上限 3；达到后 `bind` / `run` 都会跳过绑卡，只注册。
- **不要删除 `data/state.json`**。如果删了，脚本会认为这张卡一次都没用过。
- 换新卡：直接替换 `cards.txt`，脚本按新的 last4 重新计数。
- 卡提交结果不明确时脚本不会自动重试，避免重复扣款/重复绑卡。
- **只要卡已经提交且 Stripe 已附加支付方式，即使后续激活失败，也会占用一次**；
  账号状态记为 `card_bound`，下次 `bind --retry` 只补激活，不会重复填卡。
- 需要 3DS 验证时脚本会停下并报错，不会硬闯。

## 8. 本次实测记录（2026-11-24）

- 卡 `****4849` 已绑定 **3/3** 个账号；3 个账号均激活 Pro，`free_until` 为 **2026-12-23**。
- 3 个账号均已生成并导出 Studio Key + Vibe Key，且用 `https://api.mistral.ai/v1/models` 验证均返回 `200`。
- 另有 1 个早期测试账号使用加拿大出口，页面提示 `This offer isn't available in your country`，
  未绑卡，状态标记为 `ineligible`（CA 出口不适合 MISTRALVIBE）。
- 其余账号未处理；可以直接 `run --limit N`（卡 3/3 时会自动只注册不绑卡）。
- 脚本在德语页面（DE 出口）下实测通过；选择器按结构定位，不依赖英文按钮文案。

## 9. 常见问题

| 现象 | 处理 |
|---|---|
| `AdsPower 连接失败` | 先启动 AdsPower 客户端，确认 `http://local.adspower.net:50325/status` 返回 success |
| `代理链不可用` / `forbidden ip=...` | zooproxy 拒绝本机 IP；启动 sing-box，或用 `--pre-proxy socks5h://127.0.0.1:10809` |
| `ERR_CONNECTION_CLOSED` 偶发 | 代理链路抖动；脚本会重试会话/登录，直接重跑同一账号即可（状态会续跑） |
| `This offer isn't available in your country` | 出口国家不在活动范围；用 DE/US/EU 代理重新注册，别用 CA |
| `没有找到激活按钮` | 支付方式还在加载；脚本会等 45s 并尝试 `Absenden`，仍失败看 `runs/*-failed.png` |
| `Stripe 拒绝卡` | 卡被拒/需要 3DS；脚本不会自动重试，换卡或人工处理 |
| 页面是德语 | 正常。DE 出口会自动本地化；脚本同时兼容德语/英语 |

## 10. 安全约定

- 脚本本身不含 API key、卡号、邮箱 token；这些只在本目录的本地文件/`config.json`。
- `config.json`、`accounts.txt`、`proxies.txt`、`cards.txt`、`cvv.txt`、`data/`、`runs/`
  都已加入本目录 `.gitignore`，不会进 Git。
- 日志只显示卡 `last4`，不显示完整卡号/CVV/密码/接码 token。
