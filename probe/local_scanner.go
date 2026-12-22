package probe

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	catalogpb "github.com/cineko-org/contracts/v3/gen/go/cineko/catalog"
	commonpb "github.com/cineko-org/contracts/v3/gen/go/cineko/common"
	observationpb "github.com/cineko-org/contracts/v3/gen/go/cineko/observation"
	seatmappb "github.com/cineko-org/contracts/v3/gen/go/cineko/seatmap"
	"github.com/cineko-org/probe/v2/internal/egress"
	"github.com/cineko-org/probe/v2/internal/provider/cgv"
	cgvbrowser "github.com/cineko-org/probe/v2/internal/provider/cgv/browser"
	"github.com/cineko-org/probe/v2/networkcapture"
)

// LocalScanner is the in-process scanner owned by Client. It performs anonymous
// catalog, schedule, and seat-map reads without any remote coordination.
type LocalScanner struct {
	settingsMu     sync.Mutex
	egressPath     string
	networkCapture *networkcapture.Store
	factory        *cgvbrowser.Factory
	executor       *CGVExecutor
	logger         *slog.Logger

	scheduleContext context.Context
	cancelSchedule  context.CancelFunc
	scheduleMu      sync.Mutex
	scheduleSession *ScheduleSession
	// scheduleOpened is when scheduleSession was opened.
	scheduleOpened time.Time
	closed         bool
}

// scheduleSessionMaxAge bounds how long one schedule browser serves. Its
// booking page stays open for every in-page schedule request, and its
// renderer and Playwright driver grow with them by about 20 MB a minute at a
// 30-second cycle, so a fresh browser replaces it before memory runs out.
const scheduleSessionMaxAge = 20 * time.Minute

// ErrProviderThrottled lets the embedding Client suppress duplicate operation
// failures after the browser-level rate-limit event has already recorded the
// full response and retry deadline.
var ErrProviderThrottled = cgv.ErrProviderThrottled

// ErrProviderAccessBlocked reports that CGV refused the scanner's browser. The
// scan stops there, and its browser session is closed.
var ErrProviderAccessBlocked = cgv.ErrProviderAccessBlocked

type LocalScannerConfig struct {
	EgressConfigPath string
	DataDir          string
	Logger           *slog.Logger
	NetworkCapture   *networkcapture.Store
}

func NewLocalScanner(config LocalScannerConfig) (*LocalScanner, error) {
	if strings.TrimSpace(config.DataDir) == "" {
		return nil, errors.New("local scanner data directory is required")
	}
	egressConfig, err := egress.LocalScanConfig(config.EgressConfigPath)
	if err != nil {
		// Keep settings accessible for repair, without allowing direct scanning.
		if config.Logger != nil {
			config.Logger.Warn("Scanner settings require repair", "event", "scanner.settings.invalid", "error", err.Error())
		}
		egressConfig = egress.Config{RequireProxy: true}
	}
	factory, err := cgvbrowser.NewWithEgressConfig(filepath.Clean(config.DataDir), config.Logger, egressConfig, config.NetworkCapture)
	if err != nil {
		if config.Logger != nil {
			config.Logger.Warn("Scanner settings require repair", "event", "scanner.settings.invalid", "error", err.Error())
		}
		factory, err = cgvbrowser.NewWithEgressConfig(filepath.Clean(config.DataDir), config.Logger, egress.Config{RequireProxy: true}, config.NetworkCapture)
		if err != nil {
			return nil, err
		}
	}
	executor, err := NewCGVExecutor(factory)
	if err != nil {
		factory.Close()
		return nil, err
	}
	scheduleContext, cancelSchedule := context.WithCancel(context.Background())
	return &LocalScanner{
		egressPath: config.EgressConfigPath, networkCapture: config.NetworkCapture,
		factory: factory, executor: executor, logger: config.Logger,
		scheduleContext: scheduleContext, cancelSchedule: cancelSchedule,
	}, nil
}

func (scanner *LocalScanner) Close() error {
	if scanner == nil {
		return nil
	}
	scanner.scheduleMu.Lock()
	if scanner.closed {
		scanner.scheduleMu.Unlock()
		return nil
	}
	scanner.closed = true
	if scanner.cancelSchedule != nil {
		scanner.cancelSchedule()
	}
	scheduleSession := scanner.scheduleSession
	scanner.scheduleSession = nil
	scanner.scheduleMu.Unlock()
	if scheduleSession != nil {
		scheduleSession.Close()
	}
	if scanner.factory != nil {
		scanner.factory.Close()
	}
	return nil
}

func (scanner *LocalScanner) CaptureCatalog(
	ctx context.Context,
	cachedPosterMovieIDs []string,
) (*catalogpb.CatalogSnapshot, error) {
	if scanner == nil || scanner.executor == nil {
		return nil, errors.New("local scanner is closed")
	}
	providerID, locale, timeZone := cgv.ProviderCGV, "ko-KR", "Asia/Seoul"
	task := &observationpb.AssignmentTask{}
	task.SetEgress(managedScanEgress())
	task.SetCatalog(observationpb.CatalogTask_builder{
		ProviderId: &providerID, Locale: &locale, TimeZone: &timeZone,
		CachedPosterMovieIds: append([]string(nil), cachedPosterMovieIDs...),
	}.Build())
	return scanner.executor.CaptureCatalog(ctx, task)
}

