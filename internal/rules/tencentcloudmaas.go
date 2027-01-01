package rules

// DefaultTencentCloudMaaSErrorRules reflects Tencent Cloud TokenHub's
// documented gateway error codes (tencentcloud.com/zh/document/product/1300/82348).
//
// TokenHub returns {"error":{"code":"401002","message":"...","message_zh":"..."}}
// on OpenAI/Responses routes (and Anthropic error envelopes on /v1/messages).
// Because Match.BodyCodes inspects only top-level code/errorCode, these rules
// match on the documented numeric code strings and error phrases inside the
// response body so both OpenAI and Anthropic envelopes are classified cleanly.
// None of the default rules apply cooldowns, hard-quarantine, health penalties,
// or downstream status rewriting: TokenHub operates as a direct passthrough
// proxy (switching accounts only within the current request when multiple
// accounts exist) and returns the upstream HTTP status and JSON body verbatim.
func DefaultTencentCloudMaaSErrorRules() []ErrorRule {
	return []ErrorRule{
		{ID: "tencentcloudmaas-model-unactivated", Scope: ScopeModel, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{401, 402}, BodyContains: []string{"401007", "401008", "no free package", "free quota exhausted", "未开启后付费"}},
			Note: "该模型未开通后付费或免费体验包已用完（401007/401008）：不冷却、不隔离、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-model-not-found", Scope: ScopeModel, Action: ActionIgnore,
			When: Match{Statuses: []int{401}, BodyContains: []string{"400004", "400005", "401006", "model not found", "unsupported model"}},
			Note: "模型/服务 ID 不匹配（401006 等）：不冷却、不隔离、不换号，原样透传上游响应"},
		{ID: "tencentcloudmaas-invalid-key", Scope: ScopeAccount, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{401}},
			Note: "API Key 鉴权失败（401001–401005）：不隔离、不冷却、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-account-blocked", Scope: ScopeAccount, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403003", "account blocked", "账号已被禁用"}},
			Note: "所属账号被禁用（403003）：不隔离、不冷却、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-ip-not-allowed", Scope: ScopeAccount, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403005", "ip not allowed", "白名单"}},
			Note: "出口 IP 不在白名单内（403005）：不隔离、不冷却、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-tool-unavailable", Scope: ScopeAccount, Action: ActionIgnore,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403006", "tool unavailable", "工具不可用"}},
			Note: "请求的工具未订阅或不可用（403006）：不扣健康、不冷却、不改写错误，原样透传"},
		{ID: "tencentcloudmaas-insufficient-balance", Scope: ScopeAccount, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{402, 403}, BodyContains: []string{"403004", "insufficient balance", "欠费"}},
			Note: "账号欠费（403004）：不冷却、不隔离、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-model-access-denied", Scope: ScopeModel, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{403}, BodyContains: []string{"403001", "403002", "model access denied", "permission denied", "无权访问模型"}},
			Note: "Key 未授权该模型或套餐包不可用（403001/403002）：不冷却、不隔离、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-session-expired", Scope: ScopeAccount, Action: ActionIgnore,
			When: Match{Statuses: []int{410}, BodyContains: []string{"410001", "session expired"}},
			Note: "X-Session-ID 绑定的上游实例已下线（410001）：网关自动轮换会话代数重试，不扣健康、不隔离"},
		{ID: "tencentcloudmaas-content-filtered", Scope: ScopeAccount, Action: ActionIgnore,
			When: Match{Statuses: []int{451}},
			Note: "内容安全拦截（451001）：不扣健康、不冷却、不改写错误，原样透传"},
		{ID: "tencentcloudmaas-tpd-limit", Scope: ScopeModel, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{429}, BodyContains: []string{"429004", "tpd"}},
			Note: "每日 Token 限额（429004 TPD）：不冷却、不隔离、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-rate-limited", Scope: ScopeModel, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{429}},
			Note: "速率/RPM/TPM/并发或上游繁忙限流（429001–429006）：不冷却、不隔离、不改写错误，多号时仅本次请求换号"},
		{ID: "tencentcloudmaas-server-error", Scope: ScopeAccount, Action: ActionSwitchAccount,
			When: Match{Statuses: []int{500, 502, 503, 504}},
			Note: "上游网关或模型服务暂时异常（500001/502001 等）：不冷却、不隔离、不改写错误，多号时仅本次请求换号"},
	}
}

func DefaultTencentCloudMaaSRetryRules() []RetryRule {
	return []RetryRule{
		{ID: "tencentcloudmaas-model-unavailable", Decision: DecisionStop,
			When: Match{BodyContains: []string{"400004", "400005", "401006", "403006"}},
			Note: "模型/协议、服务 ID 或工具不受支持：换号通常无益，直接返回"},
		{ID: "tencentcloudmaas-request-error", Decision: DecisionStop,
			When: Match{Statuses: []int{400, 404, 405, 409, 410, 413, 422, 451}},
			Note: "请求参数、模型不存在、安全审查或会话下线错误停止换号；401/402/429/5xx 在安全门内允许按尝试预算换号"},
	}
}
