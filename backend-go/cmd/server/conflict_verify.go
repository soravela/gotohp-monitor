package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// conflictCloudVerify refreshes the remote index only when it is not already
// running, without cancelling a user-initiated or scheduled sync. It then runs
// strict reconciliation so a 409 unit is only marked as resolved when the
// exact asset is confirmed in Google Photos.
func (s *server) conflictCloudVerify(ctx context.Context) error {
	if s.resetting.Load() {
		return errors.New("容器正在初始化，请稍候")
	}
	if s.gphotos == nil {
		return errors.New("云端同步组件未初始化")
	}
	if !s.gphotos.Syncing() {
		syncCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		if _, err := s.gphotos.SyncWithOptions(syncCtx, false); err != nil {
			return err
		}
	} else {
		if s.services != nil && s.services.log != nil {
			s.services.log.Info(ctx, "upload", "409 冲突后云端索引正在刷新，等待当前同步完成后核对")
		}
		deadline := time.Now().Add(10 * time.Minute)
		for s.gphotos.Syncing() && time.Now().Before(deadline) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			time.Sleep(200 * time.Millisecond)
		}
		if s.gphotos.Syncing() {
			return errors.New("等待云端索引刷新超时")
		}
		// A normal Sync runs loose filename+size reconciliation; re-run strict
		// matching so a 409 check never relies on that false-positive-prone state.
		if _, err := s.gphotos.ReconcileStrict(ctx); err != nil {
			return err
		}
	}
	if s.services != nil {
		s.services.Invalidate()
	}
	s.invalidateOverview()
	if s.services != nil && s.services.log != nil {
		s.services.log.Info(ctx, "upload", fmt.Sprintf("409 冲突后云端核对完成：%s", s.gphotos.ProviderName()))
	}
	return nil
}