func (scanner *LocalScanner) CaptureSchedules(
	ctx context.Context,
	theater *catalogpb.Theater,
) ([]*observationpb.Capture, error) {
	return scanner.captureSchedules(ctx, theater, nil, nil)
}

func (scanner *LocalScanner) CaptureScheduleWeekdays(
	ctx context.Context,
	theater *catalogpb.Theater,
	weekdays []int32,
) ([]*observationpb.Capture, error) {
	return scanner.captureSchedules(ctx, theater, weekdays, nil)
}

func (scanner *LocalScanner) CaptureScheduleWeekdayCycle(
	ctx context.Context,
	theater *catalogpb.Theater,
	weekdays []int32,
	cycle ScheduleCycle,
) ([]*observationpb.Capture, error) {
	return scanner.captureSchedules(ctx, theater, weekdays, &cycle)
}

func (scanner *LocalScanner) captureSchedules(
	ctx context.Context,
	theater *catalogpb.Theater,
	weekdays []int32,
	cycle *ScheduleCycle,
) ([]*observationpb.Capture, error) {
	if scanner == nil || scanner.executor == nil {
		return nil, errors.New("local scanner is closed")
	}
	locale, timeZone := "ko-KR", "Asia/Seoul"
	task := &observationpb.AssignmentTask{}
	task.SetEgress(managedScanEgress())
	task.SetSchedule(observationpb.ScheduleTask_builder{
		Theater: theater, Locale: &locale, TimeZone: &timeZone,
	}.Build())
	startedAt := time.Now()
	scanner.scheduleMu.Lock()
	defer scanner.scheduleMu.Unlock()
	if scanner.closed {
		return nil, errors.New("local scanner is closed")
	}
	scanner.recycleAgedScheduleSessionLocked(ctx)
	reused := scanner.scheduleSession != nil
	if scanner.scheduleSession == nil {
		session, err := scanner.executor.OpenScheduleSession(scanner.scheduleContext, task)
		if err != nil {
			return nil, err
		}
		scanner.scheduleSession = session
		scanner.scheduleOpened = time.Now()
	}
	var (
		captures []*observationpb.Capture
		err      error
	)
	switch {
	case cycle != nil:
		captures, err = scanner.scheduleSession.CaptureWeekdayCycle(ctx, task, weekdays, *cycle)
	case len(weekdays) > 0:
		captures, err = scanner.scheduleSession.CaptureWeekdays(ctx, task, weekdays)
	default:
		captures, err = scanner.scheduleSession.Capture(ctx, task)
	}
	if scanner.logger != nil {
		outcome := "succeeded"
		if err != nil {
			outcome = "failed"
		}
		scanner.logger.DebugContext(ctx, "Probe schedule browser round completed",
			"event", "scanner.schedule.session.used",
			"scenario", "schedule_collection",
			"operation", "capture_theater_schedule",
			"outcome", outcome,
			"browser_reused", reused,
			"full_date_cycle", cycle != nil,
			"duration_ms", time.Since(startedAt).Milliseconds(),
		)
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, cgv.ErrProviderThrottled) {
		scanner.scheduleSession.Close()
		scanner.scheduleSession = nil
	}
	return captures, err
}

// Caller holds scheduleMu.
func (scanner *LocalScanner) recycleAgedScheduleSessionLocked(ctx context.Context) {
	if scanner.scheduleSession == nil || time.Since(scanner.scheduleOpened) < scheduleSessionMaxAge {
		return
	}
	scanner.scheduleSession.Close()
	scanner.scheduleSession = nil
	if scanner.logger != nil {
		scanner.logger.InfoContext(ctx, "Probe schedule browser recycled",
			"event", "scanner.schedule.session.recycled", "scenario", "schedule_collection",
			"operation", "recycle_schedule_browser", "outcome", "succeeded",
			"max_age_ms", scheduleSessionMaxAge.Milliseconds())
	}
}

func (scanner *LocalScanner) CaptureSeatMap(
	ctx context.Context,
	theater *catalogpb.Theater,
	auditorium *catalogpb.Auditorium,
) (*seatmappb.Snapshot, error) {
	if scanner == nil || scanner.executor == nil {
		return nil, errors.New("local scanner is closed")
	}
	locale, timeZone := "ko-KR", "Asia/Seoul"
	task := &observationpb.AssignmentTask{}
	task.SetEgress(managedScanEgress())
	task.SetSeatMap(observationpb.SeatMapTask_builder{
		Theater: theater, Auditorium: auditorium, Locale: &locale, TimeZone: &timeZone,
	}.Build())
	return scanner.executor.CaptureSeatMap(ctx, task)
}

func managedScanEgress() *commonpb.EgressPolicy {
	return commonpb.EgressPolicy_builder{ManagedScan: commonpb.ManagedScanEgress_builder{}.Build()}.Build()
}
