package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

func TestAgyCardThroughGroup(t *testing.T) {
	t.Setenv("FAKE_AGY_CARD_TEST", "1")
	var calls atomic.Int32
	pid := besideFake(t, "agy-cli", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sse(`data: {"choices":[{"delta":{"content":"fixture"}}]}`, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`, `data: [DONE]`))
	}))
	p, err := provider.Find(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.SetWindowCaps(pid, p.Account.User, []string{"Gemini · 5 hours", "Gemini · 7 days"}, 60); err != nil {
		t.Fatal(err)
	}
	if err := provider.SetCapCareful(pid, true); err != nil {
		t.Fatal(err)
	}
	group := provider.Group{ID: "hestia", Name: "Hestia", Members: []string{pid + "/gemini-4-hydrogen"}}
	if err := provider.SaveGroup(group); err != nil {
		t.Fatal(err)
	}
	old := agyGeminiCardAllowance
	t.Cleanup(func() { agyGeminiCardAllowance = old })
	var five, week = 1.437688, 0.502133
	invalid := true
	agyGeminiCardAllowance = func(user string, now time.Time) (provider.Allowance, time.Time, error) {
		if invalid || user != p.Account.User {
			return nil, time.Time{}, fmt.Errorf("untrusted card")
		}
		return provider.Allowance{{Name: "Gemini · 5 hours", Used: five, Resets: now.Add(time.Hour)}, {Name: "Gemini · 7 days", Used: week, Resets: now.Add(time.Hour)}}, now, nil
	}
	if plan := PlanGroup(group); len(plan.Rows) != 0 || len(plan.Out) != 1 || plan.Out[0].Unread == "" {
		t.Fatalf("unread account eligible: %+v", plan)
	}
	invalid = false
	if plan := PlanGroup(group); len(plan.Rows) != 1 || len(plan.Out) != 0 {
		t.Fatalf("fresh below-cap account ineligible: %+v", plan)
	}
	if calls.Load() != 0 {
		t.Fatal("dry plan sent a request")
	}
	s := New()
	ask := func() (int, string) {
		return postAs(t, s, "", `{"model":"group/hestia","messages":[{"role":"user","content":"hi"}]}`)
	}
	if code, body := ask(); code != 200 || !strings.Contains(body, "fixture") || calls.Load() != 1 {
		t.Fatalf("healthy request: %d %s; calls %d", code, body, calls.Load())
	}
	for _, tc := range []struct {
		five, week float64
		invalid    bool
	}{{60, 30, false}, {0, 94.434815, false}, {20, 30, true}} {
		five, week, invalid = tc.five, tc.week, tc.invalid
		plan := PlanGroup(group)
		if len(plan.Rows) != 0 || len(plan.Out) != 1 || plan.Out[0].Capped != 60 || (plan.Out[0].Unread != "") != invalid {
			t.Fatalf("wrong dry plan at 5h %.2f%%, week %.2f%%, unread %t: %+v", five, week, invalid, plan)
		}
		if code, body := ask(); code != 429 || calls.Load() != 1 {
			t.Fatalf("bad card: %d %s; calls %d", code, body, calls.Load())
		}
	}
}

func TestAgyCardNativeCap(t *testing.T) {
	p := provider.PluginForTest("agy-cli", "agy-cli")
	p.CapCareful = true
	p.AccountWindowCaps = map[string]map[string]int{p.Account.User: {"gemini · 5 hours": 60, "gemini · 7 days": 60}}
	old := agyGeminiCardAllowance
	t.Cleanup(func() { agyGeminiCardAllowance = old })
	now := time.Now()
	var five, week float64 = 30, 40
	at := now
	var failed bool
	agyGeminiCardAllowance = func(user string, _ time.Time) (provider.Allowance, time.Time, error) {
		if user != p.Account.User || failed {
			return nil, time.Time{}, fmt.Errorf("no trusted card")
		}
		return provider.Allowance{
			{Name: "Gemini · 5 hours", Used: five, Resets: now.Add(time.Hour)},
			{Name: "Gemini · 7 days", Used: week, Resets: now.Add(time.Hour)},
		}, at, nil
	}
	for _, model := range []string{"gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-neon"} {
		if h := capHeld(p, p, model, now); h != nil {
			t.Fatalf("healthy %s held: %+v", model, h)
		}
		week = 60
		if h := capHeld(p, p, model, now); h == nil || h.cap != 60 {
			t.Fatal("weekly equality did not hold")
		}
		week, five = 40, 60
		if h := capHeld(p, p, model, now); h == nil || h.cap != 60 {
			t.Fatal("five hour equality did not hold")
		}
		five = 30
	}
	p.AccountWindowCaps[p.Account.User]["gemini · 7 days"] = 40
	if h := capHeld(p, p, "gemini-4-hydrogen", now); h == nil || h.cap != 40 {
		t.Fatal("updated setting ignored")
	}
	p.AccountWindowCaps[p.Account.User]["gemini · 7 days"] = 60
	failed = true
	if h := capHeld(p, p, "gemini-4-hydrogen", now); h == nil || h.unread == "" {
		t.Fatal("bad card permitted")
	}
	failed = false
	at = now.Add(-6 * time.Minute)
	if h := capHeld(p, p, "gemini-4-hydrogen", now); h == nil || h.unread == "" {
		t.Fatal("stale card permitted")
	}
	at = now
	p.AccountWindowCaps[p.Account.User] = nil
	if h := capHeld(p, p, "gemini-4-hydrogen", now); h == nil || h.unread == "" {
		t.Fatal("uncapped alternate account permitted")
	}
}
