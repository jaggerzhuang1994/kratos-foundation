package job

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	kratostracing "github.com/go-kratos/kratos/v2/middleware/tracing"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	fe "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	foundationlog "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"go.opentelemetry.io/otel/codes"
)

// These tests kill mutations that classify task kinds incorrectly, delay Cron
// startup behind an external barrier, or leave Done open after an ExitWhenDone run.
func TestNewManagerClassifiesAndSchedulesJobs(t *testing.T) {
	spec := NewSpec().RegisterCron("cron", "@hourly", TaskFunc(func(context.Context) error { return nil })).RegisterOnce("once", TaskFunc(func(context.Context) error { return nil })).RegisterDaemon("daemon", TaskFunc(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })).(*Spec)
	parser := &testParser{schedule: testSchedule{next: time.Now().Add(time.Hour)}}
	scheduler := &testScheduler{}
	manager, err := newManager(testModuleLog(t), nil, spec, newManagerOptions(spec), scheduler, parser, nil, disabledAdmissionMetrics)
	if err != nil {
		t.Fatal(err)
	}
	if !manager.HasJobs() || manager.IsOneShot() || len(manager.cronJobs) != 1 || len(manager.onceJobs) != 1 || len(manager.daemonJobs) != 1 || len(parser.calls) != 1 {
		t.Fatalf("compiled manager = %#v, parser=%#v", manager, parser)
	}

	startDone := make(chan error, 1)
	go func() { startDone <- manager.Start(context.Background()) }()
	waitFor(t, scheduler.startedCh())
	calls, _, _ := scheduler.snapshot()
	if len(calls) != 1 || calls[0].name != "cron" {
		t.Fatalf("scheduled calls = %#v", calls)
	}
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitForValue(t, startDone); err != nil {
		t.Fatalf("Start error = %v", err)
	}
	_, _, stops := scheduler.snapshot()
	if stops != 1 {
		t.Fatalf("scheduler stops = %d", stops)
	}
}

func TestManagerExitWhenDoneRequestsApplicationStopAndClosesDone(t *testing.T) {
	failure := errors.New("migration failed")
	for _, tt := range []struct {
		name   string
		result error
		want   error
	}{{"completed", nil, ErrCompleted}, {"failed", failure, failure}} {
		t.Run(tt.name, func(t *testing.T) {
			run := 0
			spec := NewSpec().Option(WithErrorHandler(func(context.Context, string, error) {
				t.Error("result consumed by Start was also sent to ErrorHandler")
			})).RegisterOnce("migrate", TaskFunc(func(context.Context) error { run++; return tt.result })).ExitWhenDone().(*Spec)
			manager, err := newManager(testModuleLog(t), nil, spec, newManagerOptions(spec), &testScheduler{}, &testParser{schedule: testSchedule{}}, nil, disabledAdmissionMetrics)
			if err != nil {
				t.Fatal(err)
			}
			if !manager.IsOneShot() {
				t.Fatal("ExitWhenDone not retained")
			}
			if err := manager.Start(context.Background()); !errors.Is(err, tt.want) {
				t.Fatalf("Start error = %v, want %v", err, tt.want)
			}
			if run != 1 {
				t.Fatalf("runs = %d, want 1", run)
			}
			waitFor(t, manager.done)
			if err := manager.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagerDaemonFailureStopsApplication(t *testing.T) {
	want := errors.New("daemon failed")
	spec := NewSpec().RegisterDaemon("worker", TaskFunc(func(context.Context) error { return want })).(*Spec)
	var observed error
	spec.Option(WithErrorHandler(func(_ context.Context, name string, err error) {
		if name != "worker" {
			t.Errorf("handler name = %q", name)
		}
		observed = err
	}))
	manager, err := newManager(testModuleLog(t), nil, spec, newManagerOptions(spec), &testScheduler{}, &testParser{}, nil, disabledAdmissionMetrics)
	if err != nil {
		t.Fatal(err)
	}
	err = manager.Start(context.Background())
	if !errors.Is(err, want) || !errors.Is(observed, want) {
		t.Fatalf("Start = %v, observed=%v", err, observed)
	}
	waitFor(t, manager.done)
}

func TestManagerStartRejectsDuplicateStart(t *testing.T) {
	spec := NewSpec().RegisterDaemon("wait", TaskFunc(func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })).(*Spec)
	manager, err := newManager(testModuleLog(t), nil, spec, newManagerOptions(spec), &testScheduler{}, &testParser{}, nil, disabledAdmissionMetrics)
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- manager.Start(context.Background()) }()
	waitUntil(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		started := manager.started
		return started
	})
	if err := manager.Start(context.Background()); err == nil {
		t.Fatal("second Start error = nil")
	}
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitForValue(t, startDone); err != nil {
		t.Fatalf("first Start error = %v", err)
	}
}

func TestManagerParentCancellationBeforeStartClosesRuntime(t *testing.T) {
	runs := 0
	spec := NewSpec().RegisterDaemon("worker", TaskFunc(func(context.Context) error {
		runs++
		return nil
	})).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := manager.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error = %v, want context canceled", err)
	}
	waitFor(t, manager.done)
	if runs != 0 {
		t.Fatalf("runs before application start = %d, want 0", runs)
	}
}

