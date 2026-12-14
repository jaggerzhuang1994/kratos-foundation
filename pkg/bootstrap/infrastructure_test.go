package bootstrap_test

import (
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/app"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/bootstrap"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/config"
	foundationlog "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

type bootstrapAppInfo struct {
	id      string
	name    string
	version string
}

func (i bootstrapAppInfo) ID() string                { return i.id }
func (i bootstrapAppInfo) Name() string              { return i.name }
func (i bootstrapAppInfo) Version() string           { return i.version }
func (bootstrapAppInfo) Metadata() map[string]string { return nil }

func TestBootstrapRegistersAppInfoAndAddsServiceLogFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	shared, cleanup, err := testlog.New(bootstrapLogConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	info := bootstrapAppInfo{id: "orders-1", name: "orders", version: "v1.2.3"}
	got := bootstrap.NewAppInfoBootstrap(app.NewSpec(), info)
	if got != (bootstrap.AppInfoBootstrap{}) {
		t.Fatalf("bootstrap = %#v, want zero value", got)
	}
	if err := shared.Log(kratoslog.LevelInfo, "event", "started"); err != nil {
		t.Fatal(err)
	}
	cleanup()

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := string(written)
	for _, field := range []string{"service.id=orders-1", "service.name=orders", "service.version=v1.2.3"} {
		if !strings.Contains(line, field) {
			t.Fatalf("log line lacks %q: %s", field, line)
		}
	}
}

func TestBootstrapStopsBeforeLogOverrideWhenAppInfoRegistrationFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	shared, cleanup, err := testlog.New(bootstrapLogConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	spec := app.NewSpec()
	first := bootstrapAppInfo{id: "orders-1", name: "orders", version: "v1"}
	bootstrap.NewAppInfoBootstrap(spec, first)
	second := bootstrapAppInfo{id: "billing-1", name: "billing", version: "v2"}
	assertBootstrapPanic(t, "app info is already registered", func() { bootstrap.NewAppInfoBootstrap(spec, second) })
	if err := shared.Log(kratoslog.LevelInfo, "event", "started"); err != nil {
		t.Fatal(err)
	}
	cleanup()

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := string(written)
	if !strings.Contains(line, "service.name=orders") || strings.Contains(line, "service.name=billing") {
		t.Fatalf("failed registration changed service log fields: %s", line)
	}
}

func bootstrapLogConfig(path string) testlog.Config {
	return testlog.Config{
		Level:       kratoslog.LevelInfo,
		FilterEmpty: false,
		TimeFormat:  time.RFC3339,
		Std: testlog.OutputConfig{
			Disable: true,
			Level:   kratoslog.LevelInfo,
		},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: kratoslog.LevelInfo},
			Path:         path,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	}
}

type logBootstrapAppInfo struct{}

func (logBootstrapAppInfo) ID() string                  { return "bootstrap-id" }
func (logBootstrapAppInfo) Name() string                { return "bootstrap-name" }
func (logBootstrapAppInfo) Version() string             { return "bootstrap-version" }
func (logBootstrapAppInfo) Metadata() map[string]string { return nil }

func TestBootstrapRegistersStableLoggerAndRestoresPreviousGlobal(t *testing.T) {
	shared, release, err := testlog.New(bootstrapConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)

	original := foundationlog.GetLogger()
	previous := kratoslog.NewStdLogger(io.Discard)
	foundationlog.SetLogger(previous)
	t.Cleanup(func() { foundationlog.SetLogger(original) })

	got, cleanup, err := bootstrap.NewLogBootstrap(app.NewSpec(), testconfig.Empty(t), shared)
	if err != nil {
		t.Fatal(err)
	}
	if got != (bootstrap.LogBootstrap{}) {
		t.Fatalf("bootstrap = %#v, want zero value", got)
	}
	if cleanup == nil {
		t.Fatal("cleanup is nil")
	}
	global := foundationlog.GetLogger()
	if global == shared {
		t.Fatal("global installation must retain its own cleanup identity")
	}
	if global == previous {
		t.Fatal("global logger was not installed")
	}
	if err := global.Log(kratoslog.LevelInfo, "event", "started"); err != nil {
		t.Fatalf("global logger is not usable: %v", err)
	}

	cleanup()
	if foundationlog.GetLogger() != previous {
		t.Fatal("cleanup did not restore previous global logger")
	}
	cleanup()
	if foundationlog.GetLogger() != previous {
		t.Fatal("cleanup is not idempotent")
	}
}

