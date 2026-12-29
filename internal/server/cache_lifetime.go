package server

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/stats"
)

// statsPrompt is the prompt size the cache rates divide by. Messages usage
// reports input without cache reads (and, for strict Responses pools, without
// cache writes); Chat and Responses usage already includes them.
func statsPrompt(provider string, anthropic bool, in, cached, writes *int64) int64 {
	if in == nil {
		return 0
	}
	prompt := *in
	if anthropic && cached != nil {
		prompt += *cached
	}
	if config.StrictResponses(provider) && anthropic && writes != nil {
		prompt += *writes
	}
	return prompt
}

// seedCacheLifetime builds the cumulative cache tally from the request logs
// still on disk. It runs once, before traffic is served, when no tally was
// persisted yet; afterwards every request is counted as it finishes.
func (s *Server) seedCacheLifetime() (int, error) {
	l := stats.NewLifetime()
	var paths []string
	if s.dataDir != "" {
		var err error
		if paths, err = filepath.Glob(filepath.Join(s.dataDir, "logs", "requests-*.jsonl")); err != nil {
			return 0, err
		}
		sort.Strings(paths)
	}
	n := 0
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 256<<10), 8<<20)
		for sc.Scan() {
			var rec struct {
				TS                  time.Time `json:"ts"`
				Provider            string    `json:"provider"`
				Path                string    `json:"path"`
				InboundProtocol     string    `json:"inboundProtocol"`
				AccountID           string    `json:"accountId"`
				Model               string    `json:"model"`
				InputTokens         *int64    `json:"inputTokens"`
				CachedTokens        *int64    `json:"cachedTokens"`
				CacheCreationTokens *int64    `json:"cacheCreationTokens"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.InputTokens == nil || rec.CachedTokens == nil {
				continue
			}
			// The Mistral Messages adapter records Chat usage, see handleProxy.
			anthropic := rec.InboundProtocol == "anthropic" && !(config.IsMistralFamily(rec.Provider) && rec.Path == "/v1/messages")
			prompt := statsPrompt(rec.Provider, anthropic, rec.InputTokens, rec.CachedTokens, rec.CacheCreationTokens)
			l.Add(rec.TS, rec.Provider, rec.AccountID, rec.Model, prompt, *rec.CachedTokens)
			n++
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return 0, err
		}
	}
	s.stats.SetLifetime(l)
	s.metaDirty.Store(true)
	return n, nil
}
