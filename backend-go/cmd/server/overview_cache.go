package main

import (
	"context"
	"sync"
	"time"
)

// Cached overview view: rebuilt in the background at most once per second, so
// reads are always a pure memory load (design target: < 1 ms).
var (
	overviewMu    sync.Mutex
	overviewCache map[string]any
	overviewAt    time.Time
	overviewGen   uint64
)

func (s *server) cachedOverview() map[string]any {
	overviewMu.Lock()
	if overviewCache != nil {
		res := overviewCache
		overviewMu.Unlock()
		return res
	}
	gen := overviewGen
	overviewMu.Unlock()

	view := s.buildOverviewView()
	overviewMu.Lock()
	if overviewCache == nil && overviewGen == gen {
		overviewCache = view
		overviewAt = time.Now()
	} else if overviewCache != nil {
		view = overviewCache
	}
	overviewMu.Unlock()
	return view
}

// invalidateOverview clears the overview cache so the next request sees fresh counts.
func (s *server) invalidateOverview() {
	overviewMu.Lock()
	overviewGen++
	overviewCache = nil
	overviewMu.Unlock()
	s.liveMetaMu.Lock()
	s.liveMetaAt = time.Time{}
	s.liveMetaMu.Unlock()
	liveDirtyFlag.Store(true)
}

// startOverviewRefresher keeps the overview cache warm without spinning CPU at idle:
// every 1s only refreshes when cache was invalidated or a task is actively running;
// otherwise refreshes every 30s.
func (s *server) startOverviewRefresher(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var lastSnapRefresh time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				anyRunning := s.monitor.IsRunning() || s.uploader.IsActive() || s.downloader.IsActive() || s.hub.ProgressOf("remote").Running
				overviewMu.Lock()
				stale := overviewCache == nil || time.Since(overviewAt) >= 30*time.Second
				gen := overviewGen
				overviewMu.Unlock()
				if !anyRunning && !stale {
					continue
				}
				if anyRunning && time.Since(lastSnapRefresh) >= 3*time.Second {
					s.services.RefreshSnapshot(ctx)
					lastSnapRefresh = time.Now()
				}
				view := s.buildOverviewView()
				overviewMu.Lock()
				if overviewGen == gen {
					overviewCache = view
					overviewAt = time.Now()
				}
				overviewMu.Unlock()
			}
		}
	}()
}
