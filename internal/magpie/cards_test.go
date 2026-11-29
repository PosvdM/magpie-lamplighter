package magpie

import (
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// claudeCardJSON is a card of the Claude account that converts.
const claudeCardJSON = `{"provider":"claude","kind":"subscription","user":"b@example.com","readAt":"2026-11-21T07:58:00Z","windows":` + usableWindows + `}`

// agyCardJSON is a card an older Magpie gives an agy-cli account. Magpie
// reads no usage of it now, and Lamplighter reads no such card.
const agyCardJSON = `{"provider":"agy-cli","kind":"subscription","user":"c@example.com","readAt":"2026-11-21T07:58:00Z","windows":[
 {"name":"Gemini · 5 hours","used":10,"resetsAt":"2026-11-21T10:00:00Z","pool":"Gemini"}]}`

// Each card of the kept quota is decoded on its own: a card whose used
// is text is logged once and left out, and the other cards are returned.
// The card of an agy-cli account is neither returned nor logged.
func TestKeptQuotasSkipsACardThatDoesNotDecode(t *testing.T) {
	cards := `{"data":[
 {"provider":"codex","kind":"subscription","user":"a@example.com · Team","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"5 hours","used":"ten","resetsAt":"2026-11-21T10:00:00Z"}]},
 ` + claudeCardJSON + `,
 ` + agyCardJSON + `,
 "no card"]}`
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts": accountsOnJSON,
		"GET /v1/magpie/quotas":   cards,
	})
	var logged strings.Builder
	h.Logger = log.New(&logged, "", 0)
	for range 2 {
		got, err := h.KeptQuotas(context.Background())
		if err != nil || len(got) != 1 || got[0].Pin != "claude/0f0e0d0c0b0a0908" {
			t.Fatalf("kept %+v, %v", got, err)
		}
	}
	text := logged.String()
	if strings.Count(text, "\n") != 2 || !strings.Contains(text, "codex/1a2b3c4d5e6f7a8b") || !strings.Contains(text, "card 4") || strings.Contains(text, "agy-cli") {
		t.Fatalf("log:\n%s", text)
	}
}

// A card of another account that does not decode, in the kept quota read
// before the refresh or in the refresh's answer, does not fail the
// refresh.
func TestRefreshKeptSkipsAnotherAccountsBadCard(t *testing.T) {
	bad := `{"provider":"codex","kind":"subscription","user":"a@example.com · Team","readAt":7,"windows":[]}`
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          `{"data":[` + bad + `,` + strings.Replace(claudeCardJSON, "07:58:00", "07:00:00", 1) + `]}`,
		"POST /v1/magpie/quotas/refresh": `{"data":[` + bad + `,` + claudeCardJSON + `]}`,
	})
	h.Logger = log.New(&strings.Builder{}, "", 0)
	k, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
	if err != nil || !found || !k.ReadAt.Equal(time.Date(2026, 11, 21, 7, 58, 0, 0, time.UTC)) {
		t.Fatalf("refresh: %+v, %v, %v", k, found, err)
	}
}

// The account's own card that does not decode is a format error of the
// refresh, when the kept quota read again has no newer card of it.
func TestRefreshKeptOwnCardThatDoesNotDecode(t *testing.T) {
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          `{"data":[]}`,
		"POST /v1/magpie/quotas/refresh": `{"data":[{"provider":"claude","kind":"subscription","user":"b@example.com","readAt":"soon","windows":[]}]}`,
	})
	h.Logger = log.New(&strings.Builder{}, "", 0)
	if _, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908"); found || !errors.Is(err, host.ErrFormat) {
		t.Fatalf("found=%v err=%v", found, err)
	}
}