func TestBootstrapLoggerSurvivesNewAppAndCleanupRestoresPreviousGlobal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "global.log")
	shared, release, err := testlog.New(bootstrapLogConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)

	original := foundationlog.GetLogger()
	previous := kratoslog.NewStdLogger(io.Discard)
	foundationlog.SetLogger(previous)
	t.Cleanup(func() { foundationlog.SetLogger(original) })

	spec := app.NewSpec()
	_, cleanup, err := bootstrap.NewLogBootstrap(spec, testconfig.Empty(t), shared)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	installed := foundationlog.GetLogger()
	if installed == previous {
		t.Fatal("log bootstrap did not install its logger")
	}
	spec.RegisterAppInfo(logBootstrapAppInfo{})

	manager := testconfig.Empty(t)
	config, err := app.NewConfig(manager)
	if err != nil {
		t.Fatal(err)
	}
	policy, releasePolicy, err := app.NewStopPolicy(config, manager, installed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releasePolicy)
	if _, err := app.NewApp(context.Background(), spec, config, policy, nil); err != nil {
		t.Fatal(err)
	}
	if foundationlog.GetLogger() != installed {
		t.Fatal("NewApp replaced the logger installed by log bootstrap")
	}

	kratoslog.Info("framework-after-app")
	foundationlog.Infow("module", "bootstrap", "msg", "foundation-after-app")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		if strings.Contains(line, "framework-after-app") && !strings.Contains(line, "module=kratos") {
			t.Fatalf("framework ownership lost: %s", line)
		}
		if strings.Contains(line, "foundation-after-app") && !strings.Contains(line, "module=bootstrap") {
			t.Fatalf("foundation ownership lost: %s", line)
		}
	}
	if !strings.Contains(string(content), "framework-after-app") || !strings.Contains(string(content), "foundation-after-app") {
		t.Fatalf("missing events: %s", content)
	}

	cleanup()
	if foundationlog.GetLogger() != previous {
		t.Fatal("log bootstrap cleanup did not restore the previous logger after NewApp")
	}
}

func TestBootstrapRegistrationFailureLeavesGlobalLoggerUntouched(t *testing.T) {
	shared, release, err := testlog.New(bootstrapConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)

	original := foundationlog.GetLogger()
	previous := kratoslog.NewStdLogger(io.Discard)
	foundationlog.SetLogger(previous)
	t.Cleanup(func() { foundationlog.SetLogger(original) })

	spec := app.NewSpec()
	spec.RegisterLogger(kratoslog.NewStdLogger(io.Discard))
	assertBootstrapPanic(t, "app logger is already registered", func() { _, _, _ = bootstrap.NewLogBootstrap(spec, testconfig.Empty(t), shared) })
	if foundationlog.GetLogger() != previous {
		t.Fatal("failed bootstrap changed global logger")
	}
}

func bootstrapConfig() testlog.Config {
	return testlog.Config{
		Level:      kratoslog.LevelInfo,
		TimeFormat: time.RFC3339,
		Std: testlog.OutputConfig{
			Disable: true,
			Level:   kratoslog.LevelInfo,
		},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{
				Disable: true,
				Level:   kratoslog.LevelInfo,
			},
		},
	}
}

func TestGlobalAndInjectedLogCaller(t *testing.T) {
	path := filepath.Join(t.TempDir(), "caller.log")
	shared, release, err := testlog.New(integrationLogConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, cleanup, err := bootstrap.NewLogBootstrap(app.NewSpec(), testconfig.Empty(t), shared)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	_, _, line, _ := runtime.Caller(0)
	kratoslog.Infof("global caller")
	globalLine := line + 1
	logger := shared
	_, _, line, _ = runtime.Caller(0)
	logger.Info("injected caller")
	injectedLine := line + 1
	release()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("unexpected logs: %s", data)
	}
	for i, want := range []int{globalLine, injectedLine} {
		if !strings.Contains(lines[i], fmt.Sprintf("caller=bootstrap/infrastructure_test.go:%d", want)) {
			t.Fatalf("caller should point to line %d: %s", want, lines[i])
		}
	}
}

