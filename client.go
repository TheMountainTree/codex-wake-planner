package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	schedulerStatusPath     = "/v0/management/plugins/codex-quota-scheduler/status?format=json"
	schedulerRefreshOnePath = "/v0/management/plugins/codex-quota-scheduler/refresh/account"
	credentialsPath         = "/v8/management/credentials"
	credentialModelsPath    = "/v8/management/credentials/models"
)

// WindowInfo represents a Codex quota window from codex-quota-scheduler.
type WindowInfo struct {
	Kind             string  `json:"kind"`
	Label            string  `json:"label"`
	UsedPercent      float64 `json:"used_percent"`
	RemainingPercent float64 `json:"remaining_percent"`
	ResetAt          string  `json:"reset_at"`
	Missing          bool    `json:"missing"`
}

// AccountInfo is the normalized account view exposed to GUI and planner.
type AccountInfo struct {
	QuotaSource       string      `json:"quota_source"`
	AuthFailure       bool        `json:"auth_failure"`
	AuthID            string      `json:"auth_id"`
	Email             string      `json:"email,omitempty"`
	PlanType          string      `json:"plan_type,omitempty"`
	CPAPriority       int         `json:"cpa_priority"`
	SchedulerPriority int         `json:"scheduler_priority"`
	QueueStatus       string      `json:"queue_status,omitempty"`
	Available         bool        `json:"available"`
	CacheAgeSeconds   int         `json:"cache_age_seconds"`
	FiveHour          *WindowInfo `json:"five_hour,omitempty"`
	LongWindow        *WindowInfo `json:"long_window,omitempty"`
	AvailableModels   []string    `json:"available_models,omitempty"`
	Source            string      `json:"source"` // scheduler | credentials
}

// SchedulerSnapshot holds the fetched account roster and whether the scheduler plugin responded.
type SchedulerSnapshot struct {
	HasScheduler bool
	Accounts     []AccountInfo
	FetchedAt    time.Time
}

type CPAClient struct {
	mgmtHTTP *http.Client
	apiHTTP  *http.Client
}

func newCPAClient() *CPAClient {
	return &CPAClient{
		mgmtHTTP: &http.Client{Timeout: 15 * time.Second},
		apiHTTP:  &http.Client{Timeout: 60 * time.Second},
	}
}

func v1Endpoint(apiBaseURL, suffix string) string {
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if strings.HasSuffix(strings.ToLower(base), "/v1") {
		return base + suffix
	}
	return base + "/v1" + suffix
}

func (c *CPAClient) doJSON(ctx context.Context, client *http.Client, method, targetURL, authKey string, body any) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if strings.TrimSpace(authKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(authKey))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, data, err
}

