package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	void* call;
	void* free_buffer;
} cliproxy_host_api;
typedef int (*wake_call)(void*,const char*,const uint8_t*,size_t,cliproxy_buffer*);
typedef void (*wake_free)(void*,size_t);
static inline int wake_execute(cliproxy_host_api h,void *data,size_t n,cliproxy_buffer *out){
 return ((wake_call)h.call)(h.host_ctx,"host.model.execute",data,n,out);
}
static inline void wake_release(cliproxy_host_api h,cliproxy_buffer b){((wake_free)h.free_buffer)(b.ptr,b.len);}


typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);
*/
import "C"

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
	"unsafe"
)

//go:embed ui.html
var uiHTML []byte

var (
	plannerMu sync.Mutex
	planner   *WakePlanner
)

func main() {}

var nativeHost C.cliproxy_host_api

func nativeExecute(raw []byte) ([]byte, error) {
	h := nativeHost
	if h.call == nil || h.free_buffer == nil || h.host_ctx == nil || len(raw) == 0 {
		return nil, errHost
	}
	var out C.cliproxy_buffer
	rc := C.wake_execute(h, unsafe.Pointer(&raw[0]), C.size_t(len(raw)), &out)
	if out.ptr != nil {
		defer C.wake_release(h, out)
	}
	if rc != 0 || out.ptr == nil || out.len > 4<<20 {
		return nil, errHost
	}
	return C.GoBytes(out.ptr, C.int(out.len)), nil
}