func TestLogBootstrapHotReloadsExistingViews(t *testing.T) {
	cfg := bootstrapConfig()
	cfg.Level = kratoslog.LevelDebug
	cfg.File.Path = filepath.Join(t.TempDir(), "runtime.log")
	cfg.File.Disable = false
	cfg.File.Level = kratoslog.LevelDebug
	cfg.File.Rotating.Disable = true
	logger, release, err := testlog.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	source := testconfig.NewMutableSource(t, "log", &config_pb.Logging{Level: proto.String("error"), Modules: []*config_pb.LogModule{{Module: "orders", Level: proto.String("error")}}})
	manager, closeManager, err := config.NewManager(config.Sources{source})
	if err != nil {
		t.Fatal(err)
	}
	defer closeManager()
	_, cancel, err := bootstrap.NewLogBootstrap(app.NewSpec(), manager, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	defer func() {
		if err := foundationlog.ApplyRuntimeConfig(&foundationlog.RuntimeConfig{}); err != nil {
			t.Error(err)
		}
	}()
	view := logger.WithModule("orders").WithLevel(kratoslog.LevelError)
	view.Info("before-hidden")
	source.Update(t, &config_pb.Logging{Level: proto.String("debug"), Modules: []*config_pb.LogModule{{Module: "orders", Level: proto.String("debug")}}})
	deadline := time.Now().Add(3 * time.Second)
	for {
		view.Debug("after-visible")
		body, err := os.ReadFile(cfg.File.Path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "after-visible") {
			if strings.Contains(string(body), "before-hidden") {
				t.Fatalf("logs=%s", body)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("existing logger did not adopt config")
		}
		time.Sleep(time.Millisecond)
	}
}

type logPolicyManager struct {
	config.Manager
	callback              config.Observer
	initial               foundationlog.RuntimeConfig
	loadErr, subscribeErr error
	cancelled             bool
}

func (m *logPolicyManager) Load(_ string, target any, _ ...any) error {
	if m.loadErr != nil {
		return m.loadErr
	}
	*target.(*foundationlog.RuntimeConfig) = m.initial
	return nil
}
func (m *logPolicyManager) Subscribe(key string, _ any, observer config.Observer, _ ...any) (func(), error) {
	if m.subscribeErr != nil {
		return nil, m.subscribeErr
	}
	m.callback = observer
	return func() { m.cancelled = true }, nil
}

func TestLogBootstrapPolicyFailureBoundaries(t *testing.T) {
	logger, cleanup, err := testlog.New(bootstrapConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, tc := range []struct {
		name      string
		manager   *logPolicyManager
		cancelled bool
	}{
		{name: "load fails", manager: &logPolicyManager{loadErr: fmt.Errorf("load failed")}},
		{name: "subscribe fails", manager: &logPolicyManager{subscribeErr: fmt.Errorf("subscribe failed")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cancel, err := bootstrap.NewLogBootstrap(app.NewSpec(), tc.manager, logger)
			if err == nil || cancel != nil {
				t.Fatal("invalid initial policy accepted")
			}
			if tc.manager.cancelled != tc.cancelled {
				t.Fatal("subscription cleanup mismatch")
			}
		})
	}
}

func TestLogBootstrapFailurePreservesPolicy(t *testing.T) {
	cfg := bootstrapConfig()
	cfg.Level = kratoslog.LevelDebug
	cfg.File.Path = filepath.Join(t.TempDir(), "bootstrap.log")
	cfg.File.Disable = false
	cfg.File.Rotating.Disable = true
	logger, cleanup, err := testlog.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	policy := &foundationlog.RuntimeConfig{File: &foundationlog.FilePolicy{Level: proto.String("debug")}}
	if err := foundationlog.ApplyRuntimeConfig(policy); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := foundationlog.ApplyRuntimeConfig(&foundationlog.RuntimeConfig{}); err != nil {
			t.Error(err)
		}
	}()
	logger.Debug("before-bootstrap")
	manager := &logPolicyManager{subscribeErr: errors.New("subscription failed")}
	spec := app.NewSpec()
	if _, _, err := bootstrap.NewLogBootstrap(spec, manager, logger); !errors.Is(err, manager.subscribeErr) {
		t.Fatalf("subscription error: %v", err)
	}
	logger.Debug("after-subscribe-error")

	// 目录不能作为日志文件。登记成功后准备输出失败也必须撤销订阅，忽略在途回放。
	manager.subscribeErr = nil
	manager.initial.File = &foundationlog.FilePolicy{Path: proto.String(t.TempDir())}
	if _, _, err := bootstrap.NewLogBootstrap(spec, manager, logger); err == nil || !manager.cancelled {
		t.Fatalf("apply failure: err=%v cancelled=%v", err, manager.cancelled)
	}
	manager.callback("log", &foundationlog.RuntimeConfig{}, nil)
	logger.Debug("after-apply-error")
	body, err := os.ReadFile(cfg.File.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"before-bootstrap", "after-subscribe-error", "after-apply-error"} {
		if !strings.Contains(string(body), msg) {
			t.Errorf("previous policy lost: missing %q", msg)
		}
	}
}

func TestLogBootstrapRejectsUpdateAndRestoresDefaults(t *testing.T) {
	cfg := bootstrapConfig()
	cfg.File.Path = filepath.Join(t.TempDir(), "updates.log")
	cfg.File.Disable = false
	cfg.File.Level = kratoslog.LevelDebug
	cfg.File.Rotating.Disable = true
	cfg.Level = kratoslog.LevelDebug
	cfg.File.Level = kratoslog.LevelInfo
	logger, release, err := testlog.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	manager := &logPolicyManager{}
	_, cancel, err := bootstrap.NewLogBootstrap(app.NewSpec(), manager, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	manager.callback("log", &foundationlog.RuntimeConfig{File: &foundationlog.FilePolicy{Level: proto.String("debug")}}, nil)
	manager.callback("log", &foundationlog.RuntimeConfig{File: &foundationlog.FilePolicy{Level: proto.String("invalid")}}, nil)
	logger.Debug("previous-policy")
	manager.callback("log", nil, fmt.Errorf("source failed"))
	logger.Debug("source-failure-kept-policy")
	manager.callback("log", &foundationlog.RuntimeConfig{}, nil)
	logger.Debug("deleted-policy-hidden")
	cancel()
	if !manager.cancelled {
		t.Fatal("cleanup did not cancel subscription")
	}
	body, err := os.ReadFile(cfg.File.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "previous-policy") || !strings.Contains(string(body), "source-failure-kept-policy") || strings.Contains(string(body), "deleted-policy-hidden") {
		t.Fatalf("policy transition logs=%s", body)
	}
}

func TestBootstrapAddsTraceAndSpanFieldsPreservingGlobalServiceName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	config := testlog.Config{
		Level:       kratoslog.LevelInfo,
		FilterEmpty: false,
		TimeFormat:  time.RFC3339,
		Std: testlog.OutputConfig{
			Disable: true,
			Level:   kratoslog.LevelInfo,
		},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: kratoslog.LevelInfo},
			Path:         path,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	}
	shared, cleanup, err := testlog.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	foundationlog.RegisterFields(foundationlog.ServiceNameKey, "existing-service")
	got, err := bootstrap.NewTracingBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	if got != (bootstrap.TracingBootstrap{}) {
		t.Fatalf("bootstrap = %#v, want zero value", got)
	}
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanID:  trace.SpanID{17, 18, 19, 20, 21, 22, 23, 24},
	})
	ctx := trace.ContextWithSpanContext(context.Background(), spanContext)
	logger := shared.WithContext(ctx)
	if err := logger.Log(kratoslog.LevelInfo, "event", "traced"); err != nil {
		t.Fatal(err)
	}
	cleanup()

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := string(written)
	for _, field := range []string{
		"trace.id=0102030405060708090a0b0c0d0e0f10",
		"span.id=1112131415161718",
	} {
		if !strings.Contains(line, field) {
			t.Fatalf("log line lacks %q: %s", field, line)
		}
	}
	if !strings.Contains(line, foundationlog.ServiceNameKey+"=existing-service") {
		t.Fatalf("tracing bootstrap changed service.name: %s", line)
	}
}

