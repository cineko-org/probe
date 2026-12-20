package cgv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cineko-org/probe/v2/networkcapture"
	"github.com/mxschmitt/playwright-go"
)

type failedRequestStub struct {
	playwright.Request
	url     string
	failure error
}

func (request failedRequestStub) URL() string    { return request.url }
func (request failedRequestStub) Failure() error { return request.failure }

// A request the adapter blocked itself never reached the provider, so it must
// not count as the half-open probe failing.
func TestBlockedRequestDoesNotReopenHalfOpenCircuit(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		failure  error
		reopened bool
	}{
		{name: "blocked", failure: errors.New("net::ERR_BLOCKED_BY_CLIENT")},
		{name: "transport", failure: errors.New("net::ERR_CONNECTION_RESET"), reopened: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			expired := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
			state := `{"cgv.co.kr":{"until":"` + expired + `","failures":1}}`
			if err := os.WriteFile(filepath.Join(root, "rate-limit.json"), []byte(state), 0o600); err != nil {
				t.Fatal(err)
			}
			store, err := networkcapture.NewStore(root, nil)
			if err != nil {
				t.Fatal(err)
			}
			adapter := &Adapter{ctx: context.Background(), rateLimit: store.RateLimit()}
			if allowed, _ := adapter.rateLimit.Allow("cgv.co.kr"); !allowed {
				t.Fatal("expired cooldown did not permit the half-open probe")
			}
			adapter.observeRateLimitFailure(failedRequestStub{url: bookingCinemaURL, failure: testCase.failure})
			reopened := !adapter.rateLimit.ObserveSuccess("cgv.co.kr")
			if reopened != testCase.reopened {
				t.Fatalf("circuit reopened = %t, want %t", reopened, testCase.reopened)
			}
		})
	}
}
