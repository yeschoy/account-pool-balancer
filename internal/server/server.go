// Package server wires the pieces: the downstream /v1 proxy, the admin API
// and console, metadata persistence and the outbound transports.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/deploysignupstore"
	"account-pool-balancer/internal/factoryauth"
	"account-pool-balancer/internal/fsutil"
	"account-pool-balancer/internal/logstore"
	"account-pool-balancer/internal/mistralsignupstore"
	"account-pool-balancer/internal/pool"
	"account-pool-balancer/internal/quota"
	"account-pool-balancer/internal/stats"
	"account-pool-balancer/internal/thsignupstore"
)

type metadata struct {
	Version        int                        `json:"version"`
	RoutingSecret  string                     `json:"routingSecret"`
	Pool           pool.Export                `json:"pool"`
	Quota          map[string]*quota.Snapshot `json:"quota"`
	Stats          stats.Export               `json:"stats"`
	MistralLayouts []mistralLayoutRecord      `json:"mistralLayouts,omitempty"`
}

type Server struct {
	dataDir        string
	cfg            *config.Store
	pool           *pool.Pool
	quota          *quota.Poller
	logs           *logstore.Store
	details        detailQueue // background detail-log builds; see detail_async.go
	usageCache     factoryUsageCache
	stats          *stats.Stats
	secret         []byte
	mistralAudit   *mistralCacheAudit // opt-in, per-key/TTL/budget bounded; no routing effect
	mistralLayouts *mistralLayouts    // bounded type/length/digest replay metadata, no text
	// mistralCacheRange is the VIP pool's per-session reported cache range
	// and real-cache drop tracker; memory-only.
	mistralCacheRange *mistralCacheRange
	// mistralTypeRead serializes the on-demand one-off key-type read that the
	// plan-key mode needs for an account whose quota was never read.
	mistralTypeRead flightSet

	poolWorkMu     sync.Mutex
	poolWork       map[string]context.Context
	poolWorkCancel map[string]context.CancelFunc

	requestMu      sync.RWMutex
	draining       bool
	requests       sync.WaitGroup
	requestContext context.Context
	cancelRequests context.CancelFunc

	tmu         sync.Mutex // cold creation / config invalidation only
	transports  sync.Map   // string -> *http.Transport; hits do not serialize requests
	proxyHealth struct {
		sync.Mutex
		states         map[string]proxyHealthView
		unhealthyUntil atomic.Int64 // max CooldownUntil unix nano among unhealthy proxies
	}

	goEgress struct {
		sync.Mutex
		entries    map[string]*goEgressEntry
		hasEntries atomic.Bool
	}

	tcmaasSessions tcmaasSessionTracker

	models struct {
		sync.Mutex
		entries     map[modelsKey]modelsEntry
		inflight    map[modelsKey]*modelsCall
		openCodeSig map[string]openCodeModelsSig
	}

	admin   *adminAuth
	devices *deviceFlows
	// Factory device-login flows and per-account refresh locks.
	factoryLogins    *factoryLoginFlows
	factoryAuthBase  string
	factoryTokenMu   sync.Mutex
	factoryTokenLock map[string]*sync.Mutex
	factoryEgressSeq atomic.Uint64
	factoryBetas     factoryBetaMemory
	// openAuth only rate-limits failed import-key authentications.
	openAuth *adminAuth
	// staging holds open-endpoint imports that collide with an account.
	staging *staging
	// imports logs every import call: caller IP, time, account counts.
	imports *importLog
	// Mistral 注册机：加密存储 + 单并发管理器，均懒初始化
	mistralMu       sync.Mutex
	mistralStoreRef *mistralsignupstore.Store
	mistralMgrRef   *mistralManager
	// Deploy 注册机：复用 mistralMu 保护懒初始化，存储与并发独立
	deployStoreRef *deploysignupstore.Store
	deployMgrRef   *deployManager
	// Token Harbor: the registration machine's store and its concurrency
	// budget (both created on first use).
	thStoreMu sync.Mutex
	thSignups *thsignupstore.Store
	thRegMu   sync.Mutex
	thReg     *thRegistrar
	// Local admission/return commits are serialized; upstream checks never hold it.
	thAdmissionMu      sync.Mutex
	mistralBuffered    atomic.Int64 // input/prepared/response/queued-event wire bytes
	mistralVIPBuffered atomic.Int64 // independent VIP pool wire byte budget
	thBuffered         atomic.Int64
	thBufferLimit      int64
	// The registration log, kept live for the console's tail panel.
	thLogMu sync.Mutex
	thLogs  *thLogHub
	// thTasks counts running registration goroutines. They outlive the HTTP
	// request that queued them, so shutdown must wait for them the same way
	// it waits for in-flight requests before closing the log store.
	thTasks sync.WaitGroup
	// thStopping is closed at shutdown: a task that has not started yet
	// gives up instead of queueing behind a store that is closing.
	thStopping chan struct{}
	thStopOnce sync.Once
	// metaDirty: quota, config or the routing secret changed (saved on the next
	// tick). statsDirty: only the rolling counters changed (saved every
	// sampleSaveEvery at most).
	metaMu        sync.Mutex
	metaDirty     atomic.Bool
	statsDirty    atomic.Bool
	handoffFrozen     atomic.Bool
	metaSavedAt       time.Time // protected by metaMu
	started           time.Time
	slot              string
	revision          string
	gatewayControlURL string
	gatewayTokenFile  string
}