func TestManagerStopUnblocksStart(t *testing.T) {
	ran := make(chan struct{})
	spec := NewSpec().RegisterOnce("migration", TaskFunc(func(context.Context) error {
		close(ran)
		return nil
	})).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- manager.Start(context.Background()) }()
	waitUntil(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		return manager.started
	})
	waitFor(t, ran)
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitForValue(t, startDone); err != nil {
		t.Fatalf("Start error = %v", err)
	}
}

func TestManagerParentCancellationStopsRunningDaemon(t *testing.T) {
	started := make(chan struct{})
	spec := NewSpec().RegisterDaemon("worker", TaskFunc(func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() { startDone <- manager.Start(ctx) }()
	waitFor(t, started)
	cancel()
	if err := waitForValue(t, startDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error = %v, want context canceled", err)
	}
	waitFor(t, manager.done)
}

func TestManagerParentCancellationStopsOneShotWait(t *testing.T) {
	failure := errors.New("persist migration result failed")
	for _, tt := range []struct {
		name         string
		result       func(context.Context) error
		wantReported bool
	}{
		{"normal exit", func(context.Context) error { return nil }, false},
		{"cancellation", func(ctx context.Context) error { return ctx.Err() }, false},
		{"business failure", func(context.Context) error { return failure }, true},
		{"joined business failure", func(ctx context.Context) error { return errors.Join(ctx.Err(), failure) }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			reported := make(chan error, 2)
			spec := NewSpec().Option(WithErrorHandler(func(ctx context.Context, name string, err error) {
				if name != "once" || ctx.Err() != context.Canceled {
					t.Errorf("error context = (%q, %v), want once with cancellation", name, ctx.Err())
				}
				reported <- err
			})).RegisterOnce("migration", TaskFunc(func(ctx context.Context) error {
				close(started)
				<-release
				return tt.result(ctx)
			})).ExitWhenDone().(*Spec)
			manager, err := newManager(testModuleLog(t), nil, spec, newManagerOptions(spec), &testScheduler{}, &testParser{}, nil, disabledAdmissionMetrics)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			startDone := make(chan error, 1)
			go func() { startDone <- manager.Start(ctx) }()
			waitFor(t, started)
			cancel()
			// 任务尚未释放时 Start 必须先返回，故障随后由聚合协程唯一上报。
			if err := waitForValue(t, startDone); !errors.Is(err, context.Canceled) {
				t.Fatalf("Start error = %v, want context canceled", err)
			}
			close(release)
			if err := manager.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tt.wantReported {
				select {
				case err := <-reported:
					if !errors.Is(err, failure) {
						t.Fatalf("reported = %v, want %v", err, failure)
					}
				default:
					t.Fatal("failure after cancellation was not reported")
				}
			}
			select {
			case err := <-reported:
				t.Fatalf("unexpected or duplicate error report: %v", err)
			default:
			}
		})
	}
}

func TestManagerStopBeforeStartPreventsLaterLaunch(t *testing.T) {
	runs := 0
	spec := NewSpec().RegisterOnce("migration", TaskFunc(func(context.Context) error {
		runs++
		return nil
	})).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("runs after pre-start Stop = %d, want 0", runs)
	}
}

