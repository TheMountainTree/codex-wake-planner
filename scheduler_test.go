package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestIsLazyFiveHour(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, loc)

	tests := []struct {
		name     string
		w        *WindowInfo
		observed time.Time
		wantLazy bool
	}{
		{"nil window", nil, now, false},
		{"missing window", &WindowInfo{Missing: true}, now, false},
		{"expired reset", &WindowInfo{UsedPercent: 30, ResetAt: now.Add(-time.Minute).Format(time.RFC3339)}, now, false},
		{"unused lazy window close to now+5h", &WindowInfo{UsedPercent: 0, RemainingPercent: 100, ResetAt: now.Add(5*time.Hour - 2*time.Minute).Format(time.RFC3339)}, now, true},
		{"unused active window far from now+5h", &WindowInfo{UsedPercent: 0, RemainingPercent: 100, ResetAt: now.Add(3 * time.Hour).Format(time.RFC3339)}, now, false},
		{"used active window", &WindowInfo{UsedPercent: 40, RemainingPercent: 60, ResetAt: now.Add(5 * time.Hour).Format(time.RFC3339)}, now, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := IsLazyFiveHour(tc.w, tc.observed, now)
			if got != tc.wantLazy {
				t.Fatalf("got %v, want %v", got, tc.wantLazy)
			}
		})
	}
}

func TestConfigValidationAndSecretPreservation(t *testing.T) {
	existing := defaultConfig()
	existing.ManagementKey = "mgmt-secret-1234"
	existing.APIKey = "api-secret-5678"

	empty := ""
	next, err := mergeConfigUpdate(existing, ConfigUpdateRequest{
		Enabled:              true,
		ManagementURL:        "http://127.0.0.1:8317/",
		ManagementKey:        &empty,
		APIBaseURL:           "",
		APIKey:               &empty,
		Timezone:             "Asia/Shanghai",
		Weekdays:             []int{5, 1, 3, 1},
		Model:                "gpt-5.6-luna",
		JitterMinMinutes:     1,
		JitterMaxMinutes:     10,
		MinAccountGapMinutes: 2,
		OnlyWhenLazy:         true,
		MinWeeklyPercent:     5,
		Prompts:              []string{"Hi", "  "},
		Accounts: map[string]AccountSchedule{
			"acct-a": {Enabled: true, Times: []string{"16:05", "06:00", "06:00"}, Model: " gpt-6-luna "},
		},
		HiddenAccounts: []string{"acct-hidden", "acct-a", "acct-hidden", " "},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if next.ManagementKey != "mgmt-secret-1234" || next.APIKey != "api-secret-5678" {
		t.Fatalf("secrets were not preserved")
	}
	if next.ManagementURL != "http://127.0.0.1:8317" {
		t.Fatalf("trailing slash not trimmed: %s", next.ManagementURL)
	}
	if len(next.Weekdays) != 3 || next.Weekdays[0] != 1 || next.Weekdays[2] != 5 {
		t.Fatalf("unexpected weekdays: %v", next.Weekdays)
	}
	if len(next.Accounts["acct-a"].Times) != 2 || next.Accounts["acct-a"].Times[0] != "06:00" {
		t.Fatalf("unexpected normalized times: %v", next.Accounts["acct-a"].Times)
	}
	if next.Accounts["acct-a"].Model != "gpt-6-luna" {
		t.Fatalf("expected trimmed account model gpt-6-luna, got %q", next.Accounts["acct-a"].Model)
	}
	if len(next.HiddenAccounts) != 1 || next.HiddenAccounts[0] != "acct-hidden" {
		t.Fatalf("expected deduplicated hidden_accounts [acct-hidden], got %v", next.HiddenAccounts)
	}
	redacted := next.Redact()
	if !redacted.HasManagementKey || redacted.ManagementKeyHint != "...1234" || !redacted.HasAPIKey || redacted.APIKeyHint != "...5678" {
		t.Fatalf("unexpected redacted config: %+v", redacted)
	}
	if redacted.Accounts["acct-a"].Model != "gpt-6-luna" || len(redacted.HiddenAccounts) != 1 || redacted.HiddenAccounts[0] != "acct-hidden" {
		t.Fatalf("redacted config dropped model or hidden_accounts: %+v", redacted)
	}

	// Clearing key while Enabled=true must fail validation.
	_, err = mergeConfigUpdate(next, ConfigUpdateRequest{
		Enabled:       true,
		ManagementURL: "http://127.0.0.1:8317",
		ClearAPIKey:   true,
		Timezone:      "Asia/Shanghai",
	})
	if err == nil {
		t.Fatalf("expected error when enabling without API key")
	}
}

func TestSlotPlannerNoRetroactiveFireAndWeekdayFilter(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	// Tuesday 2026-12-22 10:30
	now := time.Date(2026, 12, 22, 10, 30, 0, 0, loc)
	p := newWakePlanner(filepath.Join(t.TempDir(), "state.json"), newCPAClient())
	p.nowFn = func() time.Time { return now }
	p.randIntn = func(n int) int { return 0 }
	p.state.Config = Config{
		Enabled:              true,
		ManagementURL:        "http://127.0.0.1:8317",
		ManagementKey:        "m",
		APIKey:               "a",
		Timezone:             "Asia/Shanghai",
		Weekdays:             []int{int(time.Tuesday)},
		Model:                "gpt-5.6-luna",
		JitterMinMinutes:     1,
		JitterMaxMinutes:     5,
		MinAccountGapMinutes: 2,
		OnlyWhenLazy:         true,
		Prompts:              []string{"Hi"},
		Accounts: map[string]AccountSchedule{
			"acct-1": {Enabled: true, Times: []string{"06:00", "11:00"}},
		},
	}

	p.mu.Lock()
	p.ensurePlanLocked(now)
	p.mu.Unlock()

	due := p.dueEvents(now)
	if len(due) != 0 {
		t.Fatalf("past 06:00 slot should not fire retroactively, got %v", due)
	}
	planned := p.NextPlannedMap()
	if planned["acct-1"] != "2026-12-22 11:01:00" {
		t.Fatalf("expected next planned at 2026-12-22 11:01:00, got %q", planned["acct-1"])
	}

	// Switch weekdays to Wednesday only -> Tuesday 11:00 must not fire.
	p.plannedFires = map[string]time.Time{}
	p.skippedToday = map[string]bool{}
	p.state.Config.Weekdays = []int{int(time.Wednesday)}
	plannedWed := p.NextPlannedMap()
	if plannedWed["acct-1"] != "2026-12-23 06:01:00" {
		t.Fatalf("expected next planned on Wednesday 06:01:00, got %q", plannedWed["acct-1"])
	}
}

func TestFetchCredentialModelsAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v8/management/credentials/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("name") == "codex-missing.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]any{
				{"id": "gpt-image-2"},
				{"id": "gpt-6.1-sol"},
				{"id": "gpt-5.6-luna"},
				{"id": "gpt-6-luna"},
				{"id": "gpt-5.6-luna"},
			},
		})
	}))
	defer srv.Close()

	c := newCPAClient()
	models, err := c.FetchCredentialModels(context.Background(), srv.URL, "mgmt", "codex-a.json")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(models) != 4 || models[0] != "gpt-5.6-luna" || models[1] != "gpt-6-luna" || models[3] != "gpt-image-2" {
		t.Fatalf("unexpected sorted models: %v", models)
	}
	if _, err := c.FetchCredentialModels(context.Background(), srv.URL, "mgmt", "codex-missing.json"); err == nil {
		t.Fatalf("expected error on 404")
	}
}

func jsonInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}
func TestBlockedConcurrentRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	p := newWakePlanner(path, nil)
	p.state.Config.ManagementKey = "test"
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b"} {
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				p.check(context.Background(), id, "06:00", false, time.Now().In(p.GetConfig().Location()).Format("2006-01-02")+"|"+id+"|06:00")
			}(id)
		}
	}
	wg.Wait()
	q := newWakePlanner(path, nil)
	if len(q.state.ExecutedSlots) != 2 || len(q.state.Logs) != 2 {
		t.Fatal("duplicate")
	}
	seen := map[string]bool{}
	for _, l := range q.state.Logs {
		if l.Status != "skipped_binding" || (l.AuthID != "a" && l.AuthID != "b") || l.Prompt != "" || l.Message == "历史记录已脱敏" {
			t.Fatalf("unexpected log entry: %+v", l)
		}
		seen[l.AuthID] = true
	}
	if !seen["a"] || !seen["b"] {
		t.Fatalf("expected both real auth IDs in logs, got %+v", q.state.Logs)
	}
	q.statePath = ""
	if q.TriggerAccount(context.Background(), "a", "", false).Status != "error" {
		t.Fatal("save failure")
	}
}
func TestDryTarget(t *testing.T) {
	now := time.Now()
	w := &WindowInfo{RemainingPercent: 100, ResetAt: now.Add(5 * time.Hour).Format(time.RFC3339)}
	for _, bad := range []*WindowInfo{nil, {Missing: true}, {RemainingPercent: 100, ResetAt: "bad"}, {RemainingPercent: 100, ResetAt: now.Add(-time.Minute).Format(time.RFC3339)}, {RemainingPercent: 120, ResetAt: w.ResetAt}} {
		if validWindow(bad, now, 5*time.Hour) {
			t.Fatal("bad window")
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == schedulerRefreshOnePath && r.URL.Query().Get("auth_id") == "b" {
			return
		}
		if r.Method != "GET" || r.URL.RequestURI() != schedulerStatusPath {
			t.Error("unexpected request")
			rw.WriteHeader(403)
			return
		}
		json.NewEncoder(rw).Encode(map[string]any{"accounts": []AccountInfo{{AuthID: "a", Available: true, QuotaSource: "polled", FiveHour: w, LongWindow: w}, {AuthID: "b", Available: true, QuotaSource: "polled", FiveHour: w, LongWindow: &WindowInfo{UsedPercent: 99, RemainingPercent: 1, ResetAt: now.Add(6 * 24 * time.Hour).Format(time.RFC3339)}}}})
	}))
	defer srv.Close()
	p := newWakePlanner(filepath.Join(t.TempDir(), "state.json"), nil)
	p.state.Config.ManagementURL = srv.URL
	p.state.Config.ManagementKey = "test"
	p.state.Config.MinWeeklyPercent = 5
	if e := p.TriggerAccount(context.Background(), "b", "", true); e.Status != "skipped_weekly_low" {
		t.Fatal(e.Status)
	}
}