const (
	countersSaveEvery = 5 * time.Second
	metaCheckEvery    = 15 * time.Second
	sampleSaveEvery   = time.Minute
)

// Options for New; zero values are fine.
type Options struct {
	// AdminUsername initializes the admin username when none is set yet.
	AdminUsername string
	// AdminPassword initializes the admin password when none is set yet.
	AdminPassword          string
	TokenHarborBufferedMB  int    // 0 uses 2048 MiB, capped at a third of GOMEMLIMIT
	MistralCacheAuditKeyID string // optional exact downstream Key ID; 30 min / 128 requests
	Slot                   string // optional blue/green slot identifier ("blue" or "green")
	Revision               string // build git revision shown in gateway slot status
	Standby                bool   // start in warm standby (no quota polling / metadata writes until promoted)
	GatewayControlURL      string // optional internal gateway control API base URL
	GatewayTokenFile       string // optional shared bearer token file for gateway control/internal auth
}

func New(dataDir string, opt Options) (*Server, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	store, err := config.Load(filepath.Join(dataDir, "config.json"))
	if err != nil {
		return nil, err
	}
	audit, err := newMistralCacheAudit(store.Get(), opt.MistralCacheAuditKeyID, time.Now())
	if err != nil {
		return nil, err
	}
	bufferMB := opt.TokenHarborBufferedMB
	if bufferMB == 0 {
		bufferMB = 2048
	}
	if bufferMB < 1 || bufferMB > 65536 {
		return nil, errors.New("TokenHarborBufferedMB must be 1..65536")
	}
	bufferLimit := int64(bufferMB) << 20
	if soft := debug.SetMemoryLimit(-1); soft > 0 && soft/3 < bufferLimit {
		bufferLimit = max(1<<20, soft/3)
	}
	s := &Server{
		dataDir:           dataDir,
		cfg:               store,
		stats:             stats.New(),
		started:           time.Now(),
		thBufferLimit:     bufferLimit,
		mistralAudit:      audit,
		mistralCacheRange: newMistralCacheRange(),
		slot:              strings.TrimSpace(opt.Slot),
		revision:          strings.TrimSpace(opt.Revision),
		gatewayControlURL: strings.TrimSpace(opt.GatewayControlURL),
		gatewayTokenFile:  strings.TrimSpace(opt.GatewayTokenFile),
	}
	s.requestContext, s.cancelRequests = context.WithCancel(context.Background())
	s.thStopping = make(chan struct{})
	s.quota = quota.NewPoller(store.Get, s.httpClient)
	s.quota.TokenHarborFetch = s.fetchTHObservation
	s.quota.FactoryHTTPFor = s.factoryHTTPClient
	s.quota.FactoryToken = s.factoryAccountToken
	s.quota.DeployHTTPFor = s.deployHTTPClient
	s.quota.OpenCodeHTTPFor = s.openCodeHTTPClient
	s.quota.GoEgressCheck = func(ctx context.Context, cfg *config.Config, a config.Account) error {
		return s.ensureGoEgress(ctx, cfg, a, false)
	}
	s.quota.OnUpdate = func(id string) {
		s.metaDirty.Store(true)
		s.invalidateAccountModels(id)
	}
	s.pool = pool.New(s.quota.View)
	s.pool.ConfigureBindings(store.Get())

	valid := map[string]bool{}
	for _, a := range store.Get().Accounts {
		valid[a.ID] = true
	}
	var md metadata
	switch err := fsutil.ReadJSON(filepath.Join(dataDir, "metadata.json"), &md); {
	case errors.Is(err, fsutil.ErrNotExist):
		md = metadata{Version: 1}
	case err != nil:
		return nil, err
	}
	if md.RoutingSecret == "" {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		md.RoutingSecret = hex.EncodeToString(b)
		s.metaDirty.Store(true)
	}
	if s.secret, err = hex.DecodeString(md.RoutingSecret); err != nil || len(s.secret) < 16 {
		return nil, errors.New("metadata.json: invalid routingSecret")
	}
	s.mistralLayouts = newMistralLayouts(s.secret)
	if err := s.mistralLayouts.importRecords(md.MistralLayouts); err != nil {
		return nil, err
	}
	s.pool.ImportState(md.Pool, valid)
	s.pool.ImportMistralBindings(md.Pool.MistralBindings, store.Get())
	quotas := map[string]*quota.Snapshot{}
	for id, q := range md.Quota {
		if valid[id] {
			if a, ok := store.Get().Account(id); ok && (a.Provider == config.ProviderTokenHarbor || a.Provider == config.ProviderOllama || config.NativeGateway(a.Provider)) && (q == nil || q.CatalogSource != quota.ResponseBindingSource(store.Get(), a)) {
				continue
			}
			quotas[id] = q
		}
	}
	s.quota.Load(quotas)
	s.stats.Import(md.Stats)

	var cnt pool.Counters
	switch err := fsutil.ReadJSON(filepath.Join(dataDir, "selection-counters.json"), &cnt); {
	case errors.Is(err, fsutil.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := s.pool.ImportCounters(cnt, valid); err != nil {
			return nil, err
		}
	}

	s.logs, err = logstore.Open(filepath.Join(dataDir, "logs"), func() logstore.Limits {
		l := s.cfg.Get().Logs
		return logstore.Limits{RetentionDays: l.RetentionDays, MaxTotalBytes: int64(l.MaxTotalMB) << 20,
			MaxRecords: map[string]int{"requests": l.MaxRequests, "errors": l.MaxErrors, "details": l.MaxDetails, "tokenharbor": 20000}}
	})
	if err != nil {
		return nil, err
	}
	if !s.stats.HasLifetime() {
		started := time.Now()
		if n, err := s.seedCacheLifetime(); err != nil {
			log.Printf("cache lifetime: seeding from request logs failed, counting from now: %v", err)
		} else {
			log.Printf("cache lifetime: seeded %d measured requests from request logs in %s", n, time.Since(started).Round(time.Millisecond))
		}
	}
	s.admin = newAdminAuth(filepath.Join(dataDir, "sessions.json"))
	s.openAuth = newAdminAuth("")
	s.devices = newDeviceFlows()
	s.factoryLogins = newFactoryLoginFlows()
	s.factoryAuthBase = factoryauth.DefaultBase
	s.factoryTokenLock = map[string]*sync.Mutex{}
	if s.staging, err = loadStaging(stagingPath(dataDir)); err != nil {
		return nil, err
	}
	if s.imports, err = loadImportLog(importLogPath(dataDir)); err != nil {
		return nil, err
	}
	if opt.AdminUsername != "" && store.Get().Admin.Username == "" {
		u := strings.TrimSpace(opt.AdminUsername)
		if !viewerNameRe.MatchString(u) {
			return nil, errors.New("invalid AdminUsername")
		}
		if _, err := store.Update(-1, func(c *config.Config) error { c.Admin.Username = u; return nil }); err != nil {
			return nil, err
		}
	}
	if opt.AdminPassword != "" && store.Get().Admin.PasswordHash == "" {
		hash, err := hashPassword(opt.AdminPassword)
		if err != nil {
			return nil, err
		}
		if _, err := store.Update(-1, func(c *config.Config) error { c.Admin.PasswordHash = hash; return nil }); err != nil {
			return nil, err
		}
	}
	store.OnChange = s.onConfigChange
	if opt.Standby {
		s.handoffFrozen.Store(true)
		s.quota.SetPaused(true)
		s.logs.SetHandoff(true)
		return s, nil
	}
	return s, s.saveMetadata(true)
}

// onConfigChange drops what depends on a changed or removed account.
func (s *Server) onConfigChange(old, next *config.Config) {
	if !reflect.DeepEqual(old.PoolSwitches, next.PoolSwitches) {
		s.reconcilePoolWork(next)
		s.quota.PoolChanged(old, next)
	}
	s.pool.ConfigureBindings(next)
	s.pruneMistralTransports(old, next)
	s.pruneNativeChatTransports(old, next)
	s.pruneOpenCodeTransports(old, next)
	if old.Upstream.OllamaBase != next.Upstream.OllamaBase || !reflect.DeepEqual(old.OpenCode, next.OpenCode) || old.TokenHarbor.BaseURL != next.TokenHarbor.BaseURL || old.Factory.BaseURL != next.Factory.BaseURL || old.Factory.EffectiveInferenceBase() != next.Factory.EffectiveInferenceBase() || !reflect.DeepEqual(old.Factory.Models, next.Factory.Models) || old.Deploy.BaseURL != next.Deploy.BaseURL || old.Mistral.BaseURL != next.Mistral.BaseURL || old.MistralVIP.BaseURL != next.MistralVIP.BaseURL || old.ModelStudio.Region != next.ModelStudio.Region || !reflect.DeepEqual(old.ModelStudio.PlanOverrides, next.ModelStudio.PlanOverrides) || !reflect.DeepEqual(old.Accounts, next.Accounts) {
		s.resetModels()
	}
	if old.Routing.DirectMaxConns != next.Routing.DirectMaxConns || old.Routing.ProxyMaxConns != next.Routing.ProxyMaxConns {
		s.tmu.Lock()
		s.transports.Range(func(_, value any) bool {
			value.(*http.Transport).CloseIdleConnections()
			return true
		})
		s.transports.Clear()
		s.tmu.Unlock()
	}
	for _, a := range old.Accounts {
		n, ok := next.Account(a.ID)
		if (a.Provider == config.ProviderTokenHarbor || config.IsMistralFamily(a.Provider) || a.Provider == config.ProviderOllama || config.NativeGateway(a.Provider)) && ok && quota.ResponseBindingSource(old, a) != quota.ResponseBindingSource(next, n) {
			s.quota.Forget(a.ID)
			s.pool.Invalidate(a.ID, false)
		}
		if a.Provider == config.ProviderOpenDesign && ok && (n.Provider != a.Provider || quota.OpenDesignSource(old, a) != quota.OpenDesignSource(next, n)) {
			s.quota.Forget(a.ID)
		}
		capabilitiesChanged := old.OpenCode.CapabilitiesURL != next.OpenCode.CapabilitiesURL || old.OpenCode.ZenDocsURL != next.OpenCode.ZenDocsURL || old.OpenCode.GoDocsURL != next.OpenCode.GoDocsURL || !reflect.DeepEqual(old.OpenCode.ProtocolBases(a.Provider), next.OpenCode.ProtocolBases(n.Provider))
		if config.IsOpenCode(a.Provider) && ok && (a.RuntimeKey != n.RuntimeKey || a.ProxyURL != n.ProxyURL || a.EgressIP != n.EgressIP || a.Provider != n.Provider || old.RuntimeBase(a) != next.RuntimeBase(n) || capabilitiesChanged) {
			s.quota.Forget(a.ID)
			s.pool.Invalidate(a.ID, false)
		}
		if config.IsOpenCode(a.Provider) && ok && !reflect.DeepEqual(old.OpenCode, next.OpenCode) {
			s.quota.RefreshSession(a.ID)
		}
		switch {
		case !ok:
			s.pool.Invalidate(a.ID, true)
			s.quota.Forget(a.ID)
			s.stats.Forget(a.ID)
		case n.RuntimeKey != a.RuntimeKey || n.ProxyURL != a.ProxyURL || n.Group != a.Group:
			s.pool.Invalidate(a.ID, false)
			if n.ControlKey != a.ControlKey || n.ProxyURL != a.ProxyURL {
				s.quota.Forget(a.ID)
			}
		case n.ControlKey != a.ControlKey:
			s.quota.Forget(a.ID)
		case !n.Enabled && a.Enabled:
			s.pool.Invalidate(a.ID, false)
		}
	}
	for _, a := range next.Accounts {
		if config.IsOpenCode(a.Provider) && next.OpenCode.Enabled {
			if o, ok := old.Account(a.ID); !ok || o.RuntimeKey != a.RuntimeKey || o.ProxyURL != a.ProxyURL || old.RuntimeBase(o) != next.RuntimeBase(a) {
				s.quota.RefreshSession(a.ID)
			}
		}
		if a.Provider == config.ProviderOllama && next.Quota.Enabled {
			if o, ok := old.Account(a.ID); !ok || quota.ResponseBindingSource(old, o) != quota.ResponseBindingSource(next, a) {
				s.quota.RefreshSession(a.ID)
			}
		}
		if a.Provider == config.ProviderTokenHarbor {
			if o, ok := old.Account(a.ID); !ok || o.RuntimeKey != a.RuntimeKey || o.ProxyURL != a.ProxyURL || old.TokenHarbor.BaseURL != next.TokenHarbor.BaseURL || old.TokenHarbor.AccountInterval() != next.TokenHarbor.AccountInterval() {
				s.quota.RefreshSession(a.ID)
			}
		}
		if a.Provider == config.ProviderFactory && next.Factory.EffectiveQuota().Enabled {
			if o, ok := old.Account(a.ID); !ok || quota.ResponseBindingSource(old, o) != quota.ResponseBindingSource(next, a) || old.Factory.EffectiveQuota() != next.Factory.EffectiveQuota() {
				s.quota.RefreshSession(a.ID)
			}
		}
		if a.Provider == config.ProviderDeploy && next.ForProvider(a.Provider).Quota.Enabled {
			if o, ok := old.Account(a.ID); !ok || quota.ResponseBindingSource(old, o) != quota.ResponseBindingSource(next, a) || old.Deploy.ModelSyncSec != next.Deploy.ModelSyncSec || old.ForProvider(a.Provider).Quota != next.ForProvider(a.Provider).Quota {
				s.quota.RefreshSession(a.ID)
			}
		}
		if a.Provider == config.ProviderModelStudio {
			// A key, route, plan or region change moves the catalogue host,
			// so the old catalogue (and the auth verdict read with it) must
			// not survive.
			if o, ok := old.Account(a.ID); !ok || o.RuntimeKey != a.RuntimeKey || o.ProxyURL != a.ProxyURL ||
				old.ModelStudioPlan(o) != next.ModelStudioPlan(a) || old.RuntimeBase(o) != next.RuntimeBase(a) {
				s.quota.Forget(a.ID)
				s.quota.RefreshSession(a.ID)
			}
		}
		if a.Provider == config.ProviderTencentCloudMaaS {
			if o, ok := old.Account(a.ID); !ok || quota.ResponseBindingSource(old, o) != quota.ResponseBindingSource(next, a) || old.TencentCloudMaaS.ModelSyncSec != next.TencentCloudMaaS.ModelSyncSec || old.ForProvider(a.Provider).Quota != next.ForProvider(a.Provider).Quota {
				if !ok || quota.ResponseBindingSource(old, o) != quota.ResponseBindingSource(next, a) {
					s.quota.Forget(a.ID)
				}
				if next.ForProvider(a.Provider).Quota.Enabled {
					s.quota.RefreshSession(a.ID)
				}
			}
		}
		if config.IsMistralFamily(a.Provider) && next.ForProvider(a.Provider).Quota.Enabled {
			if o, ok := old.Account(a.ID); !ok || quota.ResponseBindingSource(old, o) != quota.ResponseBindingSource(next, a) || old.ForProvider(a.Provider).Quota != next.ForProvider(a.Provider).Quota || old.MistralFor(a.Provider).ModelInterval() != next.MistralFor(a.Provider).ModelInterval() {
				s.quota.RefreshSession(a.ID)
			}
		}
		if _, ok := old.Account(a.ID); !ok && a.ControlKey != "" {
			s.quota.Refresh(a.ID)
		} else if o, _ := old.Account(a.ID); o.ControlKey != a.ControlKey && a.ControlKey != "" {
			s.quota.Refresh(a.ID)
		}
	}
	s.pool.ReconcileMistralBindings(next)
	s.metaDirty.Store(true)
}

// saveMetadata writes metadata.json when it changed. What steers routing
// (cooldowns, quarantines, quota, config) is written right away; the rolling
// counters every request touches (stats, health samples) wait for
// sampleSaveEvery, so steady traffic doesn't rewrite the file on every tick.
func (s *Server) saveMetadataLocked(force bool) error {
	if s.handoffFrozen.Load() {
		return nil
	}
	states, samples := s.pool.Dirty()
	samples = samples || s.statsDirty.Load() || s.mistralLayouts.dirty()
	if !force && !states && !s.metaDirty.Load() && !(samples && time.Since(s.metaSavedAt) >= sampleSaveEvery) {
		return nil
	}
	s.metaDirty.Store(false)
	s.statsDirty.Store(false)
	exp, _ := s.pool.ExportState()
	md := metadata{Version: 1, RoutingSecret: hex.EncodeToString(s.secret), Pool: exp, Quota: s.quota.All(), Stats: s.stats.Export(), MistralLayouts: s.mistralLayouts.export()}
	if err := fsutil.WriteJSONCompactAtomic(filepath.Join(s.dataDir, "metadata.json"), md); err != nil {
		s.metaDirty.Store(true)
		return err
	}
	s.metaSavedAt = time.Now()
	return nil
}

func (s *Server) saveMetadata(force bool) error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.saveMetadataLocked(force)
}