func TestManagerStartJobsRefusesWorkAfterShutdownBegins(t *testing.T) {
	spec := NewSpec().RegisterOnce("migration", TaskFunc(func(context.Context) error { return nil })).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if onceDone, daemonErrors, launched := manager.startJobs(context.Background(), context.Background()); launched || onceDone != nil || daemonErrors != nil {
		t.Fatalf("startJobs after Stop = (%v, %v, %t)", onceDone, daemonErrors, launched)
	}
}

func TestManagerStopHonorsContextWhileUncooperativeTaskFinishes(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	spec := NewSpec().RegisterDaemon("worker", TaskFunc(func(context.Context) error {
		close(started)
		<-release
		return nil
	})).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- manager.Start(context.Background()) }()
	waitFor(t, started)

	stopCtx, cancelStop := context.WithCancel(context.Background())
	cancelStop()
	if err := manager.Stop(stopCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop error = %v, want context canceled", err)
	}
	close(release)
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitForValue(t, startDone); err != nil {
		t.Fatalf("Start error = %v", err)
	}
}

func TestManagerStopDrainsRunningCron(t *testing.T) {
	t.Run("completes running call", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		finished := make(chan error, 1)
		var runs atomic.Int32
		spec := NewSpec()
		spec.RegisterCron("drain", "@every 10ms", TaskFunc(func(ctx context.Context) error {
			if runs.Add(1) > 1 {
				return nil
			}
			started <- struct{}{}
			<-release
			finished <- ctx.Err()
			return nil
		}), RunImmediately(true))
		manager := newTestManager(t, spec)
		go func() { _ = manager.Start(context.Background()) }()
		waitFor(t, started)

		stopCtx, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelStop()
		stopped := make(chan error, 1)
		go func() { stopped <- manager.Stop(stopCtx) }()
		select {
		case err := <-stopped:
			t.Fatalf("Stop returned %v before running cron finished", err)
		case <-time.After(50 * time.Millisecond):
		}
		close(release)
		if err := waitForValue(t, finished); err != nil {
			t.Fatalf("running cron context = %v, want not canceled", err)
		}
		if err := waitForValue(t, stopped); err != nil {
			t.Fatal(err)
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("cron runs = %d, want no trigger after Stop", got)
		}
	})

	t.Run("aborts before deadline", func(t *testing.T) {
		logger, path := testFileFoundationLogger(t)
		started := make(chan struct{}, 1)
		spec := NewSpec()
		spec.RegisterCron("stuck", "@hourly", TaskFunc(func(ctx context.Context) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}), RunImmediately(true))
		_, tracingProvider, metricsProvider := newTestObservability(t)
		manager, err := NewManager(logger, spec, tracingProvider, metricsProvider, nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = manager.Start(context.Background()) }()
		waitFor(t, started)

		stopCtx, cancelStop := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancelStop()
		if err := manager.Stop(stopCtx); err != nil {
			t.Fatalf("Stop error = %v, want nil after abort", err)
		}
		if stopCtx.Err() != nil {
			t.Fatal("Stop consumed the whole budget instead of reserving abort time")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "job.cron.drain_aborted") {
			t.Fatalf("drain abort was not logged: %s", data)
		}
	})
}

func TestManagerReportsOnceFailuresWithoutStoppingApplication(t *testing.T) {
	wantErr := errors.New("migration failed")
	second := errors.New("warmup failed")
	reported := make(chan struct {
		name string
		err  error
	}, 1)
	spec := NewSpec().
		Option(WithErrorHandler(func(_ context.Context, name string, err error) {
			reported <- struct {
				name string
				err  error
			}{name: name, err: err}
		})).
		RegisterOnce("warmup", TaskFunc(func(context.Context) error { return second })).
		RegisterOnce("migration", TaskFunc(func(context.Context) error { return wantErr })).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- manager.Start(context.Background()) }()
	got := waitForValue(t, reported)
	if got.name != "once" || !errors.Is(got.err, wantErr) || !errors.Is(got.err, second) ||
		!strings.Contains(got.err.Error(), "migration: migration failed") || !strings.Contains(got.err.Error(), "warmup: warmup failed") {
		t.Fatalf("reported once failure = %#v", got)
	}
	if err := manager.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitForValue(t, startDone); err != nil {
		t.Fatalf("Start error = %v", err)
	}
	if len(reported) != 0 {
		t.Fatal("duplicate Once callback")
	}
}

