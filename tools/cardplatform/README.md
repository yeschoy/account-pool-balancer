# AmzKeys 虚拟卡台模块

独立、可复用的卡台模块，供 `tools/mistral/adspower` 等注册流程使用。

## 状态（2026-11-24）

- ✅ AmzKeys RSA2 签名、`ram` 私钥加密、AES-128-CFB `item` 解密已本地自测通过。
- ✅ AmzKeys 虚拟卡租约状态机（开卡 → 绑 3 次 → 销卡 → 退款）已用 FakePlatform 单测通过。
- ⚠️ AmzKeys 真实测试环境请求仍返回 **nginx 403**：`https://testapi.amzkeys.com` 对来源 IP 做了白名单，需要商户在卡台后台把调用方公网 IP 加白。
  - 本机实际出口：`113.108.106.159`（深圳电信）
  - OVH 出口：`167.114.158.4`
  - 2026-11-24 20:14 两者仍为 403；此前误报的 `222.125.148.62` 不是当前出口。
  - 2026-11-24 20:24 生产凭据试跑：`testapi` 仍 403；`https://amzkeys.com/api/v1/account/balance` 连接被重置；`https://www.amzkeys.com/api/v1/account/balance` 返回 Tencent WAF 567 HTML，不是 API 响应。生产 API Host 和真实 app_key 仍需确认。
- ⚠️ AmzKeys 生产 `app_key` 还没有实际值（用户消息里是 `APPKEY` 占位）。
- ✅ **ActCard（actcard.xyz）已对接**：`GET /api/public/channels`、`POST /api/activate`、`POST /api/query`、`GET /api/health`；已用真实只读接口验证 `health/channels/query`（测试卡密已处于 activated 状态，未消耗）。
  - ActCard 是**卡密激活**，不是余额开卡；没有销卡/退款接口，卡按 `expires_at` 自然到期。
  - 默认 `max_binds=1`（一个卡密对应一张卡，默认只绑 1 个 Mistral 账号）；可通过 `max_binds` 调整。

## 测试环境（来自文档页，2026-11-24）

```text
Host:  https://testapi.amzkeys.com
AppID: 2026240003167464
AppKey: 见本地 config.test.json（不写进仓库）
私钥:  secrets/test_private_key.pem（文档页测试私钥，已 gitignore）
```

文档页：`https://amzkeys.com/?c=apiDoc`（需登录）。测试环境数据都不是真实数据。

## PDF 正式版文档（Amzkeys API 文档.pdf）

33 页 PDF 与网页文档的测试环境不同，生产入口是：

```text
HTTPS + POST
https://ymapi.amzkeys.com:15970
Content-Type: application/json
需要商户生产 IP 白名单（用户指定 15.235.123.80）
```

PDF 明确：

- 公共响应 `code=10000` 成功（第 2 页文字里的 200 是笔误，所有示例均为 10000）
- 开卡任务建议 **5 分钟**后再查 `taskDetail`（网页版写 2 分钟）
- `taskDetail` 的 `task_type=2`（充值）返回的 `item` 是**明文 JSON**，不 AES 解密；只有开卡任务 `item` 需要 AES-128-CFB 解密
- 额外接口：`/api/v1/transactions/get`、`/api/v1/card/getInvalidList`、`/api/v1/deduction/small`、`/api/v1/deduction/authorization`、`/api/v1/card/frozen` + `getFrozen`、`/api/v1/card/unfrozen` + `getUnfrozen`
- `getFrozen/getUnfrozen` 的查询参数是 `task_id`，不是 `request_id`

生产配置模板：`config.prod.example.json`，把 `app_id/app_key/private_key_path` 换成真实值即可。

当前实测：

- `testapi.amzkeys.com` 通过 15.235.123.80 仍 403 nginx（IP ACL 未生效/加在别的 appid）
- `ymapi.amzkeys.com:15970` 从 15.235.123.80 连接被 TLS 重置（端口可连，握手被断开），可能还需要卡台把该 IP 加到生产入口 ACL，或生产入口另有网络限制

