package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const (
	pluginID         = "codex-wake-planner"
	pluginVersion    = "0.3.1"
	maxLogEntries    = 200
	executedKeepDays = 7
)

var defaultPrompts = []string{
	"Hi, reply with OK only.",
	"Hello, just say OK.",
	"Ping check — respond with OK.",
	"Quick check: reply OK.",
}

// AccountSchedule configures daily wake slots and optional model override for one Codex account.
type AccountSchedule struct {
	Enabled bool     `json:"enabled"`
	Times   []string `json:"times"`
	Model   string   `json:"model,omitempty"`
}

// Config is the persisted plugin configuration.
type Config struct {
	Enabled              bool                       `json:"enabled"`
	ManagementURL        string                     `json:"management_url"`
	ManagementKey        string                     `json:"management_key"`
	APIBaseURL           string                     `json:"api_base_url"`
	APIKey               string                     `json:"api_key"`
	Timezone             string                     `json:"timezone"`
	Weekdays             []int                      `json:"weekdays"` // 0=Sun..6=Sat
	Model                string                     `json:"model"`
	JitterMinMinutes     int                        `json:"jitter_min_minutes"`
	JitterMaxMinutes     int                        `json:"jitter_max_minutes"`
	MinAccountGapMinutes int                        `json:"min_account_gap_minutes"`
	OnlyWhenLazy         bool                       `json:"only_when_lazy"`
	MinWeeklyPercent     float64                    `json:"min_weekly_percent"`
	Prompts              []string                   `json:"prompts"`
	Accounts             map[string]AccountSchedule `json:"accounts"`
	HiddenAccounts       []string                   `json:"hidden_accounts,omitempty"`
}

// RedactedConfig is safe to expose to the GUI without raw secrets.
type RedactedConfig struct {
	Enabled              bool                       `json:"enabled"`
	ManagementURL        string                     `json:"management_url"`
	HasManagementKey     bool                       `json:"has_management_key"`
	ManagementKeyHint    string                     `json:"management_key_hint"`
	APIBaseURL           string                     `json:"api_base_url"`
	HasAPIKey            bool                       `json:"has_api_key"`
	APIKeyHint           string                     `json:"api_key_hint"`
	Timezone             string                     `json:"timezone"`
	Weekdays             []int                      `json:"weekdays"`
	Model                string                     `json:"model"`
	JitterMinMinutes     int                        `json:"jitter_min_minutes"`
	JitterMaxMinutes     int                        `json:"jitter_max_minutes"`
	MinAccountGapMinutes int                        `json:"min_account_gap_minutes"`
	OnlyWhenLazy         bool                       `json:"only_when_lazy"`
	MinWeeklyPercent     float64                    `json:"min_weekly_percent"`
	Prompts              []string                   `json:"prompts"`
	Accounts             map[string]AccountSchedule `json:"accounts"`
	HiddenAccounts       []string                   `json:"hidden_accounts,omitempty"`
}

// ConfigUpdateRequest handles PUT /settings while preserving omitted secrets.
type ConfigUpdateRequest struct {
	Enabled              bool                       `json:"enabled"`
	ManagementURL        string                     `json:"management_url"`
	ManagementKey        *string                    `json:"management_key,omitempty"`
	ClearManagementKey   bool                       `json:"clear_management_key,omitempty"`
	APIBaseURL           string                     `json:"api_base_url"`
	APIKey               *string                    `json:"api_key,omitempty"`
	ClearAPIKey          bool                       `json:"clear_api_key,omitempty"`
	Timezone             string                     `json:"timezone"`
	Weekdays             []int                      `json:"weekdays"`
	Model                string                     `json:"model"`
	JitterMinMinutes     int                        `json:"jitter_min_minutes"`
	JitterMaxMinutes     int                        `json:"jitter_max_minutes"`
	MinAccountGapMinutes int                        `json:"min_account_gap_minutes"`
	OnlyWhenLazy         bool                       `json:"only_when_lazy"`
	MinWeeklyPercent     float64                    `json:"min_weekly_percent"`
	Prompts              []string                   `json:"prompts"`
	Accounts             map[string]AccountSchedule `json:"accounts"`
	HiddenAccounts       []string                   `json:"hidden_accounts,omitempty"`
}