func (s *Server) saveCountersLocked(force bool) error {
	if s.handoffFrozen.Load() {
		return nil
	}
	c, changed := s.pool.ExportCounters(force)
	if !changed {
		return nil
	}
	return fsutil.WriteJSONCompactAtomic(filepath.Join(s.dataDir, "selection-counters.json"), c)
}

func (s *Server) saveCounters(force bool) error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.saveCountersLocked(force)
}

// BeginHandoff prepares this instance for blue/green cutover while keeping live
// HTTP traffic running: it pauses background quota polling and log retention
// pruning, flushes metadata/counters once so the incoming slot loads fresh
// state, and freezes further writes so exiting after cutover cannot clobber the
// new active slot's state.
func (s *Server) BeginHandoff() error {
	s.quota.SetPaused(true)
	s.logs.SetHandoff(true)
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.handoffFrozen.Load() {
		return nil
	}
	var firstErr error
	if err := s.saveCountersLocked(true); err != nil {
		firstErr = err
	}
	if err := s.saveMetadataLocked(true); err != nil && firstErr == nil {
		firstErr = err
	}
	s.handoffFrozen.Store(true)
	return firstErr
}

// IsStandby reports whether this instance has paused polling and frozen shared
// state writes (either booted with ODB_STANDBY=1 or demoted via BeginHandoff).
func (s *Server) IsStandby() bool {
	return s.handoffFrozen.Load()
}