## 协议

### 公共请求

`POST` JSON，`Content-Type: application/json`，UTF-8。

```json
{
  "app_id": "...",
  "app_key": "...",
  "request_no": "唯一请求号，最多20位",
  "timestamp": "YYYY-MM-DD HH:mm:ss",
  "sign_type": "RSA2",
  "requestBody": "{\"key\":\"value\"}",
  "sign": "base64(SHA256WithRSA(...))"
}
```

- 排除 `sign`，所有非空参数按 key 字典序升序，`key=value&key=value` 直接拼接（不 URL 编码；`requestBody` 用 JSON 字符串原文）。
- 用商户 RSA2 私钥做 `SHA256WithRSA`，base64 后放入 `sign`。
- `responseBody` 才是业务数据；`code=10000` 成功。
- 文档注明“需提供生产IP”，即来源 IP 白名单；未加白会得到 nginx 403。

### `ram` 与 `item`

- `ram`：16 位 AES 密钥用商户 RSA 私钥做 PKCS#1 v1.5 私钥加密，base64。
- `item`：base64 解码后用该 AES 密钥做 `AES-128-CFB` 解密，IV 固定 `SADEUT78WE23HGKW`。
- 本模块默认 `ram_mode=rsa_private`；如果平台实际接受明文密钥，可切 `plain`。

## 接口清单

| 方法 | 路径 | 用途 |
|---|---|---|
| POST | `/api/v1/account/balance` | 账户余额（USD/CNY 可用、冻结） |
| POST | `/api/v1/card/getCardTypes` | 卡段、开卡费、服务费、最低开卡/充值额 |
| POST | `/api/v1/card/create` | 创建虚拟卡任务 |
| POST | `/api/v1/card/taskDetail` | 开卡/充值任务详情（`item` AES 解密） |
| POST | `/api/v1/card/balance` | 单卡余额/状态 |
| POST | `/api/v1/card/updateBalance` | 更新卡余额 |
| POST | `/api/v1/card/getCardList` | 卡列表（AES） |
| POST | `/api/v1/card/invalid` | 作废卡 |
| POST | `/api/v1/card/getInvalidDetail` | 销卡处理结果 / 退回余额 |
| POST | `/api/v1/card/transferBalance` | 卡余额提现申请（部分卡段） |
| POST | `/api/v1/card/transferBalanceDetail` | 提现结果 |
| POST | `/api/v1/authorization/authCode` | 3DS 验证码公池 |
| POST | `/api/v1/account/record` | 账户余额流水 |
| POST | `/api/v1/card/updateRemark` | 修改卡备注 |
| POST | `/api/v1/account/rechargeMethods` | 账户充值方式 |
| POST | `/api/v1/transactions/get` | 单卡交易记录（PDF 1.6） |
| POST | `/api/v1/card/getInvalidList` | 作废卡列表（PDF 3.0） |
| POST | `/api/v1/deduction/small` | 小额扣款明细（PDF 3.1） |
| POST | `/api/v1/deduction/authorization` | 授权扣费明细（PDF 3.2） |
| POST | `/api/v1/card/frozen` | 创建冻结任务（PDF 3.3） |
| POST | `/api/v1/card/getFrozen` | 冻结任务详情，`task_id`（PDF 3.4） |
| POST | `/api/v1/card/unfrozen` | 创建解冻任务（PDF 3.5） |
| POST | `/api/v1/card/getUnfrozen` | 解冻任务详情，`task_id`（PDF 3.6） |

开卡请求：

```json
{"card_type":467845,"number":1,"amount":10,"account_type":"USD"}
```

测试环境固定 `card_type=467845`；生产卡段以 `getCardTypes` 返回为准。

## ActCard（actcard.xyz，卡密激活）

公开接口，无需 Cookie/API Key；Base URL `https://actcard.xyz`，请求 JSON，客户端超时建议 ≥60s。

