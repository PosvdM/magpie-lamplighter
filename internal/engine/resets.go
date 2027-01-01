package engine

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/notify"
)

var ErrResetSource = errors.New("未知的重置来源")

// 各站点按出口 IP 限制为每小时 60 次。页面合用 36 次，给后台转发和其他客户端留出余量。
const resetPageBudget = 36

type resetPages struct {
	source   notify.ResetSource
	gate     chan struct{}
	pages    map[int]cachedResetPage
	attempts []time.Time
	retryAt  time.Time
	previews previewIndex
}

type cachedResetPage struct {
	page    notify.ResetPage
	expires time.Time
}

func newResetPages(source notify.ResetSource) *resetPages {
	return &resetPages{source: source, gate: make(chan struct{}, 1), pages: make(map[int]cachedResetPage)}
}

// ResetPage 在请求中读取，不占用点火和通知的后台循环。来自不同设备的请求
// 按站点串行，再查缓存，避免重复请求；另一个站点可以同时读。
func (e *Engine) ResetPage(ctx context.Context, source string, page int) (notify.ResetPage, error) {
	site := e.resetPages[source]
	if site == nil {
		return notify.ResetPage{}, ErrResetSource
	}
	select {
	case site.gate <- struct{}{}:
		defer func() { <-site.gate }()
	case <-ctx.Done():
		return notify.ResetPage{}, ctx.Err()
	case <-e.stopCh:
		return notify.ResetPage{}, ErrStopped
	}
	select {
	case <-ctx.Done():
		return notify.ResetPage{}, ctx.Err()
	case <-e.stopCh:
		return notify.ResetPage{}, ErrStopped
	default:
	}
	now := e.now()
	if hit, ok := site.pages[page]; ok && now.Before(hit.expires) {
		hit.page.FreshFor = max(1, int(hit.expires.Sub(now)/time.Second))
		return hit.page, nil
	}
	for len(site.attempts) > 0 && !now.Before(site.attempts[0].Add(time.Hour)) {
		site.attempts = site.attempts[1:]
	}
	if now.Before(site.retryAt) || len(site.attempts) >= resetPageBudget {
		return notify.ResetPage{}, errors.New("重置记录查询受限")
	}
	ctx, cancel := context.WithTimeout(ctx, e.config().RequestTimeout())
	defer cancel()
	go func() {
		select {
		case <-e.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	site.attempts = append(site.attempts, now)
	data, wait, err := notify.FetchResetPage(ctx, site.source, page, http.DefaultClient, "magpie-lamplighter/"+e.version)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			site.retryAt = e.now().Add(max(wait, 30*time.Second))
		}
		return notify.ResetPage{}, err
	}
	// 预告查询失败不丢掉已经读到的完成记录。只有主查询成功才补预告。
	// 待重置排期可能一直置顶。比较整页的关联字段，忽略缓存中补出的预告时间。
	if page == 1 && !slices.EqualFunc(site.pages[1].page.Items, data.Items, func(a, b notify.ResetItem) bool {
		return a.RecordID == b.RecordID && a.Version == b.Version && a.State == b.State && slices.Equal(a.Related, b.Related)
	}) {
		site.previews = previewIndex{}
	}
	site.fillPreviews(ctx, &data, e.now, "magpie-lamplighter/"+e.version)
	if errors.Is(ctx.Err(), context.Canceled) {
		return notify.ResetPage{}, ctx.Err()
	}
	// 上游按页码分页。首屏变化时，后面的记录可能已经移动到另一页。
	if page == 1 && !reflect.DeepEqual(site.pages[1].page, data) {
		clear(site.pages)
	}
	for n, hit := range site.pages {
		if n != 1 && !now.Before(hit.expires) {
			delete(site.pages, n)
		}
	}
	const lifetime = 5 * time.Minute
	site.pages[page] = cachedResetPage{page: data, expires: e.now().Add(lifetime)}
	data.FreshFor = int(lifetime / time.Second)
	return data, nil
}

// 排期和完成记录的页码不对应。按需向后读排期，同一站点的历史页共用索引。
type previewIndex struct {
	byID    map[string]notify.ResetItem
	next    int
	expires time.Time
}

func (s *resetPages) fillPreviews(ctx context.Context, page *notify.ResetPage, now func() time.Time, agent string) {
	index := &s.previews
	if !now().Before(index.expires) {
		*index = previewIndex{byID: map[string]notify.ResetItem{}, next: 1, expires: now().Add(30 * time.Minute)}
	}
	// 每小时至少给主查询留出 12 次。补查有单独的短超时，不能拖住整个表格。
	budget := 4 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-250*time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		missing := false
		for i := range page.Items {
			item := &page.Items[i]
			if item.State != "completed" || len(item.Related) == 0 || !item.Preview.IsZero() {
				continue
			}
			for _, id := range item.Related {
				// 只用双向关联的预告时间，不拿排期的窗口或确认帖时间当实际重置时间。
				if p, ok := index.byID[id]; ok && p.CompletionID == item.RecordID && p.Preview.After(item.Preview) {
					item.Preview = p.Preview
				}
			}
			missing = missing || item.Preview.IsZero()
		}
		if !missing || index.next == 0 || len(s.attempts) >= resetPageBudget-12 || ctx.Err() != nil {
			return
		}
		s.attempts = append(s.attempts, now())
		data, wait, err := notify.FetchResetSchedules(ctx, s.source, index.next, http.DefaultClient, agent)
		if err != nil {
			// 补查用完自己的时间不代表站点故障，不能挡住主列表翻页。
			if wait > 0 || ctx.Err() == nil {
				s.retryAt = now().Add(max(wait, 30*time.Second))
			}
			return
		}
		for _, p := range data.Items {
			if p.CompletionID != "" && p.Version >= index.byID[p.RecordID].Version {
				index.byID[p.RecordID] = p
			}
		}
		index.next++
		if !data.More {
			index.next = 0
		}
	}
}
