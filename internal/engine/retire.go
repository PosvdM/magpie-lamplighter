package engine

import (
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// Magpie 暂时没有列出账号时仍保留通知基线、点火保护和刷新间隔。
// 只用成功读到的原始列表判断，关闭服务、监控或账号都不算删除。
const absentRetention = 40 * 24 * time.Hour

// 组键为 provider:pin:provider:group。pin 也可能含冒号。
// 无法判断归属的旧键不参与清理。
func groupPin(key string) string {
	provider, rest, ok := strings.Cut(key, ":")
	if ok && provider != "" {
		if i := strings.LastIndex(rest, ":"+provider+":"); i > 0 {
			return rest[:i]
		}
	}
	return ""
}

// retireAbsent 由主循环在替换账号列表时调用，调用方持有 mu。
func (e *Engine) retireAbsent(accounts []host.Account) {
	st := e.state
	if st == nil {
		return
	}
	present := make(map[string]bool, len(accounts))
	for _, a := range accounts {
		present[a.Pin] = true
	}
	now := e.now()
	expired := map[string]bool{}
	for pin, since := range st.AbsentSince {
		switch {
		case present[pin] || since > now.Unix():
			delete(st.AbsentSince, pin)
			e.dirty = true
		case now.Sub(time.Unix(since, 0)) >= absentRetention && !e.keptLocked(pin):
			expired[pin] = true
		}
	}
	mark := func(pin string) {
		if pin == "" || present[pin] {
			return
		}
		if _, ok := st.AbsentSince[pin]; ok {
			return
		}
		if st.AbsentSince == nil {
			st.AbsentSince = map[string]int64{}
		}
		st.AbsentSince[pin] = now.Unix()
		e.dirty = true
	}
	for pin := range st.Plans {
		mark(pin)
	}
	for pin := range st.Credentials {
		mark(pin)
	}
	for pin := range st.KeptRefresh {
		mark(pin)
	}
	for key := range st.Groups {
		pin := groupPin(key)
		mark(pin)
		if expired[pin] {
			delete(st.Groups, key)
			delete(e.alertedAt, key)
			delete(e.keptFiveReset, key)
		}
	}
	for key := range st.Scheduler {
		pin := groupPin(key)
		mark(pin)
		if expired[pin] {
			delete(st.Scheduler, key)
		}
	}
	for pin := range expired {
		delete(st.AbsentSince, pin)
		delete(st.Plans, pin)
		delete(st.Credentials, pin)
		delete(st.KeptRefresh, pin)
		delete(e.credProblems, pin)
		delete(e.plans, pin)
		delete(e.credNoticeTried, pin)
		delete(e.keptHeld, pin)
		delete(e.renewedAt, pin)
		delete(e.passiveAt, pin)
		delete(e.activeAt, pin)
		e.dirty = true
	}
}
