package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const lazyCloseThreshold = 5 * time.Minute

type plannerEvent struct {
	Key    string
	Day    string
	AuthID string
	Slot   string
	FireAt time.Time
}

// WakePlanner owns persisted config, jittered daily planning, and serialized wake execution.
type WakePlanner struct {
	execute func([]byte) ([]byte, error)
	sample  func(context.Context, string, string, string) (*AccountInfo, error)

	mu           sync.Mutex
	checkMu      sync.Mutex
	statePath    string
	state        PersistedState
	client       *CPAClient
	plannedFires map[string]time.Time // key: YYYY-MM-DD|auth_id|HH:MM
	skippedToday map[string]bool      // slots already past when first observed (no retroactive fire)
	randIntn     func(n int) int
	nowFn        func() time.Time

	loopMu  sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func newWakePlanner(statePath string, client *CPAClient) *WakePlanner {
	st, err := loadPersistedState(statePath)
	if err != nil {
		st = PersistedState{Config: defaultConfig(), ExecutedSlots: map[string]string{}}
		st.Config.Enabled = false
		statePath = ""
	}
	if client == nil {
		client = newCPAClient()
	}
	return &WakePlanner{
		statePath: statePath,
		state:     st,
		client:    client, sample: client.RefreshAccount,
		plannedFires: map[string]time.Time{},
		skippedToday: map[string]bool{},
		randIntn:     cryptoRandIntn,
		nowFn:        time.Now,
	}
}

func cryptoRandIntn(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

func (p *WakePlanner) Start() {
	p.loopMu.Lock()
	defer p.loopMu.Unlock()
	if p.running {
		return
	}
	// Seed today's plan immediately so past slots before startup are marked skipped, not retroactively fired.
	p.mu.Lock()
	p.ensurePlanLocked(p.nowFn())
	p.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.cancel = cancel
	p.done = done
	p.running = true

	go func() {
		defer close(done)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.tick(ctx)
			}
		}
	}()
}

func (p *WakePlanner) Stop() {
	p.loopMu.Lock()
	if !p.running {
		p.loopMu.Unlock()
		return
	}
	cancel := p.cancel
	done := p.done
	p.running = false
	p.cancel = nil
	p.done = nil
	p.loopMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (p *WakePlanner) GetConfig() Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneConfig(p.state.Config)
}

func (p *WakePlanner) UpdateConfig(req ConfigUpdateRequest) (Config, error) {
	p.checkMu.Lock()
	defer p.checkMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	next, err := mergeConfigUpdate(p.state.Config, req)
	if err != nil {
		return Config{}, err
	}
	prev := p.state.Config
	p.state.Config = next
	// Clear pending plan and re-plan from "now" so past slots are NOT fired retroactively.
	p.plannedFires = map[string]time.Time{}
	p.skippedToday = map[string]bool{}
	now := p.nowFn()
	p.ensurePlanLocked(now)
	if err := savePersistedState(p.statePath, p.state); err != nil {
		p.state.Config = prev
		p.plannedFires = map[string]time.Time{}
		return Config{}, fmt.Errorf("保存配置失败: %w", err)
	}
	return cloneConfig(next), nil
}

func (p *WakePlanner) ClearLogs() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Logs = []ExecutionLog{}
	return savePersistedState(p.statePath, p.state)
}

func (p *WakePlanner) SnapshotLogs() []ExecutionLog {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ExecutionLog, len(p.state.Logs))
	copy(out, p.state.Logs)
	return out
}

func (p *WakePlanner) NextPlannedMap() map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.nowFn()
	p.ensurePlanLocked(now)
	loc := p.state.Config.Location()
	out := map[string]string{}
	if !p.state.Config.Enabled {
		return out
	}
	earliest := map[string]time.Time{}
	for key, fireAt := range p.plannedFires {
		if _, done := p.state.ExecutedSlots[key]; done {
			continue
		}
		if p.skippedToday[key] || fireAt.Before(now.Add(-time.Minute)) {
			continue
		}
		parts := strings.Split(key, "|")
		if len(parts) != 3 {
			continue
		}
		authID := parts[1]
		if cur, ok := earliest[authID]; !ok || fireAt.Before(cur) {
			earliest[authID] = fireAt
		}
	}
	for authID, t := range earliest {
		out[authID] = t.In(loc).Format("2006-01-02 15:04:05")
	}
	return out
}

