package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBoundRequest(t *testing.T) {
	for _, mode := range []string{"ok", "timeout", "stale", "wrong", "low", "post_failed", "bad_response", "429", "disk", "crash"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			p := newWakePlanner(path, nil)
			c := &p.state.Config
			c.ManagementKey = "fake"
			c.Enabled = true
			c.OnlyWhenLazy = false
			c.MinWeeklyPercent = 5
			c.Accounts = map[string]AccountSchedule{"a": {Enabled: true, Times: []string{"06:00"}}, "b": {Enabled: true, Times: []string{"06:00"}}}
			key := time.Now().In(c.Location()).Format("2006-01-02") + "|b|06:00"
			samples, calls := 0, 0
			p.sample = func(_ context.Context, _, _, id string) (*AccountInfo, error) {
				samples++
				if id != "b" {
					t.Error("wrong quota target")
				}
				a := &AccountInfo{AuthID: id, Available: true, FiveHour: &WindowInfo{Kind: "five_hour", RemainingPercent: 100, ResetAt: time.Now().Add(5 * time.Hour).Format(time.RFC3339)}, LongWindow: &WindowInfo{Kind: "weekly", RemainingPercent: 100, ResetAt: time.Now().Add(6 * 24 * time.Hour).Format(time.RFC3339)}}
				switch mode {
				case "stale":
					a.CacheAgeSeconds = 11
				case "wrong":
					a.AuthID = "a"
				case "low":
					a.LongWindow.RemainingPercent = 1
					a.LongWindow.UsedPercent = 99
				}
				if samples == 2 {
					if mode == "post_failed" {
						return nil, errHost
					}
					a.FiveHour.RemainingPercent = 99
					a.FiveHour.UsedPercent = 1
				}
				return a, nil
			}
			if mode == "disk" {
				p.statePath = ""
			}
			p.execute = func(raw []byte) ([]byte, error) {
				calls++
				var req map[string]any
				if json.Unmarshal(raw, &req) != nil || req["auth_id"] != "b" || req["forced_provider"] != "codex" || req["stream"] != false || req["entry_protocol"] != "openai-response" {
					t.Error("binding lost")
				}
				q := newWakePlanner(path, nil)
				if _, ok := q.state.ExecutedSlots[key]; !ok || q.state.Logs[0].RequestResult != "unknown" {
					t.Error("missing durable reservation")
				}
				if mode == "crash" {
					panic("simulated")
				}
				if mode == "timeout" {
					return nil, errHost
				}
				if mode == "bad_response" {
					return []byte("{}"), nil
				}
				if mode == "429" {
					return []byte(`{"ok":false,"error":{"http_status":429,"message":"private"}}`), nil
				}
				return json.Marshal(map[string]any{"ok": true, "result": map[string]any{"status_code": 200, "body": []byte(`{"status":"completed"}`)}})
			}
			var wg sync.WaitGroup
			for i := 0; i < 5; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() {
						if v := recover(); v != nil && v != "simulated" {
							panic(v)
						}
					}()
					p.check(context.Background(), "b", "06:00", false, key)
				}()
			}
			wg.Wait()
			switch mode {
			case "wrong", "low", "stale", "disk":
				if calls != 0 {
					t.Fatal("unexpected send")
				}
				return
			}
			if calls != 1 {
				t.Fatal(calls)
			}
			q := newWakePlanner(path, nil)
			q.execute = p.execute
			q.sample = p.sample
			if got := q.check(context.Background(), "b", "06:00", false, key); got.Status != "skipped_duplicate" || calls != 1 {
				t.Fatal("replayed")
			}
			l := q.state.Logs[0]
			want := "request_ok"
			switch mode {
			case "timeout", "bad_response", "crash":
				want = "unknown"
			case "429":
				want = "request_failed"
			}
			if l.RequestResult != want {
				t.Fatal(l)
			}
			if l.AuthID != "b" {
				t.Fatalf("expected real auth_id b, got %q", l.AuthID)
			}
			if mode == "ok" && (l.Model != "gpt-5.6-luna" || l.HTTPStatus != 200) {
				t.Fatalf("expected model and HTTP 200 in log, got %+v", l)
			}
			if mode == "post_failed" && l.WindowResult != "unknown" || mode == "ok" && l.WindowResult != "usage_increased" {
				t.Fatal(l)
			}
			raw, _ := os.ReadFile(path)
			if strings.Contains(string(raw), "private") {
				t.Fatal("body persisted")
			}
		})
	}
}