type integrationAppInfo struct{}

func (integrationAppInfo) ID() string                  { return "orders-1" }
func (integrationAppInfo) Name() string                { return "orders" }
func (integrationAppInfo) Version() string             { return "v1.2.3" }
func (integrationAppInfo) Metadata() map[string]string { return nil }

func TestAppInfoAndTracingLogContributionsComposeInEitherOrder(t *testing.T) {
	tests := []struct {
		name  string
		apply func(*app.Spec, foundationlog.Logger) error
	}{
		{
			name: "appinfo then tracing",
			apply: func(spec *app.Spec, shared foundationlog.Logger) error {
				bootstrap.NewAppInfoBootstrap(spec, integrationAppInfo{})
				_, err := bootstrap.NewTracingBootstrap()
				return err
			},
		},
		{
			name: "tracing then appinfo",
			apply: func(spec *app.Spec, shared foundationlog.Logger) error {
				if _, err := bootstrap.NewTracingBootstrap(); err != nil {
					return err
				}
				bootstrap.NewAppInfoBootstrap(spec, integrationAppInfo{})
				return nil
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			shared, cleanup, err := testlog.New(integrationLogConfig(path))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			if err := test.apply(app.NewSpec(), shared); err != nil {
				t.Fatal(err)
			}

			spanContext := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID: trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
				SpanID:  trace.SpanID{17, 18, 19, 20, 21, 22, 23, 24},
			})
			ctx := trace.ContextWithSpanContext(context.Background(), spanContext)
			if err := shared.WithContext(ctx).Log(
				kratoslog.LevelInfo,
				"event", "composed",
			); err != nil {
				t.Fatal(err)
			}
			cleanup()

			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			line := string(written)
			for _, field := range []string{
				"service.id=orders-1",
				"service.name=orders",
				"service.version=v1.2.3",
				"trace.id=0102030405060708090a0b0c0d0e0f10",
				"span.id=1112131415161718",
			} {
				if !strings.Contains(line, field) {
					t.Fatalf("log line lacks %q: %s", field, line)
				}
			}
		})
	}
}