func (p *WakePlanner) record(e ExecutionLog, key string) ExecutionLog {
	p.mu.Lock()
	defer p.mu.Unlock()
	if key != "" {
		if _, ok := p.state.ExecutedSlots[key]; ok {
			e.Status = "skipped_duplicate"
			e.Message = "该时段已处理"
			return e
		}
		now := p.nowFn()
		p.state.ExecutedSlots[key] = now.Format(time.RFC3339)
		pruneExecutedSlots(p.state.ExecutedSlots, now, p.state.Config.Location())
	}
	prev := p.state.Logs
	base := prev
	if key == "" && e.RequestResult != "" && len(prev) > 0 && prev[0].AuthID == e.AuthID && prev[0].Time == e.Time && prev[0].RequestResult == "unknown" {
		base = prev[1:]
	}
	p.state.Logs = append([]ExecutionLog{e}, base...)
	if len(p.state.Logs) > maxLogEntries {
		p.state.Logs = p.state.Logs[:maxLogEntries]
	}
	if p.statePath == "" || savePersistedState(p.statePath, p.state) != nil {
		p.state.Logs = prev
		delete(p.state.ExecutedSlots, key)
		e.Status = "error"
		e.Message = "状态写入失败，请核查记录，禁止自动重发"
	}
	return e
}

// ensurePlanLocked builds jittered firing times for today (and tomorrow for NextPlannedMap display).
// Slots whose base time + jitterMax is already in the past when first observed are marked skippedToday.
func (p *WakePlanner) ensurePlanLocked(now time.Time) {
	cfg := p.state.Config
	loc := cfg.Location()
	localNow := now.In(loc)
	todayKey := localNow.Format("2006-01-02")
	tomorrowKey := localNow.AddDate(0, 0, 1).Format("2006-01-02")

	// Drop stale entries older than today.
	for k := range p.plannedFires {
		parts := strings.SplitN(k, "|", 2)
		if len(parts) < 1 || parts[0] < todayKey {
			delete(p.plannedFires, k)
		}
	}
	for k := range p.skippedToday {
		parts := strings.SplitN(k, "|", 2)
		if len(parts) < 1 || parts[0] < todayKey {
			delete(p.skippedToday, k)
		}
	}

	authIDs := make([]string, 0, len(cfg.Accounts))
	for id, sched := range cfg.Accounts {
		if sched.Enabled && len(sched.Times) > 0 {
			authIDs = append(authIDs, id)
		}
	}
	sort.Strings(authIDs)

	for _, dayOffset := range []int{0, 1} {
		dayDate := time.Date(localNow.Year(), localNow.Month(), localNow.Day()+dayOffset, 0, 0, 0, 0, loc)
		dayStr := dayDate.Format("2006-01-02")
		if dayStr != todayKey && dayStr != tomorrowKey {
			continue
		}
		if len(cfg.Weekdays) > 0 && !slices.Contains(cfg.Weekdays, int(dayDate.Weekday())) {
			continue
		}

		// Collect already-planned fire times for this day so min gap is honored across slots.
		existingTimes := make([]time.Time, 0)
		for k, ft := range p.plannedFires {
			if strings.HasPrefix(k, dayStr+"|") {
				existingTimes = append(existingTimes, ft)
			}
		}

		type pendingSlot struct {
			key    string
			baseAt time.Time
			authID string
			slot   string
		}
		var newSlots []pendingSlot
		for _, authID := range authIDs {
			sched := cfg.Accounts[authID]
			for _, slot := range sched.Times {
				key := dayStr + "|" + authID + "|" + slot
				if _, ok := p.plannedFires[key]; ok {
					continue
				}
				if p.skippedToday[key] {
					continue
				}
				if _, done := p.state.ExecutedSlots[key]; done {
					continue
				}
				parts := strings.Split(slot, ":")
				if len(parts) != 2 {
					continue
				}
				h, errH := strconv.Atoi(parts[0])
				m, errM := strconv.Atoi(parts[1])
				if errH != nil || errM != nil {
					continue
				}
				baseAt := time.Date(dayDate.Year(), dayDate.Month(), dayDate.Day(), h, m, 0, 0, loc)
				maxAt := baseAt.Add(time.Duration(cfg.JitterMaxMinutes) * time.Minute)
				if dayOffset == 0 && localNow.After(maxAt) {
					p.skippedToday[key] = true
					continue
				}
				newSlots = append(newSlots, pendingSlot{key: key, baseAt: baseAt, authID: authID, slot: slot})
			}
		}
		sort.Slice(newSlots, func(i, j int) bool {
			if !newSlots[i].baseAt.Equal(newSlots[j].baseAt) {
				return newSlots[i].baseAt.Before(newSlots[j].baseAt)
			}
			return newSlots[i].authID < newSlots[j].authID
		})

		gap := time.Duration(cfg.MinAccountGapMinutes) * time.Minute
		for _, ns := range newSlots {
			jitterMin := cfg.JitterMinMinutes
			jitterMax := cfg.JitterMaxMinutes
			span := jitterMax - jitterMin
			chosenMin := jitterMin
			if span > 0 {
				chosenMin += p.randIntn(span + 1)
			}
			sec := p.randIntn(60)
			candidate := ns.baseAt.Add(time.Duration(chosenMin)*time.Minute + time.Duration(sec)*time.Second)
			if dayOffset == 0 && candidate.Before(localNow) {
				// Never replay missed jittered slots.
				p.skippedToday[ns.key] = true
				continue
			}
			if gap > 0 {
				for _, prev := range existingTimes {
					diff := candidate.Sub(prev)
					if diff < 0 {
						diff = -diff
					}
					if diff < gap {
						shifted := prev.Add(gap)
						if shifted.After(candidate) {
							candidate = shifted
						}
					}
				}
			}
			p.plannedFires[ns.key] = candidate
			existingTimes = append(existingTimes, candidate)
		}
	}
}