func (c *CPAClient) FetchSchedulerStatus(ctx context.Context, mgmtURL, mgmtKey string) (SchedulerSnapshot, error) {
	base := strings.TrimRight(strings.TrimSpace(mgmtURL), "/")
	code, data, err := c.doJSON(ctx, c.mgmtHTTP, http.MethodGet, base+schedulerStatusPath, mgmtKey, nil)
	if err != nil {
		return SchedulerSnapshot{}, err
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return SchedulerSnapshot{}, fmt.Errorf("管理密钥验证失败 (HTTP %d)", code)
	}
	if code == http.StatusNotFound {
		return SchedulerSnapshot{HasScheduler: false, FetchedAt: time.Now()}, fmt.Errorf("scheduler_not_found")
	}
	if code < 200 || code >= 300 {
		return SchedulerSnapshot{}, fmt.Errorf("读取调度器状态失败 (HTTP %d)", code)
	}
	var payload struct {
		Accounts []struct {
			QuotaSource       string      `json:"quota_source"`
			AuthFailure       bool        `json:"auth_failure"`
			AuthID            string      `json:"auth_id"`
			CPAPriority       int         `json:"cpa_priority"`
			SchedulerPriority int         `json:"scheduler_priority"`
			QueueStatus       string      `json:"queue_status"`
			Available         bool        `json:"available"`
			CacheAgeSeconds   *int        `json:"cache_age_seconds"`
			FiveHour          *WindowInfo `json:"five_hour"`
			LongWindow        *WindowInfo `json:"long_window"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return SchedulerSnapshot{}, fmt.Errorf("解析调度器状态失败: %w", err)
	}
	accts := make([]AccountInfo, 0, len(payload.Accounts))
	for _, a := range payload.Accounts {
		age := -1
		if a.CacheAgeSeconds != nil {
			age = *a.CacheAgeSeconds
		}
		accts = append(accts, AccountInfo{
			AuthID:            a.AuthID,
			CPAPriority:       a.CPAPriority,
			SchedulerPriority: a.SchedulerPriority,
			QueueStatus:       a.QueueStatus,
			Available:         a.Available,
			CacheAgeSeconds:   age, QuotaSource: a.QuotaSource, AuthFailure: a.AuthFailure,
			FiveHour:   a.FiveHour,
			LongWindow: a.LongWindow,
			Source:     "scheduler",
		})
	}
	return SchedulerSnapshot{
		HasScheduler: true,
		Accounts:     accts,
		FetchedAt:    time.Now(),
	}, nil
}

func (c *CPAClient) FetchCredentials(ctx context.Context, mgmtURL, mgmtKey string) ([]AccountInfo, error) {
	base := strings.TrimRight(strings.TrimSpace(mgmtURL), "/")
	code, data, err := c.doJSON(ctx, c.mgmtHTTP, http.MethodGet, base+credentialsPath, mgmtKey, nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil, fmt.Errorf("管理密钥验证失败 (HTTP %d)", code)
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("读取凭证列表失败 (HTTP %d)", code)
	}
	var obj struct {
		Files []struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
			Email    string `json:"email"`
			Disabled bool   `json:"disabled"`
			Priority int    `json:"priority"`
			Status   string `json:"status"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("解析凭证列表失败: %w", err)
	}
	out := make([]AccountInfo, 0)
	for _, f := range obj.Files {
		if !strings.EqualFold(f.Provider, "codex") || f.Disabled {
			continue
		}
		out = append(out, AccountInfo{
			AuthID:      f.ID,
			Email:       f.Email,
			CPAPriority: f.Priority,
			QueueStatus: f.Status,
			Available:   strings.EqualFold(f.Status, "active"),
			Source:      "credentials",
		})
	}
	return out, nil
}

// FetchAccounts prefers codex-quota-scheduler status and enriches email/plan metadata
// from /v8/management/credentials; falls back to credentials only when scheduler is absent.
func (c *CPAClient) FetchAccounts(ctx context.Context, mgmtURL, mgmtKey string) (SchedulerSnapshot, error) {
	snap, schedErr := c.FetchSchedulerStatus(ctx, mgmtURL, mgmtKey)
	if schedErr != nil {
		if strings.Contains(schedErr.Error(), "管理密钥验证失败") {
			return SchedulerSnapshot{}, schedErr
		}
		creds, credErr := c.FetchCredentials(ctx, mgmtURL, mgmtKey)
		if credErr != nil {
			return SchedulerSnapshot{}, fmt.Errorf("调度器不可用(%v)，回退凭证列表也失败: %w", schedErr, credErr)
		}
		for i := range creds {
			if models, err := c.FetchCredentialModels(ctx, mgmtURL, mgmtKey, creds[i].AuthID); err == nil && len(models) > 0 {
				creds[i].AvailableModels = models
			}
		}
		return SchedulerSnapshot{
			HasScheduler: false,
			Accounts:     creds,
			FetchedAt:    time.Now(),
		}, nil
	}

	// Best-effort enrich email from /v8/management/credentials
	if creds, err := c.FetchCredentials(ctx, mgmtURL, mgmtKey); err == nil {
		meta := make(map[string]AccountInfo, len(creds))
		for _, cr := range creds {
			meta[cr.AuthID] = cr
		}
		seen := make(map[string]bool, len(snap.Accounts))
		for i := range snap.Accounts {
			seen[snap.Accounts[i].AuthID] = true
			if m, ok := meta[snap.Accounts[i].AuthID]; ok {
				snap.Accounts[i].Email = m.Email
			}
		}
		// Include any active Codex creds not yet shown in scheduler queue.
		for _, cr := range creds {
			if !seen[cr.AuthID] {
				snap.Accounts = append(snap.Accounts, cr)
			}
		}
	}
	sort.Slice(snap.Accounts, func(i, j int) bool {
		return snap.Accounts[i].AuthID < snap.Accounts[j].AuthID
	})
	for i := range snap.Accounts {
		if models, err := c.FetchCredentialModels(ctx, mgmtURL, mgmtKey, snap.Accounts[i].AuthID); err == nil && len(models) > 0 {
			snap.Accounts[i].AvailableModels = models
		}
	}
	return snap, nil
}

func (c *CPAClient) FetchCredentialModels(ctx context.Context, mgmtURL, mgmtKey, authID string) ([]string, error) {
	base := strings.TrimRight(strings.TrimSpace(mgmtURL), "/")
	target := base + credentialModelsPath + "?name=" + url.QueryEscape(strings.TrimSpace(authID))
	code, data, err := c.doJSON(ctx, c.mgmtHTTP, http.MethodGet, target, mgmtKey, nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil, fmt.Errorf("管理密钥验证失败 (HTTP %d)", code)
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("获取凭证模型失败 (HTTP %d)", code)
	}
	var payload struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("解析凭证模型失败: %w", err)
	}
	return sortAndDedupeModels(extractModelIDs(payload.Models)), nil
}

