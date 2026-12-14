package provider

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/filelock"
	"github.com/yetone/magpie/internal/plugin"
)

// The route view is written only by an actual personal-card read, not by
// routing or keepLast's display fallback. Separate files avoid overwriting
// another account's reading when the CLI and gateway run in parallel.
func agyAccountDigest(user string) string {
	sum := sha256.Sum256([]byte(accountKey(user)))
	return fmt.Sprintf("%x", sum[:16]) // same as native agy-cli's whoOf
}

func agyRouteCardPath(user string) string {
	return filepath.Join(filepath.Dir(Path()), "agy-route-cards", fmt.Sprintf("%x.json", sha256.Sum256([]byte(accountKey(user)))))
}

func lockAgyRouteCard(user string) (*os.File, error) {
	path := agyRouteCardPath(user)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok, err := filelock.TryLock(f)
	if err != nil || !ok {
		f.Close()
		return nil, fmt.Errorf("AGY personal card read in progress or unavailable")
	}
	return f, nil
}

type agyDiskCard struct {
	Build string
	Quota SubscriptionQuota
}

// Match the host's digest at module import, including same-version reinstalls.
func agyInstalledBuild(target string) string {
	info, err := os.Stat(target)
	if err != nil {
		return ""
	}
	files := []string{target}
	if info.IsDir() {
		entries, err := os.ReadDir(target)
		if err != nil {
			return ""
		}
		files = nil
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				return ""
			}
			files = append(files, filepath.Join(target, entry.Name()))
		}
	}
	h := sha256.New()
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return ""
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(h, "%s%c", filepath.Base(file), 0)
		h.Write(sum[:])
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// beginAgyRouteCard invalidates an older reading before attempting a new
// one. If the attempt fails, is partial, or times out, no route view is
// published. The UI remains free to show its last good reading.
func beginAgyRouteCard(user string) (func(SubscriptionQuota), error) {
	f, err := lockAgyRouteCard(user)
	if err != nil {
		return nil, err
	}
	path := agyRouteCardPath(user)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		f.Close()
		return nil, err
	}
	return func(q SubscriptionQuota) {
		defer f.Close()
		if q.agyObservedBuild == "" || q.agyObservedAt == nil || q.ReadAt == nil || !q.ReadAt.Equal(*q.agyObservedAt) {
			return
		}
		if _, _, err := agyGeminiCardAllowance(q, user, time.Now()); err != nil {
			return
		}
		if b, err := json.Marshal(agyDiskCard{q.agyObservedBuild, q}); err == nil {
			_ = writeFileAtomic(path, b)
		}
	}, nil
}

// Verify the selected plugin account's current local sign-in, including
// accounts with their own home. Never use a display label as identity.
var agyRouteIdentityMatches = func(pp plugin.Provider, user string) bool {
	auths, err := plugin.AuthEntries()
	if err != nil {
		return false
	}
	for _, l := range pluginLogins(pp) {
		if !strings.EqualFold(l.User, user) {
			continue
		}
		raw, ok := auths[l.acct.Key]
		if !ok {
			return false
		}
		email, homeID := agyAuthOf(raw)
		if !strings.EqualFold(email, user) {
			return false
		}
		var kr agyKeyring
		if homeID != "" {
			home := agyAccountHome(homeID)
			if home == "" {
				return false
			}
			kr = agyFileStore{path: agyTokenFile(home)}
		} else {
			kr, err = agyKeyringHere()
			if err != nil {
				return false
			}
		}
		value, err := kr.Read()
		if err != nil {
			return false
		}
		s, err := agyParse(value)
		return err == nil && strings.EqualFold(s.Email, user)
	}
	return false
}

// AgyGeminiCardAllowance reads the snapshot of the same successful card
// read used by Usage. No vendor request is made here. Only the account
// agy is currently on is eligible; unknown sign-in or a saved account
// without a current verified identity is not a substitute.
func AgyGeminiCardAllowance(user string, now time.Time) (Allowance, time.Time, error) {
	pp, ok := agyCLIPlugin()
	if !ok || user == "" {
		return nil, time.Time{}, fmt.Errorf("AGY personal account unavailable")
	}
	on, why := agyOnAmong(pluginAskableLogins(pp))
	if why != "" || on.Lapsed != "" || !strings.EqualFold(on.User, user) || !agyRouteIdentityMatches(pp, user) {
		return nil, time.Time{}, fmt.Errorf("AGY personal account does not match")
	}
	f, err := lockAgyRouteCard(user)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	b, err := os.ReadFile(agyRouteCardPath(user))
	var card agyDiskCard
	if err != nil || json.Unmarshal(b, &card) != nil || card.Build == "" || card.Build != agyInstalledBuild(plugin.Target(pp.Spec)) {
		return nil, time.Time{}, fmt.Errorf("AGY personal card unavailable or plugin updated; refresh Usage with an observation-compatible native plugin")
	}
	return agyGeminiCardAllowance(card.Quota, user, now)
}

func agyGeminiCardAllowance(q SubscriptionQuota, user string, now time.Time) (Allowance, time.Time, error) {
	var zero time.Time
	if q.Provider != PluginID(agyCLIID) || user == "" || !strings.EqualFold(q.User, user) ||
		q.Error != "" || q.ReadError != "" || q.ReadDeferred || q.AsOf != nil || q.Held ||
		q.ReadAt == nil || q.ReadAt.IsZero() || q.ReadAt.After(now) || now.Sub(*q.ReadAt) > 5*time.Minute {
		return nil, zero, fmt.Errorf("AGY personal card missing, stale or failed")
	}
	var al Allowance
	for _, name := range []string{"5 hours", "7 days"} {
		count := 0
		for _, w := range q.Windows {
			if w.Pool != "Gemini" || w.Name != name || !w.PoolWindow() {
				continue
			}
			count++
			if w.noShare || w.Text || w.Display != "" || w.Unlimited || w.NotReadSince != nil ||
				math.IsNaN(w.Used) || math.IsInf(w.Used, 0) || w.Used < 0 || w.Used > 100 ||
				w.ResetsAt == nil || !w.ResetsAt.After(now) {
				return nil, zero, fmt.Errorf("AGY Gemini %s window invalid or expired", name)
			}
			al = append(al, Limit{Name: w.LineName(), Used: w.Used, Resets: *w.ResetsAt, Span: w.Span})
		}
		if count != 1 {
			return nil, zero, fmt.Errorf("AGY Gemini %s window missing or ambiguous", name)
		}
	}
	return al, *q.ReadAt, nil
}