| 方法 | 路径 | 用途 |
|---|---|---|
| GET | `/api/public/channels` | 渠道列表、`channel_id`、实时库存 `stock` |
| POST | `/api/activate` | 批量激活卡密，返回卡号/有效期/CVC/账单地址/`expires_at` |
| POST | `/api/query` | 只查本系统激活历史，单次最多 100 个，不消耗卡密 |
| GET | `/api/health` | 服务存活 |

激活请求：

```json
{"codes":["CDK-1","CDK-2"],"channel_id":"ch_451311_builtin","limit":2,"delayMs":120}
```

关键响应字段：`items[].ok`、`items[].existing`、`items[].attempts`、
`items[].data.card_number/exp/cvc/limit/remaining_minutes/expires_at/billing_address/status`。
HTTP 200 只代表批次完成，必须逐条检查 `items[].ok`；HTTP 409 = 渠道无库存（不要重试消耗卡密）。

模块：

- `actcard.py`：`ActCardClient`（channels/activate/query/health）+ `CdkLeaseManager`
- 卡密池：`secrets/actcard_codes.txt`（一行一个，gitignore）
- 已用/失败状态：`data/actcard_codes.json`（只存卡密 SHA256 前 16 位，不存明文）
- 默认 `max_binds=1`；ActCard 卡不能销卡退款，达到绑定上限后等待 `expires_at`

CLI（只读命令可随时跑）：

```bash
python3 -m cardplatform.actcard_cli --config tools/cardplatform/config.actcard.json health
python3 -m cardplatform.actcard_cli --config tools/cardplatform/config.actcard.json channels
python3 -m cardplatform.actcard_cli --config tools/cardplatform/config.actcard.json query --code "CDK"
```

真实激活（会消耗卡密）：

```bash
python3 -m cardplatform.actcard_cli --config tools/cardplatform/config.actcard.json \
  activate --code "CDK" --show-secret
```

## 使用

```python
from cardplatform import AmzKeysClient, AmzKeysConfig
from cardplatform.lease import CardLeaseManager, LeaseConfig

client = AmzKeysClient(AmzKeysConfig(
    base_url="https://testapi.amzkeys.com",
    app_id="...",
    app_key="...",
    private_key_path="secrets/test_private_key.pem",
))
print(client.account_balance())
print(client.card_types())

manager = CardLeaseManager(client, LeaseConfig(
    card_type=467845, amount=10, max_binds=3,
    poll_interval=15, poll_timeout=180,
))
lease = manager.ensure()
# ... use lease.card for 3 Mistral binds ...
manager.record_bind()   # 第 3 次会自动 invalid + getInvalidDetail 退余额
manager.close()         # 提前结束时销毁当前卡
```

## Mistral 注册机接入

`tools/mistral/adspower/mistral_adspower.py` 已加：

```bash
python3 mistral_adspower.py run --card-source amzkeys --limit 3

# ActCard 卡密模式（一个卡密一张卡，默认 1 次绑定）
python3 mistral_adspower.py run --card-source actcard --limit 1
```

- `amzkeys` 默认读取 `tools/cardplatform/config.test.json`；`actcard` 默认读取 `tools/cardplatform/config.actcard.json`
- 每 3 个账号用同一张虚拟卡；第 3 次绑定成功后自动销卡并核对 `available_balance`
- 进程退出时 `atexit`/`finally` 会销毁未满 3 次的当前卡，避免余额滞留在卡上
- 静态 `cards.txt` 模式保持不变（`--card-source static`，默认）

## 待办

1. 在卡台后台把调用方公网 IP 加白（当前测试 403）。
2. 提供生产 `app_key` 实际值（当前 `APPKEY` 是占位）。
3. 加白后用测试环境跑一张最小额卡：`balance → getCardTypes → create → taskDetail → invalid → getInvalidDetail`，核对退款。
4. 测试通过后再切生产配置，并在每次销卡后核对 USD 总余额。