// CancelHandoff reverses BeginHandoff if the incoming slot failed startup
// before traffic was switched, resuming normal persistence and quota polling.
func (s *Server) CancelHandoff() {
	s.metaMu.Lock()
	s.handoffFrozen.Store(false)
	s.metaMu.Unlock()
	s.logs.SetHandoff(false)
	s.quota.SetPaused(false)
}

// PromoteFromStandby transitions a warm standby slot into active service: it
// reloads the latest config, persisted metadata/counters, and admin sessions
// flushed by the outgoing active slot, then unfreezes writes and quota polling.
func (s *Server) PromoteFromStandby() error {
	if err := s.cfg.Reload(); err != nil {
		return err
	}
	cfg := s.cfg.Get()
	valid := map[string]bool{}
	for _, a := range cfg.Accounts {
		valid[a.ID] = true
	}
	s.metaMu.Lock()
	var md metadata
	if err := fsutil.ReadJSON(filepath.Join(s.dataDir, "metadata.json"), &md); err == nil {
		if md.MistralLayouts != nil {
			_ = s.mistralLayouts.importRecords(md.MistralLayouts)
		}
		s.pool.ImportState(md.Pool, valid)
		s.pool.ImportMistralBindings(md.Pool.MistralBindings, cfg)
		quotas := map[string]*quota.Snapshot{}
		for id, q := range md.Quota {
			if valid[id] {
				if a, ok := cfg.Account(id); ok && (a.Provider == config.ProviderTokenHarbor || a.Provider == config.ProviderOllama || config.NativeGateway(a.Provider)) && (q == nil || q.CatalogSource != quota.ResponseBindingSource(cfg, a)) {
					continue
				}
				quotas[id] = q
			}
		}
		s.quota.Load(quotas)
		s.stats.Import(md.Stats)
	}
	var cnt pool.Counters
	if err := fsutil.ReadJSON(filepath.Join(s.dataDir, "selection-counters.json"), &cnt); err == nil {
		_ = s.pool.ImportCounters(cnt, valid)
	}
	s.handoffFrozen.Store(false)
	s.metaMu.Unlock()

	s.admin.reloadFromDisk()
	s.logs.SetHandoff(false)
	s.quota.SetPaused(false)
	return nil
}

