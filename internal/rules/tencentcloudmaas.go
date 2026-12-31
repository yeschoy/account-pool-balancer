package rules

// DefaultTencentCloudMaaSErrorRules reflects Tencent Cloud TokenHub's
// documented gateway error codes (tencentcloud.com/zh/document/product/1300/82348).
//
// TokenHub returns {"error":{"code":"401002","message":"...","message_zh":"..."}}
// on OpenAI/Responses routes (and Anthropic error envelopes on /v1/messages).
// Because Match.BodyCodes inspects only top-level code/errorCode, these rules
// match on the documented numeric code strings and error phrases inside the
// response body so both OpenAI and Anthropic envelopes are classified cleanly.
// Model-scoped 401006/401007/401008 rules precede the catch-all 401 invalid-key
// rule so a model activation/endpoint error can never hard-quarantine a valid key.
func DefaultTencentCloudMaaSErrorRules() []ErrorRule {
	return []ErrorRule{
		{ID: "tencentcloudmaas-model-unactivated", Scope: ScopeModel, Action: ActionCooldown, DownstreamStatus: 402,
			When:  Match{Statuses: []int{401, 402}, BodyContains: []string{"401007", "401008", "no free package", "free quota exhausted", "未开启后付费"}},
			Reset: &Reset{Fallback: "1h"},
			Note:  "该模型未开通后付费或免费体验包已用完（401007/401008）：仅冷却此号×此模型，不影响其他已开通模型"},
		{ID: "tencentcloudmaas-model-not-found", Scope: ScopeModel, Action: ActionCooldown, DownstreamStatus: 404,
			When:  Match{Statuses: []int{400, 401, 404}, BodyContains: []string{"400004", "400005", "401006", "model not found", "unsupported model"}},
			Reset: &Reset{Fallback: "10m"},
			Note:  "模型、服务 ID 或协议不受支持（400004/400005/401006）：仅冷却此号×此模型，不隔离整号"},
		{ID: "tencentcloudmaas-invalid-key", Scope: ScopeAccount, Action: ActionHardQuarantine, DownstreamStatus: 502,
			When: Match{Statuses: []int{401}},
			Note: "API Key 无效、过期、已禁用或签名未通过（401001–401005）：隔离该号，需人工检查或更换"},
		{ID: "tencentcloudmaas-account-blocked", Scope: ScopeAccount, Action: ActionHardQuarantine, DownstreamStatus: 502,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403003", "account blocked", "账号已被禁用"}},
			Note: "所属账号已被禁用（403003）：隔离该号"},
		{ID: "tencentcloudmaas-ip-not-allowed", Scope: ScopeAccount, Action: ActionHardQuarantine, DownstreamStatus: 502,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403005", "ip not allowed", "白名单"}},
			Note: "请求出口 IP 不在 API Key 白名单内（403005）：隔离该号，请核对代理出口或白名单"},
		{ID: "tencentcloudmaas-tool-unavailable", Scope: ScopeAccount, Action: ActionIgnore, DownstreamStatus: 403,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403006", "tool unavailable", "工具不可用"}},
			Note: "请求的工具未订阅或不可用（403006）：属于请求参数/订阅范围问题，不扣健康分、不冷却整号"},
		{ID: "tencentcloudmaas-insufficient-balance", Scope: ScopeAccount, Action: ActionCooldown, DownstreamStatus: 503, RefreshQuota: true,
			When:  Match{Statuses: []int{402, 403}, BodyContains: []string{"403004", "insufficient balance", "欠费"}},
			Reset: &Reset{Fallback: "30m", Max: "24h", Escalate: true},
			Note:  "账号欠费（403004）：整号退避冷却，待充值恢复"},
		{ID: "tencentcloudmaas-model-access-denied", Scope: ScopeModel, Action: ActionCooldown, DownstreamStatus: 403,
			When:  Match{Statuses: []int{403}, BodyContains: []string{"403001", "403002", "model access denied", "permission denied", "无权访问模型"}},
			Reset: &Reset{Fallback: "1h"},
			Note:  "Key 未授权该模型或套餐包不可用（403001/403002）：按账号×模型冷却"},
		{ID: "tencentcloudmaas-session-expired", Scope: ScopeAccount, Action: ActionIgnore, DownstreamStatus: 410,
			When: Match{Statuses: []int{410}, BodyContains: []string{"410001", "session expired"}},
			Note: "X-Session-ID 绑定的上游实例已下线（410001）：网关自动轮换会话代数重试，不扣健康、不隔离"},
		{ID: "tencentcloudmaas-content-filtered", Scope: ScopeAccount, Action: ActionIgnore, DownstreamStatus: 451,
			When: Match{Statuses: []int{451}},
			Note: "内容安全拦截（451001）：与账号健康无关，不扣健康分、不换号"},
		{ID: "tencentcloudmaas-tpd-limit", Scope: ScopeModel, Action: ActionCooldown, DownstreamStatus: 429,
			When:  Match{Statuses: []int{429}, BodyContains: []string{"429004", "tpd"}},
			Reset: &Reset{Header: "Retry-After", Format: "retry-after", Fallback: "30m"},
			Note:  "每日 Token 限额（429004 TPD）：按账号×模型较长冷却"},
		{ID: "tencentcloudmaas-rate-limited", Scope: ScopeModel, Action: ActionCooldown, DownstreamStatus: 429,
			When:  Match{Statuses: []int{429}},
			Reset: &Reset{Header: "Retry-After", Format: "retry-after", Fallback: "30s"},
			Note:  "速率/RPM/TPM/并发或上游繁忙限流（429001–429006）：遵守 Retry-After 按账号×模型冷却"},
		{ID: "tencentcloudmaas-server-error", Scope: ScopeAccount, Action: ActionCooldown,
			When:  Match{Statuses: []int{500, 502, 503, 504}},
			Reset: &Reset{Header: "Retry-After", Format: "retry-after", Fallback: "5s"},
			Note:  "上游网关或模型服务暂时异常（500001/502001 等）：短暂冷却后换号"},
	}
}

func DefaultTencentCloudMaaSRetryRules() []RetryRule {
	return []RetryRule{
		{ID: "tencentcloudmaas-model-unavailable", Decision: DecisionStop,
			When: Match{BodyContains: []string{"400004", "400005", "403006"}},
			Note: "模型/协议或工具不受支持：换号通常无益，直接返回"},
		{ID: "tencentcloudmaas-request-error", Decision: DecisionStop,
			When: Match{Statuses: []int{400, 405, 409, 410, 413, 422, 451}},
			Note: "请求参数、安全审查或会话下线错误停止换号；401/402/429/5xx 在安全门内允许按尝试预算换号"},
	}
}
