package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"gotohp-monitor/internal/accounts"
	"gotohp-monitor/internal/hub"
)

// accountStatus returns the Google account state from the real credential file.
func (s *server) accountStatus(ctx context.Context) accounts.Status {
	return s.accounts.Status(ctx)
}

func (s *server) handleAccountGet(w http.ResponseWriter, r *http.Request) {
	st := s.accountStatus(r.Context())
	s.json(w, 200, map[string]any{
		"accounts":  st.Accounts,
		"active":    st.Active,
		"error":     st.Error,
		"logged_in": st.Active != "",
	})
}

// handleAccountLogin adds a Google credential (R2: only one account at a time).
func (s *server) handleAccountLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		Value string `json:"value"`
		Email string `json:"email"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	value := strings.TrimSpace(body.Value)
	if value == "" {
		value = strings.TrimSpace(body.Email)
	}
	// R2: a second account is refused while one is logged in.
	if st := s.accountStatus(ctx); st.Active != "" {
		s.json(w, 409, map[string]string{"detail": "已登录 Google 账号，请先退出后再登录新账号"})
		return
	}
	all, _ := s.services.store.All(ctx)
	proxy := stringOf(all["proxy"], "")
	if proxy == "" || !boolOf(all["proxy_enabled"], true) {
		proxy = ""
	}
	result, err := s.accounts.Login(ctx, value, proxy)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.services.log.Info(ctx, "account", "Google 账号已登录："+stringOf(result["email"], ""))
	s.json(w, 200, result)
}

// handleAccountSwitch is refused: only one account is allowed (R2).
func (s *server) handleAccountSwitch(w http.ResponseWriter, r *http.Request) {
	s.json(w, 409, map[string]string{"detail": "只允许一个 Google 账号，请先退出后再登录"})
}

// handleAccountLogout removes the credential from the gotohp config file.
func (s *server) handleAccountLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.isTransferBusy() || s.getPreSyncKind() != "" {
		s.json(w, 409, map[string]string{"detail": "上传或下载进行中，不能退出账号"})
		return
	}
	// A running cloud sync reads the credential that is about to be removed.
	if s.hub.ProgressOf("remote").Running {
		s.json(w, 409, map[string]string{"detail": "Google 云端索引同步中，请稍后再退出账号"})
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	email := strings.TrimSpace(body.Email)
	if email == "" {
		if st := s.accountStatus(ctx); st.Active != "" {
			email = st.Active
		}
	}
	if email == "" {
		s.json(w, 400, map[string]string{"detail": "没有可退出的账号"})
		return
	}
	result, err := s.accounts.Logout(ctx, email)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.services.log.Warn(ctx, "account", "退出账号 "+email)
	// The cloud index belongs to the account that just signed out. Keeping it
	// would make downloads "ready" with no account and, after signing in with
	// a different account, mix two libraries together.
	_, _ = s.pool.Writer.ExecContext(ctx, "DELETE FROM remote_assets")
	_, _ = s.pool.Writer.ExecContext(ctx, "DELETE FROM remote_sync_state")
	_, _ = s.pool.Writer.ExecContext(ctx, "UPDATE assets SET status='pending', reason='new', updated_at=? WHERE status='remote_duplicate' AND deleted_at IS NULL", time.Now().UTC().Format(time.RFC3339))
	s.hub.Update(func(snap *hub.CatalogSnapshot) {
		snap.RemoteCount = 0
		snap.DownloadList = nil
	})
	if s.services != nil {
		s.services.Invalidate()
	}
	s.invalidateOverview()
	s.json(w, 200, result)
}