func TestManagerDefaultFailureDiagnostics(t *testing.T) {
	obs := newRuntimeObservability(t)
	logger := obs.logger.With(foundationlog.TraceIDKey, kratostracing.TraceID(), foundationlog.SpanIDKey, kratostracing.SpanID())
	failure := errors.New("private-marker")
	spec := NewSpec()
	spec.RegisterOnce("migration", TaskFunc(func(context.Context) error {
		return fe.New(500, "WRITE_FAILED", "private-marker").WithCause(fe.WithStack(failure)).
			WithLogFields("stage", "write", "token", "private-marker")
	}))
	spec.RegisterOnce("warmup", TaskFunc(func(context.Context) error { panic("private-marker") }))
	spec.RegisterDaemon("dispatcher", TaskFunc(func(context.Context) error {
		return fe.New(503, "DISPATCH_FAILED", "private-marker").WithCause(fe.WithStack(failure)).
			WithLogFields("stage", "dispatch")
	}))
	manager, err := NewManager(logger, spec, obs.tracingProvider, obs.metricsProvider, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("daemon failure lost: %v", err)
	}
	waitFor(t, manager.done)
	raw, err := os.ReadFile(obs.logPath)
	if err != nil {
		t.Fatal(err)
	}
	logs := string(raw)
	spans := obs.spans.GetSpans()
	if strings.Contains(logs, "private-marker") || strings.Count(logs, "event=job.failed") != 3 || len(spans) != 3 {
		t.Fatalf("unexpected failure logs or spans (%d): %s", len(spans), logs)
	}
	for _, span := range spans {
		var line string
		for _, entry := range strings.Split(logs, "\n") {
			if strings.Contains(entry, "event=job.failed") && strings.Contains(entry, "job="+span.Name) {
				line = entry
			}
		}
		want := []string{"trace.id=" + span.SpanContext.TraceID().String(), "span.id=" + span.SpanContext.SpanID().String(), "cause_type=", "msg=job failed"}
		switch span.Name {
		case "migration":
			want = append(want, "error=execution_error", "code=500", "error_reason=WRITE_FAILED", "error.stage=write", "error.source=manager_lifecycle_test.go:", "stack=")
		case "warmup":
			want = append(want, "error=panic", "stack=", "TestManagerDefaultFailureDiagnostics.func")
		case "dispatcher":
			want = append(want, "error=execution_error", "code=503", "error_reason=DISPATCH_FAILED", "error.stage=dispatch", "stack=")
		}
		for _, fragment := range want {
			if !strings.Contains(line, fragment) {
				t.Errorf("%s missing %q: %s", span.Name, fragment, line)
			}
		}
		if span.Name == "warmup" && strings.Contains(line, "error.stage=") {
			t.Errorf("diagnostics crossed jobs: %s", line)
		}
	}
}

func TestManagerDefaultOnceFailureHandoff(t *testing.T) {
	for _, tt := range []struct {
		name            string
		cancel, logging bool
		wantLogs        int
	}{
		{"received", false, true, 0},
		{"canceled", true, true, 1},
		{"logging disabled", true, false, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			obs := newRuntimeObservability(t)
			started, release := make(chan struct{}), make(chan struct{})
			failure := errors.New("private-marker")
			spec := NewSpec()
			spec.Option(WithLogging(tt.logging)).RegisterOnce("scanner", TaskFunc(func(context.Context) error {
				close(started)
				<-release
				return failure
			})).ExitWhenDone()
			manager, err := NewManager(obs.logger, spec, obs.tracingProvider, obs.metricsProvider, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- manager.Start(ctx) }()
			waitFor(t, started)
			if tt.cancel {
				cancel()
				if err := waitForValue(t, done); !errors.Is(err, context.Canceled) {
					t.Fatalf("Start = %v", err)
				}
				close(release)
			} else {
				close(release)
				if err := waitForValue(t, done); !errors.Is(err, failure) {
					t.Fatalf("Start = %v", err)
				}
			}
			waitFor(t, manager.done)
			raw, err := os.ReadFile(obs.logPath)
			if err != nil {
				t.Fatal(err)
			}
			if logs := string(raw); strings.Count(logs, "event=job.failed") != tt.wantLogs || strings.Contains(logs, "private-marker") {
				t.Fatal(logs)
			}
		})
	}
}

