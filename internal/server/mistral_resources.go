package server

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"account-pool-balancer/internal/config"
)

var errMistralBufferLimit = errors.New("Mistral gateway byte budget exhausted")

const (
	mistralEventPoolInitCap = 1024
	mistralEventPoolMaxCap  = 64 << 10
)

var mistralEventBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, mistralEventPoolInitCap)
		return &b
	},
}

const mistralStreamCreditMax = 16 << 10

type mistralBuffer struct {
	server    *Server
	cfg       *config.Config
	provider  string
	counter   *atomic.Int64
	stream    *mistralStreamBudget
	bytes     int64
	data      []byte
	poolEvent bool
}

// mistralStreamBudget caches the effective byte limit once per SSE stream and
// recycles a small stream-local byte credit across sequential events, avoiding
// per-chunk global atomic CAS and runtime.SetMemoryLimit calls under high
// streaming concurrency while preserving exact aggregate budget enforcement.
type mistralStreamBudget struct {
	server   *Server
	cfg      *config.Config
	provider string
	counter  *atomic.Int64
	limit    int64
	mu       sync.Mutex
	avail    int64
}

func (s *Server) newMistralStreamBudget(cfg *config.Config, provider string) *mistralStreamBudget {
	return &mistralStreamBudget{
		server:   s,
		cfg:      cfg,
		provider: provider,
		counter:  s.mistralBufferCounter(provider),
		limit:    s.mistralBufferLimitFor(cfg, provider),
	}
}