func integrationLogConfig(path string) testlog.Config {
	return testlog.Config{
		Level:       kratoslog.LevelInfo,
		FilterEmpty: false,
		TimeFormat:  time.RFC3339,
		Std: testlog.OutputConfig{
			Disable: true,
			Level:   kratoslog.LevelInfo,
		},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: kratoslog.LevelInfo},
			Path:         path,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	}
}

// app_ready 跟随应用就绪：构造后为 0，启动后钩子完成后为 1，停止请求后立即回到 0。
func TestMetricsBootstrapReportsApplicationReadiness(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	spec := app.NewSpec()
	spec.RegisterAppInfo(appinfo.New("ready-metric"))
	spec.RegisterLogger(kratoslog.NewStdLogger(io.Discard))
	spec.AddSignals(syscall.SIGUSR2)
	logger, release, err := testlog.New(bootstrapConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if _, err := bootstrap.NewMetricsBootstrap(spec, provider.Meter("test"), nil, logger); err != nil {
		t.Fatal(err)
	}
	readyValue := func() int64 {
		t.Helper()
		var collected metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &collected); err != nil {
			t.Fatal(err)
		}
		for _, scope := range collected.ScopeMetrics {
			for _, item := range scope.Metrics {
				if gauge, ok := item.Data.(metricdata.Gauge[int64]); ok && item.Name == "app_ready" && len(gauge.DataPoints) == 1 {
					return gauge.DataPoints[0].Value
				}
			}
		}
		t.Fatal("app_ready not reported")
		return -1
	}
	if got := readyValue(); got != 0 {
		t.Fatalf("app_ready before run = %d", got)
	}
	unblock := make(chan struct{})
	spec.RegisterRuntime(blockingTestRuntime{release: unblock})
	config := &config_pb.App{RegistrarTimeout: durationpb.New(time.Second), StopTimeout: durationpb.New(time.Second)}
	manager := testconfig.New(t, "app", config)
	policy, cleanup, err := app.NewStopPolicy(config, manager, kratoslog.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	application, err := app.NewApp(context.Background(), spec, config, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- application.Run() }()
	deadline := time.Now().Add(5 * time.Second)
	for !spec.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("application never became ready")
		}
		time.Sleep(time.Millisecond)
	}
	if got := readyValue(); got != 1 {
		t.Fatalf("app_ready while running = %d", got)
	}
	if err := application.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := readyValue(); got != 0 {
		t.Fatalf("app_ready after Stop = %d", got)
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// 推送在全部 Runtime 退出后的停止后钩子中执行；成功或失败的应用都会推送，推送失败只记 WARN，不改变 Run 结果。
func TestMetricsBootstrapPushesOnFinish(t *testing.T) {
	runtimeFailure := errors.New("job failed")
	tests := []struct {
		name       string
		status     int
		runtimeErr error
		wantRunErr error
		wantEvent  string
	}{
		{"success pushed", http.StatusOK, app.ErrStopRequested, nil, "metrics.push.completed"},
		{"failure pushed", http.StatusOK, runtimeFailure, runtimeFailure, "metrics.push.completed"},
		{"push rejected keeps success", http.StatusInternalServerError, app.ErrStopRequested, nil, "metrics.push.failed"},
		{"push rejected keeps failure", http.StatusInternalServerError, runtimeFailure, runtimeFailure, "metrics.push.failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pushed := make(chan string, 1)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				pushed <- r.Method + " " + r.URL.Path + " " + string(body)
				w.WriteHeader(tt.status)
			}))
			t.Cleanup(gateway.Close)

			info := appinfo.New("push-test")
			provider, cleanupProvider, err := metrics.NewProvider(info)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanupProvider)
			pusher, err := metrics.NewPusher(testconfig.New(t, "metrics", &config_pb.Metrics{Push: &config_pb.Push{Url: proto.String(gateway.URL)}}), provider, info)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "push.log")
			logger, release, err := testlog.New(integrationLogConfig(path))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)

			spec := app.NewSpec()
			spec.RegisterAppInfo(info)
			spec.RegisterLogger(logger)
			spec.AddSignals(syscall.SIGUSR2)
			if _, err := bootstrap.NewMetricsBootstrap(spec, metrics.NewMetrics(provider, info), pusher, logger); err != nil {
				t.Fatal(err)
			}
			spec.RegisterRuntime(returningTestRuntime{err: tt.runtimeErr})
			config := &config_pb.App{RegistrarTimeout: durationpb.New(time.Second), StopTimeout: durationpb.New(time.Second)}
			policy, cleanupPolicy, err := app.NewStopPolicy(config, testconfig.New(t, "app", config), logger)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanupPolicy)
			application, err := app.NewApp(context.Background(), spec, config, policy, nil)
			if err != nil {
				t.Fatal(err)
			}

			err = application.Run()
			if tt.wantRunErr == nil && err != nil || tt.wantRunErr != nil && !errors.Is(err, tt.wantRunErr) {
				t.Fatalf("Run() = %v, want %v", err, tt.wantRunErr)
			}
			select {
			case request := <-pushed:
				if !strings.HasPrefix(request, "PUT /metrics/job/"+info.Name()+" ") || !strings.Contains(request, "app_ready") {
					t.Fatalf("unexpected push %.120q", request)
				}
			default:
				t.Fatal("metrics were not pushed before Run returned")
			}
			release()
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(content), "event="+tt.wantEvent) || !strings.Contains(string(content), "module=metrics") {
				t.Fatalf("push log missing %s:\n%s", tt.wantEvent, content)
			}
		})
	}
}