// Run starts the background loops until ctx ends, then flushes state.
func (s *Server) Run(ctx context.Context) {
	quotaDone := make(chan struct{})
	go func() { defer close(quotaDone); s.quota.Run(ctx) }()
	counters := time.NewTicker(countersSaveEvery)
	meta := time.NewTicker(metaCheckEvery)
	defer counters.Stop()
	defer meta.Stop()
	for {
		select {
		case <-ctx.Done():
			s.drainRequests() // cancel inference, release leases, then persist and close logs
			<-quotaDone
			if err := s.saveCounters(true); err != nil {
				log.Printf("save counters: %v", err)
			}
			if err := s.saveMetadata(true); err != nil {
				log.Printf("save metadata: %v", err)
			}
			s.stopTokenHarbor()
			s.closeDetails() // queued detail builds append to logs
			s.logs.Close()
			return
		case <-counters.C:
			if err := s.saveCounters(false); err != nil {
				log.Printf("save counters: %v", err)
			}
		case <-meta.C:
			s.mistralAudit.expire(time.Now())
			if err := s.saveMetadata(false); err != nil {
				log.Printf("save metadata: %v", err)
			}
		}
	}
}

// Reload rereads config.json (SIGHUP); in-flight requests keep their snapshot.
func (s *Server) Reload() error { return s.cfg.Reload() }

