package provider

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/plugin"
)

func agyRouteFixture(now time.Time) SubscriptionQuota {
	reset := now.Add(time.Hour)
	return SubscriptionQuota{Provider: PluginID(agyCLIID), User: "personal@fake", ReadAt: &now, agyObservedAt: &now, agyObservedBuild: "fixture",
		Windows: []QuotaWindow{
			{Name: "5 hours", Pool: "Gemini", Aside: true, Used: 30, ResetsAt: &reset},
			{Name: "7 days", Pool: "Gemini", Aside: true, Used: 40, ResetsAt: &reset},
			{Name: "7 days", Pool: "Claude & GPT", Aside: true, Used: 90, ResetsAt: &reset},
		}}
}

func TestAgyRouteCardCompleteness(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		change func(*SubscriptionQuota)
	}{
		{"wrong account", func(q *SubscriptionQuota) { q.User = "other@fake" }},
		{"missing weekly", func(q *SubscriptionQuota) { q.Windows = q.Windows[:1] }},
		{"duplicate", func(q *SubscriptionQuota) { q.Windows = append(q.Windows, q.Windows[0]) }},
		{"not read", func(q *SubscriptionQuota) { q.Windows[0].noShare = true }},
		{"nan", func(q *SubscriptionQuota) { q.Windows[0].Used = math.NaN() }},
		{"out of range", func(q *SubscriptionQuota) { q.Windows[0].Used = -1 }},
		{"missing reset", func(q *SubscriptionQuota) { q.Windows[0].ResetsAt = nil }},
		{"elapsed reset", func(q *SubscriptionQuota) { q.Windows[0].ResetsAt = &now }},
		{"old", func(q *SubscriptionQuota) { at := now.Add(-6 * time.Minute); q.ReadAt = &at }},
		{"future", func(q *SubscriptionQuota) { at := now.Add(time.Minute); q.ReadAt = &at }},
		{"error", func(q *SubscriptionQuota) { q.Error = "failed" }},
		{"fallback", func(q *SubscriptionQuota) { q.ReadError = "failed" }},
		{"deferred", func(q *SubscriptionQuota) { q.ReadDeferred = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := agyRouteFixture(now)
			tc.change(&q)
			if _, _, err := agyGeminiCardAllowance(q, "personal@fake", now); err == nil {
				t.Fatal("untrusted card accepted")
			}
		})
	}
	q := agyRouteFixture(now)
	al, at, err := agyGeminiCardAllowance(q, q.User, now)
	if err != nil || !at.Equal(now) || len(al) != 2 {
		t.Fatalf("healthy card: %v %v", al, err)
	}
	if h := al.CapHeld("gemini-4-hydrogen", WindowCaps{All: 60}, now); h != nil {
		t.Fatal("healthy account held")
	}
	if h := al.CapHeld("gemini-4-hydrogen", WindowCaps{All: 40}, now); h == nil || h.Cap != 40 {
		t.Fatal("changed cap or equality ignored")
	}
}

