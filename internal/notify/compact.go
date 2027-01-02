package notify

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// BarkStep 的 Available 是到 At 时预计可用的账号总数。
type BarkStep struct {
	At        time.Time
	Available int
}

// BarkAvailability 的 Available 是实测可用数，负值表示未知。只有合计事件
// 才设置 AllDown 或 Back。Account 和 Window 仅用于获准合并的单号耗尽通知。
type BarkAvailability struct {
	Available, Total int
	Steps            []BarkStep
	Incomplete       bool
	AllDown, Back    bool
	Unconfirmed      bool
	Account, Window  string
}

// BarkSummary 只含 Bark 选中的窗口和脱敏后的显示名。合计的 Label 不带账号名。
type BarkSummary struct {
	Now          time.Time
	Location     *time.Location
	English      bool
	Label        string
	Items        []Item
	Availability *BarkAvailability
	Depletes     time.Time
}

func (s BarkSummary) text(zh, en string) string {
	if s.English {
		return en
	}
	return zh
}

func (s BarkSummary) title(icon, what string) string {
	return icon + " " + s.Label + " · " + what
}

func barkInline(v string) string { return strings.Join(strings.Fields(v), " ") }

// CompactBark 为锁屏整理额度通知。返回空字符串时，发送方沿用原文。
func CompactBark(s BarkSummary) (title, body string) {
	s.Label = barkInline(s.Label)
	if s.Label == "" {
		return "", ""
	}
	if s.Location == nil {
		s.Location = s.Now.Location()
	}
	s.Now = s.Now.In(s.Location)
	if a := s.Availability; a != nil && (a.AllDown || a.Back) {
		return s.pool(a)
	}
	if len(s.Items) == 0 {
		return "", ""
	}
	first := s.Items[0]
	total := first.Scope == config.ScopeTotal
	if !total && first.Scope != config.ScopeAccount {
		return "", ""
	}

	names := barkWindowNames(s.Items)
	if names == nil {
		return "", ""
	}
	// 一条通知可以有不同等级的阈值变化，但恢复和重置提醒各自成条。
	worst := first.Type
	var values, hints []string
	recovered := true
	for _, item := range s.Items {
		thresholds := severityRank[first.Type] > 0 && severityRank[item.Type] > 0
		if item.Scope != first.Scope || item.Type != first.Type && !thresholds {
			return "", ""
		}
		if severityRank[item.Type] > severityRank[worst] {
			worst = item.Type
		}
		if item.Type == config.TypeExhausted {
			values = append(values, s.text("耗尽", "exhausted"))
			hints = append(hints, s.windowForecast(item))
			continue
		}
		value := s.text("未知", "unknown")
		if p := item.RemainingPercent; p != nil && *p >= 0 && *p <= 100 {
			if *p == 0 || !total && *p <= ExhaustedRemaining {
				value, recovered = "0%", false
			} else {
				value = forecastPercent(*p)
			}
		} else {
			recovered = false
		}
		values = append(values, value)
		hints = append(hints, s.reset(item, total))
	}
	windows := strings.Join(names, s.text("、", " / "))
	scope := ""
	if total {
		scope = s.text("合计", "total ")
	}
	body = hints[0]
	if !barkSame(hints) {
		body = barkPairs(names, hints)
	}
	value := values[0]
	shared := barkSame(values)
	switch worst {
	case config.TypeReminder:
		what := s.text("即将重置", "resets soon")
		if total {
			what = s.text("有账号即将重置", "resets soon for some accounts")
		}
		left := barkPairs(names, values)
		if shared {
			left = scope + s.text("剩余 "+value, value+" left")
		}
		if total && first.ResetAt == "" && len(names) == 1 {
			body = left
		} else {
			body = left + " · " + body
		}
		return s.title("⏰", windows+" "+what), body
	case config.TypeRecovery:
		// Magpie shows an elapsed window as full even without a new reading.
		if slices.ContainsFunc(s.Items, func(i Item) bool { return i.elapsed }) {
			return s.title("⏰", windows+s.text(" 重置时间已到", " reset time reached")), s.text("额度恢复待确认", "Quota recovery not yet confirmed")
		}
		if count := s.count(); count != "" {
			body = count
		}
		if a := s.Availability; a != nil && a.Total > 0 && a.Available == 0 {
			what := scope + barkPairs(names, values)
			if recovered && shared {
				what = windows + " " + scope + s.text("回升至 ", "rose to ") + value
			}
			return s.title("⚪", what), s.text("仍无可用账号", "No accounts available yet")
		}
		// 换周期后第一次读数也可能已用完，不据此声称账号可用。
		if !recovered {
			what := scope + s.text("周期更新", "new cycle") + " · " + barkPairs(names, values)
			return s.title("⚪", what), body
		}
		what := scope + s.text("已恢复", "recovered") + " · " + barkPairs(names, values)
		if shared {
			what = windows + " " + scope + s.text("已恢复至 ", "recovered to ") + value
		}
		return s.title("🟢", what), body
	case config.TypeExhausted:
		if shared {
			if total {
				return s.title("🔴", windows+s.text(" 合计额度耗尽", " total quota exhausted")), body
			}
			return s.title("🔴", s.quotaName(windows)+s.text("耗尽", " exhausted")), body
		}
	case config.TypeLow, config.TypeCritical, config.TypeNotice:
		if len(names) == 1 && !s.Now.IsZero() && s.Depletes.After(s.Now) {
			reset, _ := time.Parse(time.RFC3339, first.ResetAt)
			if reset.IsZero() || s.Depletes.Before(reset) {
				wait := s.wait(s.Depletes)
				body = s.text(barkExpected(wait)+"耗尽", "Expected to run out "+wait)
			}
		}
	default:
		return "", ""
	}
	icon := "🟡"
	switch worst {
	case config.TypeLow:
		icon = "🟠"
	case config.TypeCritical, config.TypeExhausted:
		icon = "🔴"
	}
	what := joinNonEmpty(" ", scope, barkPairs(names, values))
	if shared {
		what = windows + " " + scope + s.text("剩余 "+value, value+" left")
	}
	return s.title(icon, what), body
}