// ExecutionLog records one scheduled or manual check/wake attempt.
type ExecutionLog struct {
	RequestResult string `json:"request_result,omitempty"`
	WindowResult  string `json:"window_result,omitempty"`

	Time            string   `json:"time"`
	AuthID          string   `json:"auth_id"`
	Slot            string   `json:"slot"`
	DryRun          bool     `json:"dry_run"`
	Status          string   `json:"status"` // triggered | skipped_active | skipped_weekly_low | dry_run_ready | error
	Model           string   `json:"model,omitempty"`
	Prompt          string   `json:"prompt,omitempty"`
	HTTPStatus      int      `json:"http_status,omitempty"`
	DurationMs      int64    `json:"duration_ms"`
	Message         string   `json:"message"`
	FiveHourBefore  *float64 `json:"five_hour_before,omitempty"`
	FiveHourAfter   *float64 `json:"five_hour_after,omitempty"`
	WeeklyRemaining *float64 `json:"weekly_remaining,omitempty"`
}

// PersistedState is stored atomically at state.json.
type PersistedState struct {
	Config        Config            `json:"config"`
	ExecutedSlots map[string]string `json:"executed_slots"`
	Logs          []ExecutionLog    `json:"logs"`
}

func defaultConfig() Config {
	return Config{
		Enabled:              false,
		ManagementURL:        "http://127.0.0.1:8317",
		ManagementKey:        "",
		APIBaseURL:           "",
		APIKey:               "",
		Timezone:             "Asia/Shanghai",
		Weekdays:             []int{1, 2, 3, 4, 5},
		Model:                "gpt-5.6-luna",
		JitterMinMinutes:     1,
		JitterMaxMinutes:     12,
		MinAccountGapMinutes: 2,
		OnlyWhenLazy:         true,
		MinWeeklyPercent:     5,
		Prompts:              append([]string(nil), defaultPrompts...),
		Accounts:             map[string]AccountSchedule{},
	}
}

func defaultStatePath() string {
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		dir = "/root/.config"
	}
	return filepath.Join(dir, "CLIProxyAPI", pluginID, "state.json")
}

func secretHint(secret string) string {
	s := strings.TrimSpace(secret)
	if s == "" {
		return ""
	}
	if len(s) <= 4 {
		return "****"
	}
	return "..." + s[len(s)-4:]
}

func (c Config) Redact() RedactedConfig {
	accts := make(map[string]AccountSchedule, len(c.Accounts))
	for k, v := range c.Accounts {
		accts[k] = AccountSchedule{
			Enabled: v.Enabled,
			Times:   append([]string(nil), v.Times...),
			Model:   strings.TrimSpace(v.Model),
		}
	}
	return RedactedConfig{
		Enabled:              c.Enabled,
		ManagementURL:        c.ManagementURL,
		HasManagementKey:     strings.TrimSpace(c.ManagementKey) != "",
		ManagementKeyHint:    secretHint(c.ManagementKey),
		APIBaseURL:           c.APIBaseURL,
		HasAPIKey:            strings.TrimSpace(c.APIKey) != "",
		APIKeyHint:           secretHint(c.APIKey),
		Timezone:             c.Timezone,
		Weekdays:             append([]int(nil), c.Weekdays...),
		Model:                c.Model,
		JitterMinMinutes:     c.JitterMinMinutes,
		JitterMaxMinutes:     c.JitterMaxMinutes,
		MinAccountGapMinutes: c.MinAccountGapMinutes,
		OnlyWhenLazy:         c.OnlyWhenLazy,
		MinWeeklyPercent:     c.MinWeeklyPercent,
		Prompts:              append([]string(nil), c.Prompts...),
		Accounts:             accts,
		HiddenAccounts:       append([]string(nil), c.HiddenAccounts...),
	}
}

func (c Config) EffectiveAPIBaseURL() string {
	if strings.TrimSpace(c.APIBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/")
	}
	return strings.TrimRight(strings.TrimSpace(c.ManagementURL), "/")
}

func (c Config) Location() *time.Location {
	tz := strings.TrimSpace(c.Timezone)
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func normalizeURL(raw string, allowEmpty bool) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if s == "" {
		if allowEmpty {
			return "", nil
		}
		return "", fmt.Errorf("URL 不能为空")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("无效 URL：%s（仅支持 http:// 或 https://）", s)
	}
	return s, nil
}

