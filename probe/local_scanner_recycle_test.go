package probe

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	observationpb "github.com/cineko-org/contracts/v3/gen/go/cineko/observation"
	"github.com/cineko-org/probe/v2/internal/provider/cgv"
	cgvbrowser "github.com/cineko-org/probe/v2/internal/provider/cgv/browser"
)

func TestLocalScannerRecyclesAgedScheduleBrowser(t *testing.T) {
	var logs bytes.Buffer
	var browsers []*fakeScheduleBrowser
	executor := &CGVExecutor{
		open: func(context.Context, cgvbrowser.Task) (scheduleBrowser, error) {
			browser := &fakeScheduleBrowser{captures: []cgv.ScheduleCapture{{TargetDate: "2026-08-24", Complete: true}}}
			browsers = append(browsers, browser)
			return browser, nil
		},
		clock: time.Now,
	}
	scheduleContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	scanner := &LocalScanner{
		executor: executor, logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		scheduleContext: scheduleContext, cancelSchedule: cancel,
	}
	theater := testAssignmentTask().GetSchedule().GetTheater()

	if captures, err := scanner.CaptureSchedules(t.Context(), theater); err != nil || len(captures) != 1 {
		t.Fatalf("captures = %+v, error = %v", captures, err)
	}
	if captures, err := scanner.CaptureScheduleWeekdays(t.Context(), theater, []int32{1}); err != nil || len(captures) != 1 {
		t.Fatalf("weekday captures = %+v, error = %v", captures, err)
	}
	if len(browsers) != 1 || browsers[0].closed {
		t.Fatalf("young schedule browser was not reused: opened %d", len(browsers))
	}

	scanner.scheduleOpened = time.Now().Add(-scheduleSessionMaxAge)
	published := 0
	captures, err := scanner.CaptureScheduleWeekdayCycle(t.Context(), theater, []int32{1}, ScheduleCycle{
		Publish: func(*observationpb.Capture) error { published++; return nil },
	})
	if err != nil || len(captures) != 1 || published != 1 {
		t.Fatalf("cycle captures = %+v, published = %d, error = %v", captures, published, err)
	}
	if len(browsers) != 2 || !browsers[0].closed || browsers[1].closed {
		t.Fatalf("aged schedule browser was not replaced: opened %d", len(browsers))
	}
	if time.Since(scanner.scheduleOpened) >= scheduleSessionMaxAge {
		t.Fatal("replacement browser kept the old open time")
	}
	if !strings.Contains(logs.String(), "scanner.schedule.session.recycled") || !strings.Contains(logs.String(), "full_date_cycle=true") {
		t.Fatalf("recycle was not logged: %s", logs.String())
	}

	if err := scanner.Close(); err != nil {
		t.Fatal(err)
	}
	if !browsers[1].closed {
		t.Fatal("scanner close kept the schedule browser open")
	}
	if _, err := scanner.CaptureSchedules(t.Context(), theater); err == nil {
		t.Fatal("closed scanner accepted a schedule capture")
	}
}