func (p *WakePlanner) dueEvents(now time.Time) []plannerEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Config.Enabled {
		return nil
	}
	p.ensurePlanLocked(now)
	var due []plannerEvent
	for key, fireAt := range p.plannedFires {
		if _, done := p.state.ExecutedSlots[key]; done {
			continue
		}
		if p.skippedToday[key] {
			continue
		}
		if !fireAt.After(now) {
			parts := strings.Split(key, "|")
			if len(parts) != 3 {
				continue
			}
			due = append(due, plannerEvent{
				Key:    key,
				Day:    parts[0],
				AuthID: parts[1],
				Slot:   parts[2],
				FireAt: fireAt,
			})
		}
	}
	sort.Slice(due, func(i, j int) bool {
		if !due[i].FireAt.Equal(due[j].FireAt) {
			return due[i].FireAt.Before(due[j].FireAt)
		}
		return due[i].AuthID < due[j].AuthID
	})
	return due
}

func (p *WakePlanner) tick(ctx context.Context) {
	now := p.nowFn()
	events := p.dueEvents(now)
	for _, ev := range events {
		if ctx.Err() != nil {
			return
		}
		p.check(ctx, ev.AuthID, ev.Slot, false, ev.Key)
	}
}

// IsLazyFiveHour reports whether the account's 5-hour quota window appears unactivated (lazy).
func IsLazyFiveHour(fiveHour *WindowInfo, observedAt, now time.Time) (bool, string) {
	if fiveHour == nil || fiveHour.Missing {
		return false, "5 小时窗口缺失，无法判断"
	}
	if strings.TrimSpace(fiveHour.ResetAt) == "" {
		return false, "5 小时重置时间为空，无法判断"
	}
	resetAt, err := time.Parse(time.RFC3339Nano, fiveHour.ResetAt)
	if err != nil {
		resetAt, err = time.Parse(time.RFC3339, fiveHour.ResetAt)
		if err != nil {
			return false, "5 小时重置时间无法解析，无法判断"
		}
	}
	if !resetAt.After(now) {
		return false, "5 小时窗口已过期，需要刷新"
	}
	if fiveHour.UsedPercent == 0 {
		expected := observedAt.Add(5 * time.Hour)
		diff := resetAt.Sub(expected)
		if diff < 0 {
			diff = -diff
		}
		if diff <= lazyCloseThreshold {
			return true, "已用 0% 且重置时间贴近当前+5h，判定为未激活懒窗口"
		}
	}
	return false, fmt.Sprintf("5 小时周期已激活（已用 %.0f%%，重置于 %s）", fiveHour.UsedPercent, resetAt.In(now.Location()).Format("15:04"))
}