func TestManagerTreatsUnexpectedSuccessfulDaemonExitAsFailure(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		obs := newRuntimeObservability(t)
		logger := obs.logger.With(foundationlog.TraceIDKey, kratostracing.TraceID(), foundationlog.SpanIDKey, kratostracing.SpanID())
		spec := NewSpec()
		spec.RegisterDaemon("scanner", TaskFunc(func(context.Context) error { return nil }))
		manager, err := NewManager(logger, spec, obs.tracingProvider, obs.metricsProvider, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "daemon exited without cancellation") {
			t.Fatalf("Start = %v", err)
		}
		waitFor(t, manager.done)
		raw, err := os.ReadFile(obs.logPath)
		if err != nil {
			t.Fatal(err)
		}
		// 执行链成功返回后，Manager 才判定常驻任务意外退出。
		spans := obs.spans.GetSpans()
		if len(spans) != 1 || spans[0].Status.Code != codes.Ok {
			t.Fatalf("unexpected execution spans: %v", spans)
		}
		labels := map[string]string{metricLabelJobName: "scanner", metricLabelStatus: "success"}
		if sample := findJobMetricSample(t, obs.metricsProvider, jobRunsInstrumentName, labels); sample.counter != 1 {
			t.Fatalf("success counter = %v", sample.counter)
		}
		sc := spans[0].SpanContext
		if strings.Count(string(raw), "event=job.failed") != 1 {
			t.Fatal(string(raw))
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, "event=job.failed") && (!strings.Contains(line, "error=unexpected_exit") ||
				!strings.Contains(line, "trace.id="+sc.TraceID().String()) || !strings.Contains(line, "span.id="+sc.SpanID().String())) {
				t.Fatal(line)
			}
		}
	})

	reported := make(chan error, 1)
	spec := NewSpec().
		Option(WithErrorHandler(func(_ context.Context, _ string, err error) { reported <- err })).
		RegisterDaemon("worker", TaskFunc(func(context.Context) error { return nil })).(*Spec)
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	err = manager.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "daemon exited without cancellation") {
		t.Fatalf("Start error = %v", err)
	}
	if got := waitForValue(t, reported); !strings.Contains(got.Error(), "daemon exited without cancellation") {
		t.Fatalf("reported daemon error = %v", got)
	}
}

func TestNewManagerReturnsCronParseFailureWithoutStartingScheduler(t *testing.T) {
	wantErr := errors.New("invalid schedule")
	spec := NewSpec().RegisterCron("report", "bad", TaskFunc(func(context.Context) error { return nil })).(*Spec)
	scheduler := &testScheduler{}
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		scheduler,
		&testParser{err: wantErr},
		nil,
		disabledAdmissionMetrics,
	)
	if manager != nil || !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "report") {
		t.Fatalf("newManager(, disabledAdmissionMetrics) = (%v, %v)", manager, err)
	}
	if calls, starts, stops := scheduler.snapshot(); len(calls) != 0 || starts != 0 || stops != 0 {
		t.Fatalf("scheduler changed after parse failure: calls=%v starts=%d stops=%d", calls, starts, stops)
	}
}

