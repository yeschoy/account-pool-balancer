package server

import (
	"log"
	"net/http"
	"sync"
	"sync/atomic"

	"account-pool-balancer/internal/config"
)

// Detail records (logs.detail) are built off the request path. Building one
// walks and redacts the whole request body (thBodyPreview), runs the secret
// regexes over up to the body cap and JSON-redacts the captured response; on a
// long agent conversation (≈1 MB Gemini bodies from Amp) that is tens of
// milliseconds of CPU. finish runs before the handler returns, and the client
// only sees the end of a response (the last chunk of a stream, or the whole
// buffered body of a short JSON reply) once the handler has returned, so a
// synchronous build delayed every request with detail logging on.
//
// The queue is bounded by job count and by the bytes the jobs keep alive. A
// full queue drops the detail record (counted in logs dropped) instead of
// blocking the request: a diagnostic record must never slow the link it
// describes. The request log itself is still written synchronously.
const (
	detailWorkers  = 4
	detailMaxJobs  = 512
	detailMaxBytes = 256 << 20
)

// detailInline lets package tests keep legacy immediate detail-log reads
// deterministic while opting individual servers into the real background path.
// Production leaves this hook nil.
var detailInline func(*Server) bool

type detailJob struct {
	cost  int64
	build func()
}

type detailQueue struct {
	mu      sync.RWMutex
	started atomic.Bool
	closed  bool
	ch      chan detailJob
	queued  atomic.Int64
	pending sync.WaitGroup // submitted jobs not yet finished
	workers sync.WaitGroup
}

// deferDetail runs build in the background detail workers. cost is the number
// of bytes build keeps referenced (request body, captured response). It
// reports false when the record was dropped because the queue is full or the
// server is shutting down; build is not run in that case.
func (s *Server) deferDetail(cost int64, build func()) bool {
	if detailInline != nil && detailInline(s) {
		build()
		return true
	}
	return s.enqueueDetail(cost, build)
}

func (q *detailQueue) reserveBytes(cost int64) bool {
	for {
		used := q.queued.Load()
		if cost > detailMaxBytes-used {
			return false
		}
		if q.queued.CompareAndSwap(used, used+cost) {
			return true
		}
	}
}

func (s *Server) enqueueDetail(cost int64, build func()) bool {
	q := &s.details
	if !q.started.Load() {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			s.noteDetailDropped()
			return false
		}
		if !q.started.Load() {
			q.ch = make(chan detailJob, detailMaxJobs)
			for range detailWorkers {
				q.workers.Add(1)
				go q.run(s.noteDetailDropped)
			}
			q.started.Store(true)
		}
		q.mu.Unlock()
	}
	// Hold RLock so concurrent request goroutines enqueue in parallel while
	// closeDetails acquires Lock to drain and close q.ch without racing sends.
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.closed {
		s.noteDetailDropped()
		return false
	}
	if cost < 0 {
		cost = 0
	}
	if !q.reserveBytes(cost) {
		s.noteDetailDropped()
		return false
	}
	// Reserve before publishing: a worker may complete as soon as it receives
	// the job, and queued bytes must never transiently become negative.
	q.pending.Add(1)
	select {
	case q.ch <- detailJob{cost: cost, build: build}:
		return true
	default:
		q.queued.Add(-cost)
		q.pending.Done()
		s.noteDetailDropped()
		return false
	}
}

func (q *detailQueue) run(noteDropped func()) {
	defer q.workers.Done()
	for j := range q.ch {
		func() {
			defer func() {
				if v := recover(); v != nil {
					noteDropped()
					log.Printf("detail log build panicked: %v", v)
				}
				q.queued.Add(-j.cost)
				q.pending.Done()
			}()
			j.build()
		}()
	}
}

// waitDetails blocks until every submitted detail build has finished.
func (s *Server) waitDetails() { s.details.pending.Wait() }

// closeDetails finishes the queued builds and refuses new ones. It runs before
// the log store closes, because a build appends to it.
func (s *Server) closeDetails() {
	q := &s.details
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	if q.started.Load() {
		close(q.ch)
	}
	q.mu.Unlock()
	q.workers.Wait()
}

func (s *Server) noteDetailDropped() {
	if s.logs != nil {
		s.logs.NoteDropped()
	}
}

// detailInput is what a completed request's detail record is built from. It
// owns no request-local mutable state: headers are clones, respBody is the
// capture writer's copy, and reqBody is the handler's own read (never a pooled
// buffer when the build is deferred).
type detailInput struct {
	cfg             *config.Config
	d               *detailLog
	max             int
	reqHeader       http.Header
	respHeader      http.Header
	reqBody         []byte
	respBody        []byte
	respCut         bool
	identities      []string
	upstreamPending []*pendingUpstreamDetail
}

// buildDetail redacts and appends one completion detail record.
func (s *Server) buildDetail(in detailInput) {
	cfg, d, provider := in.cfg, in.d, in.d.Provider
	if len(in.upstreamPending) > 0 {
		attempts := make([]upstreamWireLog, len(in.upstreamPending))
		for i, p := range in.upstreamPending {
			attempts[i] = p.materialize()
		}
		d.UpstreamAttempts = attempts
	}
	capturedBody := in.reqBody
	respBody := in.respBody
	switch {
	case provider == config.ProviderOpenCodeGo || provider == config.ProviderTencentCloudMaaS:
		d.RequestHeaders = maskHeadersFor(cfg, in.reqHeader, headerMaskGo, cfg.Routing.SessionHeaders)
		d.ResponseHeaders = maskHeadersFor(cfg, in.respHeader, headerMaskGo, nil)
		capturedBody = goPrivateBody(in.reqBody)
		respBody = goPrivateBody(respBody)
	case provider == config.ProviderTokenHarbor || config.IsMistralFamily(provider) || config.NativeGateway(provider):
		d.RequestHeaders = maskHeadersFor(cfg, in.reqHeader, headerMaskTH, cfg.Routing.SessionHeaders)
		d.ResponseHeaders = maskHeadersFor(cfg, in.respHeader, headerMaskTH, nil)
		var cut bool
		capturedBody, cut = thBodyPreview(in.reqBody, in.identities, in.max)
		d.RequestBodyTruncated = d.RequestBodyTruncated || cut
		respBody = thPrivateBody(respBody, in.identities)
	default:
		d.RequestHeaders = maskHeadersFor(cfg, in.reqHeader, headerMaskDefault, nil)
		d.ResponseHeaders = maskHeadersFor(cfg, in.respHeader, headerMaskDefault, nil)
	}
	var reqCut bool
	d.RequestBody, reqCut = maskBody(cfg, capturedBody, in.max)
	d.RequestBodyTruncated = d.RequestBodyTruncated || reqCut
	d.ResponseBody, _ = maskBody(cfg, respBody, len(respBody))
	d.ResponseBodyTruncated = in.respCut
	s.logs.Append("details", d.TS, d)
}
