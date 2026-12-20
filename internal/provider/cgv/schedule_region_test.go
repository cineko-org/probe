package cgv

import (
	"errors"
	"os"
	"testing"

	"github.com/mxschmitt/playwright-go"
)

// The booking page renders its region list after its script loads. Every URL
// is fulfilled locally; no request reaches CGV.
func TestSelectCinemaRegionWaitsForRenderedRegionList(t *testing.T) {
	if testing.Short() {
		t.Skip("requires installed Chromium; all responses are local fixtures")
	}
	config := DefaultBrowserConfig()
	config.ChromePath = os.Getenv("CINEKO_CHROME_PATH")
	config.ProfileDir = t.TempDir()
	config.ArtifactsDir = t.TempDir()
	adapter, err := NewAdapter(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	page := `<html><body><script>
		setTimeout(() => {
			const button = document.createElement('button');
			button.textContent = '서울(31)';
			button.addEventListener('click', () => { window.__regionClicked = true; });
			document.body.appendChild(button);
		}, 600);
	</script></body></html>`
	if err := adapter.page.Route("**/*", func(route playwright.Route) {
		_ = route.Fulfill(playwright.RouteFulfillOptions{
			Status: playwright.Int(200), ContentType: playwright.String("text/html; charset=utf-8"), Body: page,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.page.Goto(bookingCinemaURL); err != nil {
		t.Fatal(err)
	}
	if err := adapter.selectCinemaRegion("서울"); err != nil {
		t.Fatalf("late region list was not awaited: %v", err)
	}
	var clicked bool
	if err := adapter.evaluate(`window.__regionClicked === true`, &clicked); err != nil || !clicked {
		t.Fatalf("region button clicked = %t, error = %v", clicked, err)
	}
	if err := adapter.selectCinemaRegion("부산"); !errors.Is(err, ErrUIContractChanged) {
		t.Fatalf("missing region error = %v", err)
	}
}