func (s *Server) transport(proxyURL string) *http.Transport {
	return s.transportFor(proxyURL, s.cfg.Get().Routing, proxyURL)
}

func (s *Server) transportFor(proxyURL string, cfg config.Routing, key string) *http.Transport {
	if t, ok := s.transports.Load(key); ok {
		return t.(*http.Transport)
	}
	s.tmu.Lock()
	defer s.tmu.Unlock()
	if t, ok := s.transports.Load(key); ok {
		return t.(*http.Transport)
	}
	maxPerHost := cfg.DirectMaxConns
	if proxyURL != "" {
		maxPerHost = cfg.ProxyMaxConns
	}
	t := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          max(1024, maxPerHost),
		MaxIdleConnsPerHost:   maxPerHost,
		MaxConnsPerHost:       maxPerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		ReadBufferSize:        64 << 10,
		WriteBufferSize:       64 << 10,
	}
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			// never fall back to a direct connection
			t.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("invalid proxy URL") }
		} else {
			t.Proxy = http.ProxyURL(u)
		}
	}
	s.transports.Store(key, t)
	return t
}

func (s *Server) httpClient(proxyURL string) *http.Client {
	return &http.Client{Transport: s.transport(proxyURL)}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/", s.handleV1)
	mux.HandleFunc("GET /v1/pool-capabilities", s.handlePoolCapabilities)
	mux.HandleFunc("/v1/responses/ws", s.handleFactoryResponsesWS)
	mux.HandleFunc("/v1beta/", s.handleV1Beta)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("POST /open/v1/accounts/import", s.handleOpenImport)
	s.registerInternalGateway(mux)
	s.registerAdmin(mux)
	return s.trackRequests(securityHeaders(mux))
}

func (s *Server) trackRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requestMu.RLock()
		if s.draining {
			s.requestMu.RUnlock()
			writeLocalError(w, "openai", http.StatusServiceUnavailable, "api_error", "server_draining", "server is shutting down", 1)
			return
		}
		s.requests.Add(1)
		s.requestMu.RUnlock()
		defer s.requests.Done()
		ctx, cancel := context.WithCancel(r.Context())
		stop := context.AfterFunc(s.requestContext, cancel)
		defer stop()
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// stopTokenHarbor cancels and waits for background registrations, so nothing
// writes to the log store after it closes.
func (s *Server) stopTokenHarbor() {
	s.thStopOnce.Do(func() {
		if s.thStopping != nil {
			close(s.thStopping)
		}
	})
	done := make(chan struct{})
	go func() { s.thTasks.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		log.Printf("tokenharbor: registrations still running after shutdown wait")
	}
}

func (s *Server) drainRequests() {
	// Exclusive lock guarantees every in-flight RLock has finished requests.Add(1)
	// before requests.Wait() begins, without serializing concurrent requests.
	s.requestMu.Lock()
	s.draining = true
	s.requestMu.Unlock()
	s.cancelRequests()
	s.requests.Wait()
}
