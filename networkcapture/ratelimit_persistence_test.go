package networkcapture

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreRateLimitPersistsCooldownAcrossRestart(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	gate := store.RateLimit()
	if gate != store.RateLimit() {
		t.Fatal("store returned different rate-limit gates")
	}
	now := time.Date(2026, time.September, 10, 3, 0, 0, 0, time.UTC)
	gate.now = func() time.Time { return now }
	gate.jitter = func(time.Duration) time.Duration { return 0 }
	decision := gate.Observe429("cgv.co.kr", []Header{{Name: "Retry-After", Value: "60"}})
	if decision.Delay != time.Minute {
		t.Fatalf("decision = %+v", decision)
	}
	statePath := filepath.Join(root, "rate-limit.json")
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("cooldown was not persisted: %v", err)
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("clearing diagnostics removed the cooldown: %v", err)
	}

	restarted, err := NewStore(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	restored := restarted.RateLimit()
	restored.now = func() time.Time { return now }
	restored.jitter = func(time.Duration) time.Duration { return 0 }
	if allowed, _ := restored.Allow("cgv.co.kr"); allowed {
		t.Fatal("restart discarded the active provider cooldown")
	}
	now = decision.BlockedUntil
	if allowed, _ := restored.Allow("cgv.co.kr"); !allowed {
		t.Fatal("expired restored cooldown did not permit one recovery probe")
	}
	failure, observed := restored.ObserveFailure("cgv.co.kr")
	if !observed || failure.Failures != 2 || failure.Source != "half_open_transport_failure" {
		t.Fatalf("restored backoff history was lost: %+v, %t", failure, observed)
	}
	now = failure.BlockedUntil
	if allowed, _ := restored.Allow("cgv.co.kr"); !allowed {
		t.Fatal("recovery probe blocked after transport-failure backoff")
	}
	if !restored.ObserveSuccess("cgv.co.kr") {
		t.Fatal("recovery success did not close the circuit")
	}
	data, err := os.ReadFile(statePath) // #nosec G304 -- path is inside t.TempDir.
	if err != nil || strings.TrimSpace(string(data)) != "{}" {
		t.Fatalf("closed circuit persisted = %q, %v", data, err)
	}
}

func TestNewStoreRejectsInvalidPersistedCooldown(t *testing.T) {
	for name, content := range map[string]string{
		"json":     "{",
		"key":      `{"":{"until":"2026-09-10T03:00:00Z","failures":1}}`,
		"until":    `{"cgv.co.kr":{"until":"0001-01-01T00:00:00Z","failures":1}}`,
		"failures": `{"cgv.co.kr":{"until":"2026-09-10T03:00:00Z","failures":0}}`,
		"size":     strings.Repeat(" ", (1<<20)+1),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "rate-limit.json"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewStore(root, nil); err == nil {
				t.Fatal("invalid provider cooldown was accepted")
			}
		})
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "rate-limit.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(root, nil); err == nil {
		t.Fatal("unreadable provider cooldown was accepted")
	}
}

func TestRateLimitPersistenceFailureIsLogged(t *testing.T) {
	var logs bytes.Buffer
	gate, err := newPersistentRateLimitGate(filepath.Join(t.TempDir(), "missing", "rate-limit.json"), slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	gate.Observe429("cgv.co.kr", nil)
	if !strings.Contains(logs.String(), "browser.network.rate_limit.persist.failed") {
		t.Fatalf("persistence failure was not logged: %s", logs.String())
	}
	if err := writeRateLimitState(filepath.Join(t.TempDir(), "missing", "state.json"), []byte("{}")); err == nil {
		t.Fatal("write into a missing directory succeeded")
	}
}

func TestNilStoreRateLimitUsesIsolatedGate(t *testing.T) {
	var store *Store
	gate := store.RateLimit()
	if gate == nil || gate.statePath != "" {
		t.Fatalf("nil store gate = %+v", gate)
	}
	gate.Observe429("cgv.co.kr", nil)
	if allowed, _ := gate.Allow("cgv.co.kr"); allowed {
		t.Fatal("nil-store gate did not hold the cooldown in memory")
	}
	lazy := &Store{}
	first := lazy.RateLimit()
	if first == nil || lazy.RateLimit() != first {
		t.Fatal("store without a persisted gate did not create one shared gate")
	}
}
