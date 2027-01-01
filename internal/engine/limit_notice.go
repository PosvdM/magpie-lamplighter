package engine

import (
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
)

// AddLimitNotices fills LimitNotices in s, a status the page is about to
// get: for the agy-cli accounts whose quota agy's usage command refuses
// (keptRefused) and that have no credential problem, each group without
// windows gets the refusals Magpie keeps of its models. Another failed
// reading gets none: it may mean that the account is signed out, disabled
// or to be verified.
//
// The notices are in s alone. The engine keeps none, so they reach no
// window, history, total, forecast, ignition or notification, and MCP,
// which calls Status, never has them. The file behind them is read on
// every call, outside mu, and only while such a group exists.
func (e *Engine) AddLimitNotices(s *Status) {
	reader, ok := e.host.(host.LimitNoticeReader)
	if !ok || len(s.refused) == 0 {
		return
	}
	var accounts []host.Account
	for _, a := range s.Accounts {
		account, refused := s.refused[a.AuthIndex]
		if !refused {
			continue
		}
		for _, g := range a.Groups {
			if len(g.Windows) == 0 {
				accounts = append(accounts, account)
				break
			}
		}
	}
	if len(accounts) == 0 {
		return
	}
	notices, err := reader.AgyLimitNotices(accounts, e.now())
	if err != nil {
		e.logf("debug", "读取 Magpie 限额记录失败：%v", err)
		return
	}
	for i := range s.Accounts {
		a := &s.Accounts[i]
		p := providers.Lookup(a.Provider)
		if p == nil || p.Ignition == nil || p.Ignition.InGroup == nil {
			continue
		}
		for j := range a.Groups {
			g := &a.Groups[j]
			if len(g.Windows) > 0 {
				continue
			}
			for _, n := range notices[a.AuthIndex] {
				if p.Ignition.InGroup(g.SourceLabel, n.Model) {
					g.LimitNotices = append(g.LimitNotices, n)
				}
			}
		}
	}
}
