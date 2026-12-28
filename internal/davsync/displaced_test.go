package davsync

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/yetone/magpie/internal/backup"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// Each sync that replaces something keeps the replaced setup aside. Nothing
// used to take those copies away, so a computer that syncs every few minutes
// piled up gigabytes of them. The newest few stay, on both sides, and the
// other kinds kept in the same folder aren't counted among them.
func TestDisplacedCopiesArePruned(t *testing.T) {
	fake := &fakeDAV{files: map[string][]byte{}, etags: map[string]string{}, dirs: map[string]bool{"/dav": true}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfg := Config{URL: srv.URL + "/dav/", User: "me", Password: "pw", Passphrase: "horse", Keys: true, Agents: true}

	a, b := newComputer(t), newComputer(t)
	save := func(key string) {
		t.Helper()
		if err := provider.Save(provider.Provider{ID: "deepseek", Name: "DeepSeek", Chat: "https://api.deepseek.com/v1", Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	now := func(t *testing.T) {
		t.Helper()
		if err := Now(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	a.use(t)
	save("k1")
	if err := Configure(cfg); err != nil {
		t.Fatal(err)
	}
	now(t)

	b.use(t)
	dir := filepath.Join(settings.Dir(), "sync")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := func(tag string, i int) string {
		return filepath.Join(dir, fmt.Sprintf("2020-01-01-0000%02d-%s%s", i, tag, backup.Ext))
	}
	for i := range displacedKept + 5 {
		for _, tag := range []string{"this-computer", "server"} {
			if err := os.WriteFile(old(tag, i), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	others := []string{old("server-damaged", 0), old("server-replaced", 0)}
	for _, f := range others {
		if err := os.WriteFile(f, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruned := func(tag string) {
		t.Helper()
		kept, _ := filepath.Glob(filepath.Join(dir, "*-"+tag+backup.Ext))
		if len(kept) != displacedKept {
			t.Fatalf("%d %s copies kept, want %d", len(kept), tag, displacedKept)
		}
		// the one this sync wrote is there, and the oldest went first
		if _, err := backup.Open(must(os.ReadFile(kept[len(kept)-1])), "horse"); err != nil {
			t.Fatalf("the newest %s copy isn't the one just replaced: %v", tag, err)
		}
		if _, err := os.Stat(old(tag, 0)); !os.IsNotExist(err) {
			t.Fatalf("the oldest %s copy is still there: %v", tag, err)
		}
	}

	// b joins with a setup of its own, which a's replaces
	save("kb")
	if err := Configure(cfg); err != nil {
		t.Fatal(err)
	}
	now(t)
	pruned("this-computer")

	// both change it and b's is the newer: the server's is replaced
	a.use(t)
	save("k2")
	now(t)
	b.use(t)
	save("k3")
	now(t)
	pruned("server")

	for _, f := range others {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("another kind of copy was pruned: %v", err)
		}
	}
}