// Exercise the actual plugin host, personal-card refresh and route view.
func TestAgyRouteCardFromRefresh(t *testing.T) {
	ctx, on, other, reads := agyAskedWorld(t)
	old := agyRouteIdentityMatches
	agyRouteIdentityMatches = func(_ plugin.Provider, user string) bool { return user == on }
	t.Cleanup(func() { agyRouteIdentityMatches = old; agyFakeReply.Store((func(http.ResponseWriter))(nil)) })
	reply := func(account string, stale bool) {
		agyFakeReply.Store(func(w http.ResponseWriter) {
			now := time.Now()
			fmt.Fprintf(w, `{"observedAt":%q,"observedAccount":%q,"stale":%t,"windows":[{"name":"5 hours","pool":"Gemini","aside":true,"used":30,"resetsAt":%q},{"name":"7 days","pool":"Gemini","aside":true,"used":40,"resetsAt":%q}]}`,
				now.UTC().Format(time.RFC3339Nano), agyAccountDigest(account), stale, now.Add(time.Hour).UTC().Format(time.RFC3339), now.Add(time.Hour).UTC().Format(time.RFC3339))
		})
	}
	card := PluginID(agyCLIID)
	reply(on, false)
	RefreshUsage(ctx, card, on)
	if al, _, err := AgyGeminiCardAllowance(on, time.Now()); err != nil || len(al) != 2 || al[0].Used != 30 || al[1].Used != 40 {
		t.Fatalf("actual refresh not reusable: %v %v", al, err)
	}
	if _, _, err := AgyGeminiCardAllowance(other, time.Now()); err == nil {
		t.Fatal("other account used the personal card")
	}
	if len(reads()) != 1 {
		t.Fatal("routing reread the vendor")
	}
	for _, tc := range []struct {
		account string
		stale   bool
	}{{other, false}, {on, true}} {
		reply(tc.account, tc.stale)
		RefreshUsage(ctx, card, on)
		if _, _, err := AgyGeminiCardAllowance(on, time.Now()); err == nil {
			t.Fatal("wrong or stale report reused")
		}
	}
	agyFakeReply.Store(func(w http.ResponseWriter) { fmt.Fprint(w, `{"error":"agy is still reading"}`) })
	RefreshUsage(ctx, card, on)
	if _, _, err := AgyGeminiCardAllowance(on, time.Now()); err == nil {
		t.Fatal("failed refresh reused")
	}
	// Each partial protocol must also invalidate a previously healthy card.
	for _, missing := range []string{"observedAt", "observedAccount", "stale"} {
		reply(on, false)
		RefreshUsage(ctx, card, on)
		if _, _, err := AgyGeminiCardAllowance(on, time.Now()); err != nil {
			t.Fatal(err)
		}
		agyFakeReply.Store(func(w http.ResponseWriter) {
			now := time.Now()
			r := map[string]any{"observedAt": now.UTC(), "observedAccount": agyAccountDigest(on), "stale": false,
				"windows": []map[string]any{{"name": "5 hours", "pool": "Gemini", "aside": true, "used": 20, "resetsAt": now.Add(time.Hour)}, {"name": "7 days", "pool": "Gemini", "aside": true, "used": 20, "resetsAt": now.Add(time.Hour)}}}
			delete(r, missing)
			json.NewEncoder(w).Encode(r)
		})
		RefreshUsage(ctx, card, on)
		if _, _, err := AgyGeminiCardAllowance(on, time.Now()); err == nil {
			t.Fatalf("card survived missing %s", missing)
		}
	}
	reply(on, false)
	RefreshUsage(ctx, card, on)
	if _, _, err := AgyGeminiCardAllowance(on, time.Now()); err != nil {
		t.Fatal(err)
	}
	pp, ok := agyCLIPlugin()
	if !ok {
		t.Fatal("missing fixture plugin")
	}
	if err := os.WriteFile(plugin.Target(pp.Spec), []byte("export default {}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AgyGeminiCardAllowance(on, time.Now()); err == nil {
		t.Fatal("updated plugin reused healthy card before refresh")
	}
	if len(reads()) != 11 {
		t.Fatalf("got %d reads, want 11 actual card reads", len(reads()))
	}
}

func TestAgyRouteCardInvalidatedOnRead(t *testing.T) {
	claudeHome(t)
	q := agyRouteFixture(time.Now())
	finish, err := beginAgyRouteCard(q.User)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockAgyRouteCard(q.User); err == nil {
		t.Fatal("concurrent card read accepted")
	}
	finish(q)
	if _, err := os.Stat(agyRouteCardPath(q.User)); err != nil {
		t.Fatal(err)
	}
	finish, err = beginAgyRouteCard(q.User)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(agyRouteCardPath(q.User)); !os.IsNotExist(err) {
		t.Fatal("old card survived next attempt")
	}
	q.agyObservedAt = nil // old plugin or stale fallback
	finish(q)
	if _, err := os.Stat(agyRouteCardPath(q.User)); !os.IsNotExist(err) {
		t.Fatal("unverified card published")
	}
}
