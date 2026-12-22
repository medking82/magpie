package gateway

// Careful caps (provider.Provider.CapCareful, plugins#349): a capped
// account's usage is read again before a request goes to it near its cap,
// and while its usage can't be told it is held, as one at its cap is:
// unknown is not spent. Off, the default, routing goes by the last
// reading, read again each minute in the background.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// What careful means, as the thread pins no figures: an account within
// carefulNear points of a cap is read again when its reading is older than
// carefulFresh, any capped account when older than carefulOld, and a
// request waits at most carefulWait for the reading.
const (
	carefulNear  = 5.0
	carefulFresh = 15 * time.Second
	carefulOld   = 5 * time.Minute
	carefulWait  = 10 * time.Second
	// carefulRetry: an account whose reading failed is asked again at
	// most this often, held meanwhile, so a vendor's usage endpoint that
	// is down isn't asked at every request
	carefulRetry = 15 * time.Second
)

// usageRead and readUsageNow are provider's, stood in for by tests.
var (
	usageRead    = provider.UsageRead
	readUsageNow = provider.ReadUsageNow
)

// carefulDoubt says why the account of a careful provider, capped by caps,
// can't be sent model at now on what is known of its usage: never read
// well, its last read failed, its reading older than carefulOld, or older
// than carefulFresh within carefulNear points of a cap; "" when it can.
func carefulDoubt(a *provider.Account, al provider.Allowance, known bool, model string, caps provider.WindowCaps, now time.Time) string {
	at, failed, ok := usageRead(a.UsageAgent(), a.User)
	age := now.Sub(at)
	switch {
	case !ok:
		return "its usage hasn't been read yet"
	case failed:
		return "its usage couldn't be read"
	case at.IsZero() || !known:
		return "its usage hasn't been read yet"
	case age > carefulOld:
		return fmt.Sprintf("its usage was last read %s ago", age.Round(time.Second))
	case age > carefulFresh && al.NearCap(model, caps, carefulNear, now):
		return fmt.Sprintf("it is near its cap and its usage was last read %s ago", age.Round(time.Second))
	}
	return ""
}

// carefulTried: when each account's usage was last read again for a
// careful provider, by agent/user (carefulRetry), and the reads still on
// their way, each closed when it is back: a request that finds one waits
// for it rather than be refused on the reading it replaces. Nothing that
// can block runs under it, as a read that is back needs it.
var carefulTried struct {
	sync.Mutex
	at   map[string]time.Time
	busy map[string]chan struct{}
}

// readCareful reads again, before a request is planned, the usage of each
// capped account of the careful providers among ps (with the model each
// is asked for) that carefulDoubt would hold, and waits for it at most
// carefulWait: a reading back in time lets the plan send to it. Requests
// arriving together share one read, which goes on when the one that
// started it is gone, as the others still wait for it.
func readCareful(ctx context.Context, ps []provider.Provider, models []string) {
	type doubt struct{ agent, user, key string }
	var doubts []doubt
	now := time.Now()
	for i, p := range ps {
		if !p.CapCareful || p.Account == nil {
			continue
		}
		for _, acct := range append([]provider.Provider{p}, p.AlsoOn()...) {
			a := acct.Account
			if a == nil {
				continue
			}
			caps := provider.HoldCaps(p, a.Agent, a.User)
			if !caps.Holds() {
				continue
			}
			al, known := allowances(a.UsageAgent())[a.User]
			if carefulDoubt(a, al, known, acct.OwnModelID(models[i]), caps, now) == "" {
				continue
			}
			doubts = append(doubts, doubt{a.UsageAgent(), a.User, a.UsageAgent() + "/" + strings.ToLower(a.User)})
		}
	}
	if len(doubts) == 0 {
		return
	}
	users := map[string][]string{} // usage agent → accounts
	keys := map[string][]string{}  // usage agent → their keys in busy
	var wait []chan struct{}
	carefulTried.Lock()
	if carefulTried.at == nil {
		carefulTried.at = map[string]time.Time{}
	}
	if carefulTried.busy == nil {
		carefulTried.busy = map[string]chan struct{}{}
	}
	now = time.Now()
	for _, d := range doubts {
		if back := carefulTried.busy[d.key]; back != nil {
			wait = append(wait, back)
			continue
		}
		if now.Sub(carefulTried.at[d.key]) < carefulRetry {
			continue
		}
		carefulTried.at[d.key] = now
		back := make(chan struct{})
		carefulTried.busy[d.key] = back
		wait = append(wait, back)
		users[d.agent] = append(users[d.agent], d.user)
		keys[d.agent] = append(keys[d.agent], d.key)
	}
	carefulTried.Unlock()
	reading := context.WithoutCancel(ctx) // the read outlives the request that began it
	for agent, us := range users {
		go func() {
			ctx, cancel := context.WithTimeout(reading, carefulWait)
			defer cancel()
			defer func() {
				carefulTried.Lock()
				defer carefulTried.Unlock()
				for _, key := range keys[agent] {
					close(carefulTried.busy[key])
					delete(carefulTried.busy, key)
				}
			}()
			readUsageNow(ctx, agent, us...)
		}()
	}
	if len(wait) == 0 {
		return
	}
	waiting, cancel := context.WithTimeout(ctx, carefulWait)
	defer cancel()
	for _, back := range wait {
		select {
		case <-back:
		case <-waiting.Done():
			return
		}
	}
}

// carefulOf is the providers a request for model on p may go to, with the
// model each is asked: p, then its fallbacks, as plan takes them; a
// group's members.
func carefulOf(p provider.Provider, model string, ms []provider.Member) ([]provider.Provider, []string) {
	var ps []provider.Provider
	var models []string
	if ms != nil {
		for _, m := range ms {
			ps, models = append(ps, m.Provider), append(models, m.Model)
		}
		return ps, models
	}
	ps, models = append(ps, p), append(models, model)
	for _, m := range provider.FallbackModels(p) {
		ps, models = append(ps, m.Provider), append(models, m.Model)
	}
	return ps, models
}

// anyCareful says whether any of ps is careful, so a request to none of
// them reads nothing more.
func anyCareful(ps []provider.Provider) bool {
	for _, p := range ps {
		if p.CapCareful {
			return true
		}
	}
	return false
}

// capShare is the cap caps hold an account at, for saying so: its own,
// else the lowest a window of it has, else 100 (credits not spent).
func capShare(caps provider.WindowCaps) float64 {
	if caps.All >= provider.MinCap && caps.All <= provider.MaxCap {
		return caps.All
	}
	share := 100.0
	for id := range caps.Windows {
		if v := caps.Window(id); v >= provider.MinCap && v < share {
			share = v
		}
	}
	return share
}
