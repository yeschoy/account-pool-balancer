# 设计

## Provider 族
- `config.ProviderMistralVIP = "mistral-vip"`，组 `mistral-vip`，Key 复用 `mstrl_` 形状但必须显式声明 provider（前缀推断仍归原池）。
- `config.IsMistralFamily(p)`：原所有“是否 Mistral”的身份判断改用它（约 105 处）。
- `cfg.MistralFor(p) *Mistral`：原 `cfg.Mistral.X` 的配置读取按请求/账号 provider 取块（约 38 处）。新增 `Config.MistralVIP Mistral`（json `mistralVip`）、`MistralVIPErrorRules/RetryRules`（默认同 Mistral）。
- `ForProvider(mistral-vip)`：未保存时 VIP 默认路由 = 共享路由 + `sticky=true, onBindingBusy=wait-overflow, concurrencyWaitMs=30000, explicitTtlSec=3600, fallbackTtlSec=1800`。
- 绑定容量：pool 增加 VIP 独立 LRU（`vipCapacity/vipLRU`，binding 标记 `vipPool`），持久化沿 `mistralBindings`，校验改为 `GroupPool(a.Group)==a.Provider` 且族内。
- 工作区额度复用仅限同 provider；本地字节预算计数在族内共享，阈值读请求 provider 的块。
- 注册机、错误品牌文本、前缀推断保持 Mistral-only。

## 会话缓存率区间（`internal/server/mistral_cache_range.go`）
- 配置 `Mistral.CacheRange *MistralCacheRange{enabled, windowMin=30, minRequests=5, realRounds=2, lowPercent=80, highPercent=85, explicitOnly=true}`，仅 VIP 读取/保存。
- 账本：key = 现有会话指纹（下游 Key/分组作用域 HMAC），每会话 `seen` 与窗口内 `{at,prompt,real,reported}`；LRU 上限 20000 会话；仅内存，重启后窗口从零开始（文档注明）。
- 决策（纯函数）：prior = 窗口内此前记录；若 `seen<realRounds` 或 `len(prior)<minRequests` 或 prompt≤0 → 真实。否则 R=(Σrep+C)/(ΣP+P)；R≥low → 真实；否则 need=ceil(low·(ΣP+P))−Σrep，向上取 64 整；reported=max(C, min(need, floor64(high·P)))。
- 改写：非流式在写出前；流式在写出带 usage 的帧前（单 data 行；多行或无法解析 → 不改并记录原因）。只拼接 cached_tokens 数字（缺 details 时追加 `{"cached_tokens":N}`），复用 `scanMistralObject` 字节拼接。同一 attempt 首次决策后复用。
- 记账：请求结束时记录真实与上报；`requestLog.reportedCachedTokens` 与 `cacheRange{applied,round,windowRequests,rateBefore,rateAfter,reason,subsidy}`；`stats` 不变（真实）。模块另有按分钟滚动的 VIP 汇总（prompt/real/reported/补贴/改写数）与会话快照，供概览面板。

## 真实改善
- `Mistral.MaxSessionsPerAccount *int`（VIP 设置）→ `pool.Request.MaxBoundSessions`：新会话选号跳过已绑定会话数达上限的账号；全部达上限时退回原顺序，不拒绝服务。
- 降权：模块记录“绑定命中、上一轮真实≥50%、本轮真实<10%、prompt≥4096”为掉缓存事件；窗口内 ≥3 次的账号经 `pool.Request.Deprioritized` 对新会话排到最后（开关 `deprioritizeDropping`，默认开）。已绑定会话不迁移。

## 前端
- `POOLS/POOL_LABEL/POOL_GROUP` 加 VIP；`isMistral()` 改为族判断，新增 `isMistralRegPool()` 管注册机；`a.provider==='mistral'` 等改族判断。
- 设置复用 `#mistral-settings`，VIP 额外显示「会话缓存率区间」与会话上限；保存体 `body.mistral`（由 `?provider=` 决定写哪个块）。
- 概览 VIP 增加区间面板：真实/上报缓存率、补贴成本、近期会话。

## 兼容 / 回滚
- 新字段全为可选；旧配置无 `mistralVip` 时 VIP 无账号、默认关闭区间。回滚：删除 VIP 账号与 `mistralVip` 块即可，原 Mistral 数据不受影响。