func getPlanner() *WakePlanner {
	plannerMu.Lock()
	defer plannerMu.Unlock()
	if planner == nil {
		planner = newWakePlanner(defaultStatePath(), newCPAClient())
		if nativeHost.call != nil && nativeHost.free_buffer != nil && nativeHost.host_ctx != nil {
			planner.execute = nativeExecute
		}
		planner.Start()
	}
	return planner
}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	if host != nil {
		nativeHost = *host
	}
	plugin.abi_version = 1
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil || requestLen > 2<<20 {
		writeResponse(response, errorEnvelope("invalid method or request size"))
		return 1
	}
	var reqBytes []byte
	if request != nil && requestLen > 0 {
		reqBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, err := handleMethod(C.GoString(method), reqBytes)
	if err != nil {
		writeResponse(response, errorEnvelope(err.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, len C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	plannerMu.Lock()
	p := planner
	planner = nil
	plannerMu.Unlock()
	if p != nil {
		p.Stop()
	}
}

func handleMethod(method string, raw []byte) ([]byte, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		getPlanner()
		return json.Marshal(map[string]any{
			"ok": true,
			"result": map[string]any{
				"schema_version": 1,
				"metadata": map[string]any{
					"Name":             "Codex Wake Planner",
					"Version":          pluginVersion,
					"Author":           "TheMountainTree",
					"GitHubRepository": "https://github.com/TheMountainTree/codex-wake-planner",
					"ConfigFields":     []any{},
				},
				"capabilities": map[string]any{
					"management_api": true,
				},
			},
		})
	case "management.register":
		base := "/plugins/" + pluginID
		return json.Marshal(map[string]any{
			"ok": true,
			"result": map[string]any{
				"routes": []map[string]any{
					{"Method": http.MethodGet, "Path": base + "/state", "Description": "Get planner config, status, accounts, models, and logs."},
					{"Method": http.MethodPut, "Path": base + "/settings", "Description": "Save planner settings and schedule."},
					{"Method": http.MethodPost, "Path": base + "/test", "Description": "Test Management & API connectivity and list Codex accounts/models."},
					{"Method": http.MethodPost, "Path": base + "/trigger", "Description": "Dry-run or immediately wake one Codex account via a pinned CPA host call."},
					{"Method": http.MethodPost, "Path": base + "/logs/clear", "Description": "Clear execution logs."},
				},
				"resources": []map[string]any{
					{
						"Path":        "/ui",
						"Menu":        "Codex 定时唤醒",
						"Description": "自定义规划每日 Codex 账号唤醒时间（走 CPA 代理）",
					},
				},
			},
		})
	case "management.handle":
		var req struct {
			Method  string              `json:"Method"`
			Path    string              `json:"Path"`
			Headers map[string][]string `json:"Headers"`
			Query   map[string][]string `json:"Query"`
			Body    []byte              `json:"Body"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		return handleManagement(strings.ToUpper(strings.TrimSpace(req.Method)), req.Path, req.Body)
	default:
		return errorEnvelope("unknown method"), nil
	}
}

func normalizeRoutePath(path string) string {
	p := strings.TrimRight(strings.TrimSpace(path), "/")
	for _, prefix := range []string{
		"/v0/management/plugins/" + pluginID,
		"/plugins/" + pluginID,
	} {
		if p == prefix {
			return "/"
		}
		if strings.HasPrefix(p, prefix+"/") {
			return strings.TrimPrefix(p, prefix)
		}
	}
	return p
}

func handleManagement(method, path string, body []byte) ([]byte, error) {
	if path == "/v0/resource/plugins/"+pluginID+"/ui" || strings.HasSuffix(path, "/plugins/"+pluginID+"/ui") || path == "/ui" {
		return rawResponse(http.StatusOK, "text/html; charset=utf-8", uiHTML)
	}
	p := getPlanner()
	route := normalizeRoutePath(path)

	switch {
	case method == http.MethodGet && route == "/state":
		return handleGetState(p)
	case method == http.MethodPut && route == "/settings":
		return handlePutConfig(p, body)
	case method == http.MethodPost && route == "/test":
		return handleTestConnection(p, body)
	case method == http.MethodPost && route == "/trigger":
		return handleTrigger(p, body)
	case method == http.MethodPost && route == "/logs/clear":
		if err := p.ClearLogs(); err != nil {
			return jsonResponse(http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return jsonResponse(http.StatusOK, map[string]bool{"ok": true})
	default:
		return jsonResponse(http.StatusNotFound, map[string]string{"error": "route not found: " + method + " " + path})
	}
}

func handleGetState(p *WakePlanner) ([]byte, error) {
	cfg := p.GetConfig()
	loc := cfg.Location()
	now := p.nowFn().In(loc)

	resp := map[string]any{
		"plugin_id":     pluginID,
		"version":       pluginVersion,
		"server_time":   now.Format("2006-01-02 15:04:05"),
		"timezone":      cfg.Timezone,
		"config":        cfg.Redact(),
		"next_planned":  p.NextPlannedMap(),
		"logs":          p.SnapshotLogs(),
		"accounts":      []AccountInfo{},
		"models":        []string{},
		"has_scheduler": false,
		"fetch_errors":  map[string]string{},
	}
	fetchErrors := resp["fetch_errors"].(map[string]string)

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	var mergedAcctModels []string
	if strings.TrimSpace(cfg.ManagementKey) != "" {
		snap, err := p.client.FetchAccounts(ctx, cfg.ManagementURL, cfg.ManagementKey)
		if err != nil {
			fetchErrors["management"] = err.Error()
		} else {
			resp["has_scheduler"] = snap.HasScheduler
			resp["accounts"] = snap.Accounts
			for _, a := range snap.Accounts {
				mergedAcctModels = append(mergedAcctModels, a.AvailableModels...)
			}
		}
	}
	var models []string
	if strings.TrimSpace(cfg.APIKey) != "" {
		fetched, err := p.client.FetchModels(ctx, cfg.EffectiveAPIBaseURL(), cfg.APIKey)
		if err != nil {
			fetchErrors["api"] = err.Error()
		} else {
			models = fetched
		}
	}
	if len(models) == 0 && len(mergedAcctModels) > 0 {
		models = sortAndDedupeModels(mergedAcctModels)
	}
	if models != nil {
		resp["models"] = models
	}
	return jsonResponse(http.StatusOK, resp)
}

func handlePutConfig(p *WakePlanner, body []byte) ([]byte, error) {
	var req ConfigUpdateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": "无效 JSON: " + err.Error()})
	}
	saved, err := p.UpdateConfig(req)
	if err != nil {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return jsonResponse(http.StatusOK, map[string]any{
		"ok":           true,
		"config":       saved.Redact(),
		"next_planned": p.NextPlannedMap(),
	})
}

func handleTestConnection(p *WakePlanner, body []byte) ([]byte, error) {
	var req struct {
		ManagementURL string `json:"management_url"`
		ManagementKey string `json:"management_key"`
		APIBaseURL    string `json:"api_base_url"`
		APIKey        string `json:"api_key"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return jsonResponse(http.StatusBadRequest, map[string]string{"error": "无效 JSON: " + err.Error()})
		}
	}
	existing := p.GetConfig()
	mgmtURL := strings.TrimSpace(req.ManagementURL)
	if mgmtURL == "" {
		mgmtURL = existing.ManagementURL
	}
	mgmtURL, err := normalizeURL(mgmtURL, false)
	if err != nil {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": "管理 URL 错误: " + err.Error()})
	}
	mgmtKey := strings.TrimSpace(req.ManagementKey)
	if mgmtKey == "" {
		mgmtKey = existing.ManagementKey
	}

	apiBase := strings.TrimSpace(req.APIBaseURL)
	if apiBase == "" {
		apiBase = mgmtURL
	}
	apiBase, err = normalizeURL(apiBase, false)
	if err != nil {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": "API Base URL 错误: " + err.Error()})
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		apiKey = existing.APIKey
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out := map[string]any{
		"management_ok": false,
		"api_ok":        false,
		"has_scheduler": false,
		"accounts":      []AccountInfo{},
		"models":        []string{},
	}

	var mergedAcctModels []string
	if mgmtKey == "" {
		out["management_error"] = "请填写管理密钥"
	} else {
		snap, err := p.client.FetchAccounts(ctx, mgmtURL, mgmtKey)
		if err != nil {
			out["management_error"] = err.Error()
		} else {
			out["management_ok"] = true
			out["has_scheduler"] = snap.HasScheduler
			out["accounts"] = snap.Accounts
			for _, a := range snap.Accounts {
				mergedAcctModels = append(mergedAcctModels, a.AvailableModels...)
			}
		}
	}

	var models []string
	if apiKey == "" {
		out["api_error"] = "请填写 API Key"
	} else {
		fetched, err := p.client.FetchModels(ctx, apiBase, apiKey)
		if err != nil {
			out["api_error"] = err.Error()
		} else {
			out["api_ok"] = true
			models = fetched
		}
	}
	if len(models) == 0 && len(mergedAcctModels) > 0 {
		models = sortAndDedupeModels(mergedAcctModels)
	}
	if models != nil {
		out["models"] = models
	}

	return jsonResponse(http.StatusOK, out)
}

func handleTrigger(p *WakePlanner, body []byte) ([]byte, error) {
	var req struct {
		AuthID string `json:"auth_id"`
		DryRun bool   `json:"dry_run"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return jsonResponse(http.StatusBadRequest, map[string]string{"error": "无效 JSON: " + err.Error()})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	entry := p.TriggerAccount(ctx, req.AuthID, "", req.DryRun)
	code := http.StatusOK
	if entry.Status == "error" {
		code = http.StatusBadGateway
	}
	return jsonResponse(code, entry)
}

func jsonResponse(statusCode int, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return rawResponse(statusCode, "application/json; charset=utf-8", data)
}

func rawResponse(statusCode int, contentType string, body []byte) ([]byte, error) {
	return json.Marshal(map[string]any{
		"ok": true,
		"result": map[string]any{
			"StatusCode": statusCode,
			"Headers": map[string][]string{
				"Content-Type":  {contentType},
				"Cache-Control": {"no-store"},
			},
			"Body": body,
		},
	})
}

func errorEnvelope(message string) []byte {
	data, _ := json.Marshal(map[string]any{
		"ok":    false,
		"error": map[string]string{"code": "plugin_error", "message": message},
	})
	return data
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
