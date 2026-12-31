package quota

import (
	"context"
	"errors"
	"net/http"
	"time"

	"account-pool-balancer/internal/config"
)

const (
	// TencentCloudMaaSQuotaNotConnected indicates that an inference API Key on
	// Tencent Cloud TokenHub cannot query account balance/billing directly.
	TencentCloudMaaSQuotaNotConnected = "not-connected"

	// TencentCloudMaaSQuotaReason explains why balance stays unknown instead of 0.
	TencentCloudMaaSQuotaReason = "腾讯云 TokenHub 推理 API Key 无公开余额/用量查询接口，余额与账单需在腾讯云控制台或通过 CAM 管控面密钥（SecretId/SecretKey）查看。本池余额记为未知（绝非 0），仅通过 /v1/models 校验凭据并同步模型目录。"
)

// TencentCloudMaaSDiagnosis summarizes the free catalogue/auth check and
// explicit quota boundary for one account.
type TencentCloudMaaSDiagnosis struct {
	QuotaState   string    `json:"quotaState"`
	QuotaReason  string    `json:"quotaReason"`
	CatalogState string    `json:"catalogState"`
	CatalogFresh bool      `json:"catalogFresh"`
	CatalogAt    time.Time `json:"catalogAt,omitzero"`
	CatalogError string    `json:"catalogError,omitempty"`
	Models       int       `json:"models"`
}

func (s *Snapshot) TencentCloudMaaSDiagnosis(now time.Time, stale time.Duration) *TencentCloudMaaSDiagnosis {
	d := &TencentCloudMaaSDiagnosis{
		QuotaState:   TencentCloudMaaSQuotaNotConnected,
		QuotaReason:  TencentCloudMaaSQuotaReason,
		CatalogState: "unknown",
	}
	if s == nil {
		return d
	}
	d.CatalogAt, d.CatalogError = s.CatalogAt, s.CatalogError
	for _, enabled := range s.Catalog {
		if enabled {
			d.Models++
		}
	}
	d.CatalogFresh = !s.CatalogAt.IsZero() && now.Sub(s.CatalogAt) < stale && s.CatalogError == ""
	switch {
	case s.CatalogError != "":
		d.CatalogState = "failed"
	case d.CatalogFresh:
		d.CatalogState = "ok"
	case !s.CatalogAt.IsZero():
		d.CatalogState = "stale"
	}
	return d
}

// TencentCloudMaaSSource identifies the exact credential + endpoint + proxy
// origin of an account so stale catalogues and cache affinities never survive a
// credential, base URL or proxy change.
func TencentCloudMaaSSource(cfg *config.Config, a config.Account) string {
	return ResponseBindingSource(cfg, a)
}

// fetchTencentCloudMaaS reads GET {base}/models with Authorization: Bearer <key>.
// Per product/1300/78941, /v1/models authenticates the API Key (returning 401
// when invalid) and returns the available model catalogue at zero token cost.
func (p *Poller) fetchTencentCloudMaaS(ctx context.Context, cfg *config.Config, a config.Account, force bool) error {
	source := TencentCloudMaaSSource(cfg, a)
	current := p.Cfg()
	next, ok := current.Account(a.ID)
	if !ok || next.Provider != config.ProviderTencentCloudMaaS || TencentCloudMaaSSource(current, next) != source {
		return errors.New("TencentCloud MaaS account source changed; refresh again")
	}
	p.mu.Lock()
	s := p.snaps[a.ID].clone()
	p.mu.Unlock()
	if s == nil || s.CatalogSource != source {
		s = &Snapshot{CatalogSource: source}
	}
	now := time.Now()
	every := time.Duration(cfg.TencentCloudMaaS.ModelInterval()) * time.Second
	if force || s.CatalogAt.IsZero() || (every > 0 && now.Sub(s.CatalogAt) >= every) {
		hc := p.HTTPFor(a.ProxyURL)
		client := *hc
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		cat, err := FetchCatalogFull(ctx, &client, cfg.RuntimeBase(a), a.RuntimeKey, a.ID)
		now = time.Now()
		// Re-verify account source before publishing so a late response after
		// key/proxy/base change or account deletion cannot pollute state.
		latest := p.Cfg()
		cur, exists := latest.Account(a.ID)
		if !exists || cur.Provider != config.ProviderTencentCloudMaaS || TencentCloudMaaSSource(latest, cur) != source {
			return errors.New("TencentCloud MaaS account source changed during refresh")
		}
		if err != nil {
			s.CatalogError, s.LastError, s.LastErrorAt = err.Error(), err.Error(), now
			s.AuthFailed = IsAuth(err)
			s.Failures++
			s.NextAt = now.Add(backoff(s.Failures))
			p.store(a.ID, s)
			return err
		}
		// TokenHub publishes exact lowercase model IDs; preserve them verbatim.
		for id, m := range cat.Models {
			m.Base = ""
			cat.Models[id] = m
		}
		applyCatalog(s, cat, now)
		s.AuthFailed = false
		s.Failures = 0
		s.LastError, s.LastErrorAt = "", time.Time{}
		s.LastOKAt = now
	}
	s.NextAt = now.Add(time.Duration(cfg.ForProvider(config.ProviderTencentCloudMaaS).Quota.IntervalSec) * time.Second)
	p.store(a.ID, s)
	return nil
}
