package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var errHost = errors.New("native host unavailable")

func pinnedRequest(id, model, prompt string) ([]byte, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(model) == "" {
		return nil, errHost
	}
	body, err := json.Marshal(map[string]any{"model": model, "input": prompt, "store": false, "stream": false, "max_output_tokens": 16})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"entry_protocol": "openai-response", "exit_protocol": "openai-response", "path": "/v1/responses", "forced_provider": "codex", "auth_id": id, "model": model, "stream": false, "body": body})
}
func classify(data []byte, err error) (string, int) {
	var env struct {
		OK    bool
		Error *struct {
			HTTP int `json:"http_status"`
		}
		Result struct {
			Status int `json:"status_code"`
			Body   []byte
		}
	}
	if err != nil || json.Unmarshal(data, &env) != nil {
		return "unknown", 0
	}
	if env.Error != nil {
		return "request_failed", env.Error.HTTP
	}
	var res struct {
		Status string
		Error  any
	}
	if env.OK && env.Result.Status == 200 && json.Unmarshal(env.Result.Body, &res) == nil && res.Status == "completed" && res.Error == nil {
		return "request_ok", 200
	}
	return "unknown", env.Result.Status
}
func (p *WakePlanner) recent(id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, v := range p.state.ExecutedSlots {
		fields := strings.SplitN(k, "|", 3)
		if len(fields) != 3 || fields[1] != id {
			continue
		}
		if t, err := time.Parse(time.RFC3339, v); err == nil && now.Sub(t) < 2*time.Minute {
			return true
		}
	}
	return false
}