func normalizeTimeSlot(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return "", fmt.Errorf("无效时间格式：%s（应为 HH:MM）", raw)
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return "", fmt.Errorf("时间超出范围：%s（应为 00:00-23:59）", raw)
	}
	return fmt.Sprintf("%02d:%02d", h, m), nil
}

func normalizeAndValidateConfig(in Config) (Config, error) {
	out := in
	mgmtURL, err := normalizeURL(out.ManagementURL, true)
	if err != nil {
		return Config{}, fmt.Errorf("管理 URL 错误: %w", err)
	}
	if mgmtURL == "" {
		mgmtURL = "http://127.0.0.1:8317"
	}
	out.ManagementURL = mgmtURL

	apiURL, err := normalizeURL(out.APIBaseURL, true)
	if err != nil {
		return Config{}, fmt.Errorf("API Base URL 错误: %w", err)
	}
	out.APIBaseURL = apiURL

	out.ManagementKey = strings.TrimSpace(out.ManagementKey)
	out.APIKey = strings.TrimSpace(out.APIKey)

	out.Timezone = strings.TrimSpace(out.Timezone)
	if out.Timezone == "" {
		out.Timezone = "Asia/Shanghai"
	}
	if _, err := time.LoadLocation(out.Timezone); err != nil {
		return Config{}, fmt.Errorf("无效时区：%s", out.Timezone)
	}

	out.Model = strings.TrimSpace(out.Model)
	if out.Model == "" {
		out.Model = "gpt-5.6-luna"
	}

	if out.JitterMinMinutes < 0 || out.JitterMaxMinutes < 0 || out.JitterMinMinutes > 60 || out.JitterMaxMinutes > 60 {
		return Config{}, fmt.Errorf("随机抖动范围必须在 0~60 分钟之间")
	}
	if out.JitterMinMinutes > out.JitterMaxMinutes {
		return Config{}, fmt.Errorf("抖动最小值不能大于最大值")
	}
	if out.MinAccountGapMinutes < 0 || out.MinAccountGapMinutes > 60 {
		return Config{}, fmt.Errorf("账号最小间隔必须在 0~60 分钟之间")
	}
	if out.MinWeeklyPercent < 0 || out.MinWeeklyPercent > 100 {
		return Config{}, fmt.Errorf("周额度阈值必须在 0~100 之间")
	}

	wdSeen := map[int]bool{}
	weekdays := make([]int, 0, len(out.Weekdays))
	for _, d := range out.Weekdays {
		if d < 0 || d > 6 {
			return Config{}, fmt.Errorf("无效星期值：%d（应为 0~6）", d)
		}
		if !wdSeen[d] {
			wdSeen[d] = true
			weekdays = append(weekdays, d)
		}
	}
	sort.Ints(weekdays)
	out.Weekdays = weekdays

	prompts := make([]string, 0, len(out.Prompts))
	for _, p := range out.Prompts {
		t := strings.TrimSpace(p)
		if t != "" {
			prompts = append(prompts, t)
		}
	}
	if len(prompts) == 0 {
		prompts = append([]string(nil), defaultPrompts...)
	}
	out.Prompts = prompts

	accts := make(map[string]AccountSchedule, len(out.Accounts))
	for rawID, sched := range out.Accounts {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		seenTimes := map[string]bool{}
		normTimes := make([]string, 0, len(sched.Times))
		for _, rt := range sched.Times {
			t, err := normalizeTimeSlot(rt)
			if err != nil {
				return Config{}, fmt.Errorf("账号 %s: %w", id, err)
			}
			if !seenTimes[t] {
				seenTimes[t] = true
				normTimes = append(normTimes, t)
			}
		}
		sort.Strings(normTimes)
		accts[id] = AccountSchedule{
			Enabled: sched.Enabled,
			Times:   normTimes,
			Model:   strings.TrimSpace(sched.Model),
		}
	}
	out.Accounts = accts

	hiddenSeen := map[string]bool{}
	hidden := make([]string, 0, len(out.HiddenAccounts))
	for _, rawID := range out.HiddenAccounts {
		id := strings.TrimSpace(rawID)
		if id == "" || hiddenSeen[id] {
			continue
		}
		if _, explicit := out.Accounts[id]; explicit {
			continue
		}
		hiddenSeen[id] = true
		hidden = append(hidden, id)
	}
	sort.Strings(hidden)
	out.HiddenAccounts = hidden

	if out.Enabled {
		if out.ManagementKey == "" {
			return Config{}, fmt.Errorf("启用自动调度前请先填写管理密钥")
		}
		if out.APIKey == "" {
			return Config{}, fmt.Errorf("启用自动调度前请先填写 API Key")
		}
	}

	return out, nil
}