// returningTestRuntime 的 Start 立即返回给定结果，模拟一次性任务完成或失败。
type returningTestRuntime struct{ err error }

func (r returningTestRuntime) Start(context.Context) error { return r.err }
func (returningTestRuntime) Stop(context.Context) error    { return nil }

type blockingTestRuntime struct{ release <-chan struct{} }

func (r blockingTestRuntime) Start(context.Context) error { <-r.release; return nil }
func (blockingTestRuntime) Stop(context.Context) error    { return nil }

// Metrics Bootstrap 把 panic 恢复与配置拒绝日志计入 log_events_total{event}。
func TestMetricsBootstrapCountsAlertableLogEvents(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	t.Cleanup(func() { foundationlog.SetEventCounter(nil) })
	spec := app.NewSpec()
	logger, release, err := testlog.New(bootstrapConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if _, err := bootstrap.NewMetricsBootstrap(spec, provider.Meter("test"), nil, logger); err != nil {
		t.Fatal(err)
	}
	logger.With("event", "client.config.rejected").Warn("client config rejected; keeping previous")
	logger.With("event", "client.config.rejected").Warn("client config rejected; keeping previous")
	logger.With("event", "server.request.panic.recovered").Error("request panic recovered")
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &collected); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, item := range scope.Metrics {
			if sum, ok := item.Data.(metricdata.Sum[int64]); ok && item.Name == "log_events_total" {
				for _, point := range sum.DataPoints {
					event, _ := point.Attributes.Value("event")
					counts[event.AsString()] += point.Value
				}
			}
		}
	}
	if counts["client.config.rejected"] != 2 || counts["server.request.panic.recovered"] != 1 || len(counts) != 2 {
		t.Fatalf("log_events_total = %v", counts)
	}
}