func reserveCounter(counter *atomic.Int64, limit, n int64) bool {
	if n < 0 {
		return false
	}
	if n == 0 {
		return true
	}
	for {
		used := counter.Load()
		if n > limit-used {
			return false
		}
		if counter.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

func (sb *mistralStreamBudget) reserve(n int64) bool {
	if n <= 0 {
		return n == 0
	}
	sb.mu.Lock()
	if sb.avail >= n {
		sb.avail -= n
		sb.mu.Unlock()
		return true
	}
	take := sb.avail
	sb.avail = 0
	sb.mu.Unlock()
	need := n - take
	if reserveCounter(sb.counter, sb.limit, need) {
		return true
	}
	if take > 0 {
		sb.mu.Lock()
		sb.avail += take
		sb.mu.Unlock()
	}
	return false
}

func (sb *mistralStreamBudget) release(n int64) {
	if n <= 0 {
		return
	}
	var ret int64
	sb.mu.Lock()
	room := mistralStreamCreditMax - sb.avail
	if room > 0 {
		keep := min(n, room)
		sb.avail += keep
		ret = n - keep
	} else {
		ret = n
	}
	sb.mu.Unlock()
	if ret > 0 {
		sb.counter.Add(-ret)
	}
}

func (sb *mistralStreamBudget) close() {
	sb.mu.Lock()
	rem := sb.avail
	sb.avail = 0
	sb.mu.Unlock()
	if rem > 0 {
		sb.counter.Add(-rem)
	}
}

func (s *Server) mistralBufferCounter(provider string) *atomic.Int64 {
	if provider == config.ProviderMistralVIP {
		return &s.mistralVIPBuffered
	}
	return &s.mistralBuffered
}

func (s *Server) mistralBufferLimit(cfg *config.Config) int64 {
	return s.mistralBufferLimitFor(cfg, config.ProviderMistral)
}

func (s *Server) mistralBufferLimitFor(cfg *config.Config, provider string) int64 {
	limit := int64(cfg.MistralFor(provider).EffectivePerformance().MaxBufferedMB) << 20
	if s.cfg != nil {
		limit = min(limit, int64(s.cfg.Get().MistralFor(provider).EffectivePerformance().MaxBufferedMB)<<20)
	}
	if soft := debug.SetMemoryLimit(-1); soft > 0 {
		limit = min(limit, max(1<<20, soft/3))
	}
	return limit
}

func (b *mistralBuffer) budgetCounter() *atomic.Int64 {
	if b.counter != nil {
		return b.counter
	}
	return b.server.mistralBufferCounter(b.provider)
}

func (b *mistralBuffer) reserve(n int64) bool {
	if b.stream != nil {
		if !b.stream.reserve(n) {
			return false
		}
		b.bytes += n
		return true
	}
	limit := b.server.mistralBufferLimitFor(b.cfg, b.provider)
	if !reserveCounter(b.budgetCounter(), limit, n) {
		return false
	}
	b.bytes += n
	return true
}

func (b *mistralBuffer) releasePartial(n int64) {
	if b == nil || n <= 0 || b.bytes <= 0 {
		return
	}
	drop := min(n, b.bytes)
	if b.stream != nil {
		b.stream.release(drop)
	} else {
		b.budgetCounter().Add(-drop)
	}
	b.bytes -= drop
}

func (b *mistralBuffer) release() {
	if b.bytes != 0 {
		if b.stream != nil {
			b.stream.release(b.bytes)
		} else {
			b.budgetCounter().Add(-b.bytes)
		}
		b.bytes = 0
	}
	if b.poolEvent {
		buf := b.data
		b.poolEvent = false
		b.data = nil
		if cap(buf) > 0 && cap(buf) <= mistralEventPoolMaxCap {
			buf = buf[:0]
			mistralEventBufPool.Put(&buf)
		}
		return
	}
	b.data = nil
}
func (b *mistralBuffer) append(p []byte, maxBytes int64) error {
	need := len(b.data) + len(p)
	if int64(need) > maxBytes {
		return errEventTooLarge
	}
	if need > cap(b.data) {
		next := max(256, max(need, cap(b.data)*2))
		if int64(next) > maxBytes {
			next = int(maxBytes)
		}
		if !b.reserve(int64(next)) {
			return errMistralBufferLimit
		}
		data := make([]byte, len(b.data), next)
		copy(data, b.data)
		old := int64(cap(b.data))
		if old > 0 {
			b.releasePartial(old)
		}
		if b.poolEvent && cap(b.data) > 0 && cap(b.data) <= mistralEventPoolMaxCap {
			prev := b.data[:0]
			mistralEventBufPool.Put(&prev)
		}
		b.data = data
	}
	b.data = append(b.data, p...)
	return nil
}
func (s *Server) readMistralBody(w http.ResponseWriter, r *http.Request, cfg *config.Config) ([]byte, *mistralBuffer, error) {
	return s.readMistralBodyFor(w, r, cfg, config.ProviderMistral)
}
func (s *Server) readMistralBodyFor(w http.ResponseWriter, r *http.Request, cfg *config.Config, provider string) ([]byte, *mistralBuffer, error) {
	b := &mistralBuffer{server: s, cfg: cfg, provider: provider, counter: s.mistralBufferCounter(provider)}
	limit := int64(cfg.Routing.MaxBodyMB) << 20
	if r.ContentLength > limit {
		return nil, b, &http.MaxBytesError{Limit: limit}
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(time.Duration(cfg.Mistral.EffectivePerformance().UploadTimeoutSec) * time.Second))
	complete := false
	defer func() {
		if complete {
			_ = rc.SetReadDeadline(time.Time{})
		} else {
			// Do not clear an expired deadline before net/http's unread-body
			// cleanup, which would otherwise block sending the local rejection.
			_ = rc.SetReadDeadline(time.Now())
			if r.ProtoMajor < 2 {
				w.Header().Set("Connection", "close")
			}
		}
	}()
	rd := http.MaxBytesReader(w, r.Body, limit)
	if r.ContentLength >= 0 {
		if !b.reserve(r.ContentLength) {
			return nil, b, errMistralBufferLimit
		}
		b.data = make([]byte, int(r.ContentLength))
		nread, err := io.ReadFull(rd, b.data)
		if err == nil {
			var extra [1]byte
			n, e := rd.Read(extra[:])
			if n != 0 {
				err = errTHBodyLength
			} else if e != nil && e != io.EOF {
				err = e
			}
		}
		complete = err == nil
		return b.data[:nread], b, err
	}
	var chunk [32 << 10]byte
	for {
		n, err := rd.Read(chunk[:])
		if n > 0 {
			if e := b.append(chunk[:n], limit); e != nil {
				return nil, b, e
			}
		}
		if err == io.EOF {
			complete = true
			return b.data, b, nil
		}
		if err != nil {
			return nil, b, err
		}
	}
}
func (s *Server) readMistralResponse(rd io.Reader, cfg *config.Config) ([]byte, func(), error) {
	return s.readMistralResponseFor(rd, cfg, config.ProviderMistral)
}
func (s *Server) readMistralResponseFor(rd io.Reader, cfg *config.Config, provider string) ([]byte, func(), error) {
	b := &mistralBuffer{server: s, cfg: cfg, provider: provider, counter: s.mistralBufferCounter(provider)}
	var chunk [32 << 10]byte
	for {
		n, err := rd.Read(chunk[:])
		if n > 0 {
			if e := b.append(chunk[:n], 512<<20); e != nil {
				b.release()
				return nil, func() {}, e
			}
		}
		if err == io.EOF {
			return b.data, b.release, nil
		}
		if err != nil {
			b.release()
			return nil, func() {}, err
		}
	}
}
func (s *Server) readMistralEvent(rd *bufio.Reader, cfg *config.Config) ([]byte, func(), error) {
	return s.readMistralEventFor(rd, cfg, config.ProviderMistral)
}
func (s *Server) readMistralEventFor(rd *bufio.Reader, cfg *config.Config, provider string) ([]byte, func(), error) {
	return s.readMistralEventWithBudget(rd, cfg, provider, nil)
}
func (s *Server) readMistralEventWithBudget(rd *bufio.Reader, cfg *config.Config, provider string, stream *mistralStreamBudget) ([]byte, func(), error) {
	b := &mistralBuffer{server: s, cfg: cfg, provider: provider, counter: s.mistralBufferCounter(provider), stream: stream, poolEvent: true}
	bp := mistralEventBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	if b.reserve(int64(cap(buf))) {
		b.data = buf
	} else {
		mistralEventBufPool.Put(bp)
	}
	for {
		line, err := rd.ReadSlice('\n')
		if e := b.append(line, maxEventBytes); e != nil {
			b.release()
			return nil, func() {}, e
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return b.data, b.release, err
		}
		if len(line) == 1 || len(line) == 2 && line[0] == '\r' {
			if len(b.data) == len(line) {
				b.data = b.data[:0]
				continue
			}
			return b.data, b.release, nil
		}
	}
}
func mistralDetailSelected(cfg *config.Config, rid string) bool {
	p := cfg.Mistral.EffectivePerformance().DetailSamplePercent
	if p >= 100 {
		return true
	}
	if p <= 0 {
		return false
	}
	var h uint32 = 2166136261
	for i := 0; i < len(rid); i++ {
		h = (h ^ uint32(rid[i])) * 16777619
	}
	return h%100 < uint32(p)
}

func mistralResourceFailure(res *attemptResult) *attemptResult {
	res.kind, res.status, res.terminal, res.category = outFailed, 502, "resource_limit", "gateway-buffer-limit"
	res.body = []byte(`{"error":{"type":"api_error","code":"gateway_response_limit","message":"gateway response byte budget exceeded; request was not replayed"}}`)
	res.contentType = "application/json"
	res.evaluated = true
	return res
}