func mergeConfigUpdate(existing Config, req ConfigUpdateRequest) (Config, error) {
	next := Config{
		Enabled:              req.Enabled,
		ManagementURL:        req.ManagementURL,
		ManagementKey:        existing.ManagementKey,
		APIBaseURL:           req.APIBaseURL,
		APIKey:               existing.APIKey,
		Timezone:             req.Timezone,
		Weekdays:             req.Weekdays,
		Model:                req.Model,
		JitterMinMinutes:     req.JitterMinMinutes,
		JitterMaxMinutes:     req.JitterMaxMinutes,
		MinAccountGapMinutes: req.MinAccountGapMinutes,
		OnlyWhenLazy:         req.OnlyWhenLazy,
		MinWeeklyPercent:     req.MinWeeklyPercent,
		Prompts:              req.Prompts,
		Accounts:             req.Accounts,
		HiddenAccounts:       req.HiddenAccounts,
	}
	if req.ClearManagementKey {
		next.ManagementKey = ""
	} else if req.ManagementKey != nil && strings.TrimSpace(*req.ManagementKey) != "" {
		next.ManagementKey = strings.TrimSpace(*req.ManagementKey)
	}
	if req.ClearAPIKey {
		next.APIKey = ""
	} else if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
		next.APIKey = strings.TrimSpace(*req.APIKey)
	}
	return normalizeAndValidateConfig(next)
}

func cloneConfig(c Config) Config {
	out := c
	out.Weekdays = append([]int(nil), c.Weekdays...)
	out.Prompts = append([]string(nil), c.Prompts...)
	out.HiddenAccounts = append([]string(nil), c.HiddenAccounts...)
	out.Accounts = make(map[string]AccountSchedule, len(c.Accounts))
	for k, v := range c.Accounts {
		out.Accounts[k] = AccountSchedule{
			Enabled: v.Enabled,
			Times:   append([]string(nil), v.Times...),
			Model:   strings.TrimSpace(v.Model),
		}
	}
	return out
}

func loadPersistedState(path string) (PersistedState, error) {
	st := PersistedState{
		Config:        defaultConfig(),
		ExecutedSlots: map[string]string{},
		Logs:          []ExecutionLog{},
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return st, err
	}
	if st.ExecutedSlots == nil {
		st.ExecutedSlots = map[string]string{}
	}
	if st.Logs == nil {
		st.Logs = []ExecutionLog{}
	}
	if st.Config.Accounts == nil {
		st.Config.Accounts = map[string]AccountSchedule{}
	}
	if strings.TrimSpace(st.Config.Timezone) == "" {
		st.Config.Timezone = "Asia/Shanghai"
	}
	if strings.TrimSpace(st.Config.ManagementURL) == "" {
		st.Config.ManagementURL = "http://127.0.0.1:8317"
	}
	if strings.TrimSpace(st.Config.Model) == "" {
		st.Config.Model = "gpt-5.6-luna"
	}
	if len(st.Config.Prompts) == 0 {
		st.Config.Prompts = append([]string(nil), defaultPrompts...)
	}
	return st, nil
}

func savePersistedState(path string, st PersistedState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".wake-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()

}

func pruneExecutedSlots(slots map[string]string, now time.Time, loc *time.Location) {
	cutoff := now.In(loc).AddDate(0, 0, -executedKeepDays).Format("2006-01-02")
	for k := range slots {
		parts := strings.SplitN(k, "|", 2)
		if len(parts) < 1 || parts[0] < cutoff {
			delete(slots, k)
		}
	}
}