func barkPairs(names, values []string) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + " " + values[i]
	}
	return strings.Join(parts, " / ")
}

func barkSame(parts []string) bool {
	return !slices.ContainsFunc(parts[1:], func(part string) bool { return part != parts[0] })
}

func barkExpected(what string) string {
	if what[0] >= '0' && what[0] <= '9' {
		return "预计 " + what
	}
	return "预计" + what
}

// 不同 ID 同名时保留窗口 ID；不按账号显示名合并。
func barkWindowNames(items []Item) []string {
	names := make([]string, len(items))
	ids := make(map[string]string)
	for i, item := range items {
		name := barkWindow(item.Window)
		if name == "" {
			return nil
		}
		if id, seen := ids[name]; seen && id != item.Window {
			ids[name] = ""
		} else {
			ids[name] = item.Window
		}
		names[i] = name
	}
	for i, name := range names {
		if ids[name] == "" {
			names[i] = items[i].Window
		}
	}
	return names
}

var barkPeriod = regexp.MustCompile(`^window-([1-9][0-9]*[dhm])$`)

func barkWindow(id string) string {
	if kind := quota.Kind(quota.Window{ID: id}); kind != "" {
		return kind
	}
	if model, ok := strings.CutPrefix(providers.WindowLabel(id), "7 Day "); ok && id != quota.WindowFable {
		return model + " 7d"
	}
	if m := barkPeriod.FindStringSubmatch(id); m != nil {
		return m[1]
	}
	return providers.WindowKind(id)
}

func (s BarkSummary) quotaName(name string) string {
	if name == quota.KindSevenDay {
		return s.text("周额度", "weekly quota")
	}
	if model, ok := strings.CutSuffix(name, " 7d"); ok {
		return model + s.text(" 周额度", " weekly quota")
	}
	return name + s.text(" 额度", " quota")
}

func (s BarkSummary) count() string {
	a := s.Availability
	if a == nil || a.Total <= 0 || a.Available < 0 || a.Available > a.Total {
		return ""
	}
	if a.Unconfirmed {
		return fmt.Sprintf(s.text("已确认可用账号 %d/%d", "Confirmed available accounts: %d/%d"), a.Available, a.Total)
	}
	return fmt.Sprintf(s.text("当前可用账号 %d/%d", "Available accounts: %d/%d"), a.Available, a.Total)
}

func (s BarkSummary) pool(a *BarkAvailability) (string, string) {
	if a.AllDown && a.Back || a.Total <= 0 || a.Available < 0 || a.Available > a.Total || a.AllDown != (a.Available == 0) {
		return "", ""
	}
	var title, body string
	if a.AllDown {
		title = s.title("🔴", s.text("全部账号不可用", "All accounts unavailable"))
		if name, win := barkInline(a.Account), barkWindow(a.Window); name != "" && win != "" {
			quotaName := s.quotaName(win)
			body = name + s.text(" 的 "+quotaName+"已耗尽", ": "+quotaName+" exhausted")
			if !s.English && win == quota.KindSevenDay {
				body = name + " 的周额度已耗尽"
			}
		}
	} else {
		title = s.title("🟢", s.text("已有账号恢复可用", "Quota available again"))
		body = s.count()
		if a.Available == a.Total || len(a.Steps) == 0 && !a.Incomplete {
			return title, body
		}
	}
	var stages []barkStage
	previous := a.Available
	for _, step := range a.Steps {
		if step.Available <= previous || step.Available > a.Total || a.Incomplete && step.Available == a.Total {
			stages = nil
			break
		}
		previous = step.Available
		n := fmt.Sprint(previous)
		zh, en := "累计 "+n+" 个可用", n+" available"
		if previous == a.Total {
			zh, en = "全部恢复", "all back"
		} else if len(stages) == 0 && a.AllDown {
			zh, en = "恢复 "+n+" 个", n+" back"
		}
		stages = append(stages, barkStage{step.At, s.text(zh, en)})
	}
	return title, joinNonEmpty("\n", body, s.forecast(stages, a.Incomplete || previous < a.Total))
}