func validWindow(w *WindowInfo, now time.Time, limit time.Duration) bool {
	if w == nil || w.Missing || w.UsedPercent < 0 || w.RemainingPercent <= 0 || math.Abs(w.UsedPercent+w.RemainingPercent-100) > 0.01 || math.IsNaN(w.UsedPercent+w.RemainingPercent) {
		return false
	}
	reset, err := time.Parse(time.RFC3339Nano, w.ResetAt)
	return err == nil && reset.After(now) && reset.Sub(now) <= limit+time.Minute
}
func (p *WakePlanner) TriggerAccount(ctx context.Context, id, slot string, dry bool) ExecutionLog {
	return p.check(ctx, id, slot, dry, "")
}
func (p *WakePlanner) check(ctx context.Context, id, slot string, dry bool, key string) ExecutionLog {
	if key == "" && !p.checkMu.TryLock() {
		return ExecutionLog{Status: "skipped_busy", Message: "已有检查执行中，未发送"}
	}
	if key != "" {
		p.checkMu.Lock()
	}
	defer p.checkMu.Unlock()
	cfg := p.GetConfig()
	startTime := p.nowFn()
	now := startTime
	id = strings.TrimSpace(id)
	if slot == "" {
		slot = "manual"
		if dry {
			slot = "dry-run"
		}
	}
	e := ExecutionLog{Time: now.In(cfg.Location()).Format("2006-01-02 15:04:05"), AuthID: id, Slot: slot, DryRun: dry}
	finish := func(status, msg string) ExecutionLog {
		e.Status = status
		e.Message = msg
		e.DurationMs = p.nowFn().Sub(startTime).Milliseconds()
		return p.record(e, key)
	}
	if key != "" {
		p.mu.Lock()
		_, done := p.state.ExecutedSlots[key]
		p.mu.Unlock()
		if done {
			return finish("skipped_duplicate", "重复时段")
		}
	}
	if id == "" || cfg.ManagementKey == "" || ctx.Err() != nil {
		return finish("error", "检查参数或管理连接不可用")
	}
	if !dry && p.execute == nil {
		return finish("skipped_binding", "原生绑定接口不可用")
	}
	sched, known := cfg.Accounts[id]
	model := strings.TrimSpace(sched.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.Model)
	}
	if model != "" {
		e.Model = model
	}
	if !dry {
		if !known || !sched.Enabled || strings.Contains(id, "|") {
			return finish("skipped_unknown", "未配置或已停用")
		}
		if key != "" && (!cfg.Enabled || !slices.Contains(sched.Times, slot) || !strings.HasPrefix(key, now.In(cfg.Location()).Format("2006-01-02")+"|")) {
			return finish("skipped_unknown", "排程已改变")
		}
		if p.recent(id, now) {
			return finish("skipped_duplicate", "两分钟内已提交过该账号请求")
		}
	}
	a, err := p.sample(ctx, cfg.ManagementURL, cfg.ManagementKey, id)
	now = p.nowFn()
	if err != nil || a == nil || a.AuthID != id || !a.Available || a.AuthFailure || a.CacheAgeSeconds < 0 || a.CacheAgeSeconds > 10 || !validWindow(a.FiveHour, now, 5*time.Hour) || !validWindow(a.LongWindow, now, 7*24*time.Hour) {
		return finish("skipped_unknown", "目标不可用或额度不完整、过期，未发送")
	}
	e.FiveHourBefore = &a.FiveHour.RemainingPercent
	e.WeeklyRemaining = &a.LongWindow.RemainingPercent
	if *e.WeeklyRemaining < cfg.MinWeeklyPercent {
		return finish("skipped_weekly_low", "周额度不足")
	}
	if lazy, reason := IsLazyFiveHour(a.FiveHour, now.Add(-time.Duration(a.CacheAgeSeconds)*time.Second), now); cfg.OnlyWhenLazy && !lazy {
		return finish("skipped_active", reason)
	}
	if dry {
		return finish("dry_run_ok", "额度初检通过，未发送")
	}
	if model == "" || ctx.Err() != nil {
		return finish("skipped_unknown", "模型或检查状态无效")
	}
	prompt := defaultPrompts[0]
	if len(cfg.Prompts) > 0 {
		prompt = cfg.Prompts[p.randIntn(len(cfg.Prompts))]
	}
	raw, err := pinnedRequest(id, model, prompt)
	if err != nil {
		return finish("error", "请求构造失败")
	}
	if key == "" {
		key = now.In(cfg.Location()).Format("2006-01-02") + "|" + id + "|manual-" + strconv.FormatInt(now.UnixNano(), 10)
	}
	e.RequestResult = "unknown"
	e.WindowResult = "unknown"
	claim := finish("unknown", "已保留时段，执行结果未知，不自动重发")
	if claim.Status != "unknown" {
		return claim
	}
	key = ""
	body, callErr := p.execute(raw)
	e.RequestResult, e.HTTPStatus = classify(body, callErr)
	after, refreshErr := p.sample(ctx, cfg.ManagementURL, cfg.ManagementKey, id)
	if refreshErr == nil && after != nil && after.AuthID == id && after.CacheAgeSeconds >= 0 && after.CacheAgeSeconds <= 10 && validWindow(after.FiveHour, p.nowFn(), 5*time.Hour) {
		e.FiveHourAfter = &after.FiveHour.RemainingPercent
		e.WindowResult = "no_observed_increase"
		if after.FiveHour.UsedPercent > a.FiveHour.UsedPercent {
			e.WindowResult = "usage_increased"
		} else if after.FiveHour.UsedPercent < a.FiveHour.UsedPercent {
			e.WindowResult = "usage_decreased"
		}
	}
	reqDesc := map[string]string{"unknown": "请求结果未知", "request_ok": "请求已完成", "request_failed": "宿主返回错误"}[e.RequestResult]
	if e.HTTPStatus > 0 {
		reqDesc = fmt.Sprintf("%s (HTTP %d)", reqDesc, e.HTTPStatus)
	}
	winDesc := map[string]string{"unknown": "窗口未知", "no_observed_increase": "未观察到用量增加", "usage_increased": "目标5小时用量增加", "usage_decreased": "目标5小时用量下降"}[e.WindowResult]
	msg := reqDesc + "，" + winDesc
	return finish(e.RequestResult, msg)
}
