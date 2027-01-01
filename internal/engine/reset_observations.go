package engine

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// ResetObservation 是账号第一次读到提前恢复的时刻，不能证明所有账号已重置。
type ResetObservation struct {
	Group string `json:"group"`
	Kind  string `json:"kind"`
	At    int64  `json:"at"`
}

type resetReading struct {
	at, due int64
	left    float64
}

func reading(r store.Record) resetReading { return resetReading{r.Time, r.Reset, r.Remaining} }

// 重置前后留出一分钟的时钟误差。Codex 切换套餐时读数也可能回升，
// 因此还要求下次重置推后。Antigravity 可以回满但保持原来的周界线。
func earlyReset(provider string, old, cur resetReading) bool {
	if cur.at <= old.at || old.due <= cur.at+60 || cur.left <= old.left || cur.left > 100 {
		return false
	}
	moved := cur.due > old.due+60
	if provider == "antigravity" && !moved {
		return cur.left >= 95 && cur.left-old.left >= notify.RecoveryJump && absInt64(cur.due-old.due) <= 60
	}
	return (provider == "codex" || provider == "antigravity") && moved && (cur.left == 100 || cur.left-old.left >= notify.RecoveryJump)
}

type observationCache struct {
	gate    chan struct{}
	groups  map[string]string
	items   []ResetObservation
	days    int
	expires time.Time
}

// ResetObservations 独立于第三方站点和图表的可见时间范围。各设备共享同一次
// 扫描，读文件时不持有引擎锁。账号名称和打码由页面按最新状态处理。
func (e *Engine) ResetObservations(ctx context.Context) ([]ResetObservation, error) {
	cache := &e.observations
	select {
	case cache.gate <- struct{}{}:
		defer func() { <-cache.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.stopCh:
		return nil, ErrStopped
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	dir := e.dataDir
	groups := map[string]string{}
	for key, g := range e.groups {
		if (g.Provider == "codex" || g.Provider == "antigravity") && !g.withheld && !withheldGroupKey(key) {
			groups[key] = g.Provider
		}
	}
	days := min(e.cfg.HistoryRetentionDays, 40)
	e.mu.Unlock()
	if dir == "" || len(groups) == 0 {
		return []ResetObservation{}, nil
	}
	now := e.now().UTC()
	if now.Before(cache.expires) && days == cache.days && maps.Equal(groups, cache.groups) {
		return cache.items, nil
	}
	h := store.History{Dir: dir + "/history"}
	// 同一窗口的样本可能乱序补写。只留下判定需要的数值，不复制整份事件和样本。
	type series struct{ group, window string }
	samples := map[series][]resetReading{}
	err := h.Scan(ctx, now.AddDate(0, 0, -days), now, func(r store.Record) error {
		if r.Kind == "s" && groups[r.Group] != "" && r.Time > 0 {
			key := series{r.Group, r.Window}
			samples[key] = append(samples[key], reading(r))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := []ResetObservation{}
	for key, points := range samples {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		kind := historyWindowKind(GroupView{}, key.window)
		if kind != quota.KindFiveHour && kind != quota.KindSevenDay {
			continue
		}
		slices.SortStableFunc(points, func(a, b resetReading) int { return cmp.Compare(a.at, b.at) })
		for i, p := range points {
			if i > 0 && earlyReset(groups[key.group], points[i-1], p) {
				out = append(out, ResetObservation{key.group, kind, p.at})
			}
		}
	}
	slices.SortFunc(out, func(a, b ResetObservation) int {
		return cmp.Or(cmp.Compare(a.At, b.At), cmp.Compare(a.Group, b.Group), cmp.Compare(a.Kind, b.Kind))
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache.groups, cache.items, cache.days, cache.expires = groups, out, days, now.Add(time.Minute)
	return out, nil
}