// 窗口按加权比例显示，不从比例反推账号数。ResetAt 只表示窗口本身的
// 重置时间，其他窗口仍可能耗尽，不能据此推断恢复时间。
func (s BarkSummary) windowForecast(item Item) string {
	r := item.Recovery
	if r == nil {
		return T(s.text(LangZH, LangEN), "forecast_unknown")
	}
	var stages []barkStage
	previous := 0.0
	for _, step := range r.Steps {
		p := step.RemainingPercent
		if !(p > 0 && p >= previous && p <= 100) || r.Incomplete && p == 100 {
			break
		}
		at, err := time.Parse(time.RFC3339, step.At)
		if err != nil {
			break
		}
		previous = p
		pct := forecastPercent(p)
		what := s.text("恢复至 "+pct, pct+" back")
		if item.Scope == config.ScopeAccount && p == 100 {
			what = s.text("恢复", "")
		}
		stages = append(stages, barkStage{at, what})
	}
	return s.forecast(stages, r.Incomplete || previous < 100)
}

type barkStage struct {
	at   time.Time
	what string
}

func (s BarkSummary) forecast(stages []barkStage, incomplete bool) string {
	unknown := T(s.text(LangZH, LangEN), "forecast_unknown")
	if len(stages) == 0 {
		return unknown
	}
	var parts []string
	last := s.Now
	for i, step := range stages {
		if !step.at.After(last) || step.at.Year() > 9999 {
			return unknown
		}
		last = step.at
		if len(stages) > 3 && i > 0 && i < len(stages)-1 {
			if i == 1 {
				parts = append(parts, fmt.Sprintf(s.text("另有 %d 阶段", "%d more steps"), len(stages)-2))
			}
			continue
		}
		when := s.when(step.at)
		if i > 0 && step.at.In(s.Location).Format(time.DateOnly) == stages[i-1].at.In(s.Location).Format(time.DateOnly) && len(stages) <= 3 {
			_, when, _ = strings.Cut(when, " ")
		}
		parts = append(parts, s.text(when+" "+step.what, joinNonEmpty(" ", step.what, when)))
	}
	if incomplete {
		parts = append(parts, s.text("其余时间未知", "rest unknown"))
	}
	line := strings.Join(parts, s.text("，", ", "))
	line = s.text(barkExpected(line), "Expected recovery: "+line)
	if len(stages) == 1 && !incomplete && !s.Now.IsZero() && len(s.Items) <= 1 {
		wait := s.wait(last)
		line += s.text("（"+wait+"）", " ("+wait+")")
	}
	return line
}

func (s BarkSummary) wait(at time.Time) string {
	d := at.Sub(s.Now)
	if d < time.Minute {
		return s.text("不到 1 分钟后", "in <1m")
	}
	return waitText(d, s.text(LangZH, LangEN))
}

func (s BarkSummary) reset(item Item, total bool) string {
	at, err := time.Parse(time.RFC3339, item.ResetAt)
	if err != nil || !at.After(s.Now) {
		return s.text("重置时间未知", "Reset time unknown")
	}
	when := s.when(at)
	if total {
		return s.text("下个账号重置："+when, "Next account reset: "+when)
	}
	return s.text(when+" 重置", "Resets "+when)
}

func (s BarkSummary) when(at time.Time) string {
	t := at.In(s.Location)
	day := t.Format("01/02")
	switch {
	case s.Now.IsZero():
	case t.Format(time.DateOnly) == s.Now.Format(time.DateOnly):
		day = s.text("今天", "today")
	case t.Format(time.DateOnly) == time.Date(s.Now.Year(), s.Now.Month(), s.Now.Day()+1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly):
		day = s.text("明天", "tomorrow")
	case t.Year() != s.Now.Year():
		day = t.Format("2006/01/02")
	}
	clock := t.Format("15:04")
	if t.Second() != 0 {
		clock = t.Format("15:04:05")
	}
	// 夏令时回拨前后会出现两个相同的当地时刻，标出偏移量。
	start, end := t.ZoneBounds()
	_, offset := t.Zone()
	_, before := start.Add(-time.Second).In(s.Location).Zone()
	_, after := end.In(s.Location).Zone()
	if !start.IsZero() && t.Sub(start) < time.Duration(before-offset)*time.Second || !end.IsZero() && end.Sub(t) <= time.Duration(offset-after)*time.Second {
		clock += t.Format(" -07:00")
	}
	return day + " " + clock
}