func TestManagerWithNoJobsStartsAndStopsCleanly(t *testing.T) {
	spec := NewSpec()
	manager, err := newManager(
		testModuleLog(t),
		nil,
		spec,
		newManagerOptions(spec),
		&testScheduler{},
		&testParser{},
		nil,
		disabledAdmissionMetrics,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := manager.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
}

const runtimeTestWait = 5 * time.Second

// disabledAdmissionMetrics 是不记录准入指标的测试依赖，与关闭指标时的生产实现一致。
var disabledAdmissionMetrics jobAdmissionMetrics = &jobMetricsProvider{disabled: true}

func testModuleLog(t *testing.T) moduleLog {
	t.Helper()
	return moduleLog(testFoundationLogger(t))
}

func testFoundationLogger(t *testing.T) foundationlog.Logger {
	t.Helper()
	shared, cleanup, err := testlog.New(testlog.Config{
		Level: kratoslog.LevelInfo, TimeFormat: time.RFC3339,
		Std:  testlog.OutputConfig{Disable: true, Level: kratoslog.LevelInfo},
		File: testlog.FileConfig{OutputConfig: testlog.OutputConfig{Disable: true, Level: kratoslog.LevelInfo}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return shared
}

func testFileModuleLog(t *testing.T) (moduleLog, string) {
	t.Helper()
	logger, path := testFileFoundationLogger(t)
	return moduleLog(logger), path
}

func testFileFoundationLogger(t *testing.T) (foundationlog.Logger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "job.log")
	shared, cleanup, err := testlog.New(testlog.Config{
		Level:      kratoslog.LevelDebug,
		TimeFormat: time.RFC3339,
		Std: testlog.OutputConfig{
			Disable: true,
			Level:   kratoslog.LevelDebug,
		},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: kratoslog.LevelDebug},
			Path:         path,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return shared, path
}

type testSchedule struct{ next time.Time }

func (s testSchedule) Next(time.Time) time.Time { return s.next }

type testParser struct {
	schedule scheduleSpec
	err      error
	calls    []string
}

func (p *testParser) Parse(string) (scheduleSpec, error) { return p.schedule, p.err }
func (p *testParser) ParseJob(name, spec string, immediate bool) (scheduleSpec, error) {
	p.calls = append(p.calls, name+":"+spec)
	return p.schedule, p.err
}

type scheduledCall struct {
	name     string
	job      Task
	schedule scheduleSpec
}
type testScheduler struct {
	mu            sync.Mutex
	calls         []scheduledCall
	starts, stops int
	started       chan struct{}
	startOnce     sync.Once
}

func (s *testScheduler) schedule(_ context.Context, name string, job Task, schedule scheduleSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, scheduledCall{name, job, schedule})
}
func (s *testScheduler) reschedule(name string, schedule scheduleSpec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.calls {
		if s.calls[i].name == name {
			s.calls[i].schedule = schedule
		}
	}
}
func (s *testScheduler) start() {
	s.mu.Lock()
	s.starts++
	if s.started == nil {
		s.started = make(chan struct{})
	}
	s.mu.Unlock()
	s.startOnce.Do(func() { close(s.started) })
}
func (s *testScheduler) stop() { s.mu.Lock(); defer s.mu.Unlock(); s.stops++ }
func (s *testScheduler) snapshot() ([]scheduledCall, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]scheduledCall(nil), s.calls...), s.starts, s.stops
}
func (s *testScheduler) startedCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started == nil {
		s.started = make(chan struct{})
	}
	return s.started
}

func waitFor(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(runtimeTestWait):
		t.Fatal("timed out")
	}
}

func waitForValue[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(runtimeTestWait):
		t.Fatal("timed out waiting for value")
		var zero T
		return zero
	}
}

func waitUntil(t *testing.T, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(runtimeTestWait)
	defer timer.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("timed out waiting for condition")
		}
	}
}

// 业务 ErrorHandler 在调度器或任务协程中调用，panic 只记录日志，不终止进程。
func TestGuardErrorHandlerRecoversPanics(t *testing.T) {
	if guardErrorHandler(testModuleLog(t), nil) != nil {
		t.Fatal("nil handler must stay nil so the default logger applies")
	}
	called := false
	handler := guardErrorHandler(testModuleLog(t), func(context.Context, string, error) {
		called = true
		panic("handler bug")
	})
	handler(context.Background(), "report", errors.New("failed"))
	if !called {
		t.Fatal("guarded handler was not called")
	}
}