func extractModelIDs(items []struct {
	ID string `json:"id"`
}) []string {
	ids := make([]string, 0, len(items))
	for _, m := range items {
		ids = append(ids, m.ID)
	}
	return ids
}

func sortAndDedupeModels(raw []string) []string {
	models := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, m := range raw {
		id := strings.TrimSpace(m)
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	sort.Slice(models, func(i, j int) bool {
		pi := modelSortRank(models[i])
		pj := modelSortRank(models[j])
		if pi != pj {
			return pi < pj
		}
		return models[i] < models[j]
	})
	return models
}

func (c *CPAClient) FetchModels(ctx context.Context, apiBaseURL, apiKey string) ([]string, error) {
	endpoint := v1Endpoint(apiBaseURL, "/models")
	code, data, err := c.doJSON(ctx, c.mgmtHTTP, http.MethodGet, endpoint, apiKey, nil)
	if err != nil {
		return nil, err
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil, fmt.Errorf("API Key 验证失败 (HTTP %d)", code)
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("获取模型列表失败 (HTTP %d)", code)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("解析模型列表失败: %w", err)
	}
	return sortAndDedupeModels(extractModelIDs(payload.Data)), nil
}

func modelSortRank(id string) int {
	l := strings.ToLower(id)
	switch {
	case strings.Contains(l, "luna"):
		return 0
	case strings.Contains(l, "codex"):
		return 1
	case strings.HasPrefix(l, "gpt-") && !strings.Contains(l, "image"):
		return 2
	case strings.Contains(l, "image"):
		return 4
	default:
		return 3
	}
}

func (c *CPAClient) RefreshAccount(ctx context.Context, mgmtURL, mgmtKey, authID string) (*AccountInfo, error) {
	base := strings.TrimRight(strings.TrimSpace(mgmtURL), "/")
	start := time.Now()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(1100 * time.Millisecond):
	}
	target := base + schedulerRefreshOnePath + "?auth_id=" + url.QueryEscape(authID)
	code, _, err := c.doJSON(ctx, c.mgmtHTTP, http.MethodPost, target, mgmtKey, map[string]string{"auth_id": authID})
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("刷新账号额度失败 (HTTP %d)", code)
	}
	// Poll briefly until cache_age_seconds resets to fresh (<= 10s).
	deadline := time.Now().Add(12 * time.Second)
	var latest *AccountInfo
	for {
		select {
		case <-ctx.Done():
			return latest, ctx.Err()
		case <-time.After(900 * time.Millisecond):
		}
		elapsed := time.Since(start)
		snap, err := c.FetchSchedulerStatus(ctx, mgmtURL, mgmtKey)
		if err == nil {
			for i := range snap.Accounts {
				if snap.Accounts[i].AuthID == authID {
					a := snap.Accounts[i]
					latest = &a
					if a.CacheAgeSeconds >= 0 && a.CacheAgeSeconds <= 10 && a.QuotaSource == "polled" && !a.AuthFailure && elapsed > time.Duration(a.CacheAgeSeconds+1)*time.Second {
						return latest, nil
					}
					break
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("quota refresh timeout")
		}
	}
}
