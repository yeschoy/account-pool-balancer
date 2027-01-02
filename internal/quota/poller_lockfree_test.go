package quota

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
)

func TestPollerLockFreeViewConcurrency(t *testing.T) {
	cfg := config.Default()
	p := NewPoller(func() *config.Config { return cfg }, nil)
	p.Load(map[string]*Snapshot{
		"a0": {WorkspaceID: "a0", PlanAt: time.Now(), Eligible: true},
	})
	if v := p.Get("a0"); v == nil || v.WorkspaceID != "a0" {
		t.Fatalf("expected loaded snapshot, got %+v", v)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 12; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					key := fmt.Sprintf("a%d", id%8)
					if snap := p.Get(key); snap != nil && snap.WorkspaceID != key {
						t.Errorf("mismatched snapshot: %+v", snap)
						return
					}
					_ = p.View(key)
					_ = p.All()
				}
			}
		}(r)
	}
	for i := 0; i < 200; i++ {
		k := fmt.Sprintf("a%d", i%8)
		p.mu.Lock()
		p.snaps[k] = &Snapshot{WorkspaceID: k, PlanAt: time.Now(), Eligible: true}
		p.publishSnapsLocked()
		p.mu.Unlock()
		p.NoteModel(fmt.Sprintf("model-%d", i%5))
		if i%10 == 0 {
			p.Forget(fmt.Sprintf("a%d", (i+3)%8))
		}
	}
	close(stop)
	wg.Wait()
}
