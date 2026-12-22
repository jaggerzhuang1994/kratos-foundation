package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	kratostracing "github.com/go-kratos/kratos/v2/middleware/tracing"
	databasequeue "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/queue/database"
	queuegorm "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/queue/database/gorm"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	foundationlog "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/queue"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestGORMLoggerWritesStructuredQueries(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	g := newGORMLogger(base, &config_pb.GormLogger{
		Level:         config_pb.GormLogger_INFO.Enum(),
		SlowThreshold: durationpb.New(time.Second),
	})
	ctx := foundationlog.WithKv(context.Background(), "request.id", "request-1")
	g.Trace(
		ctx,
		time.Now().Add(-time.Millisecond),
		func() (string, int64) { return "SELECT * FROM users", 2 },
		nil,
	)

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(written)
	for _, fragment := range []string{
		"INFO ",
		"event=database.gorm.query",
		"duration=",
		"rows=2",
		"sql=SELECT * FROM users",
		"request.id=request-1",
	} {
		if !strings.Contains(content, fragment) {
			t.Errorf("GORM log lacks %q: %s", fragment, content)
		}
	}
	if strings.Contains(content, "[rows:2]") || strings.Contains(content, "msg=") {
		t.Fatalf("GORM log still contains legacy text formatting: %s", content)
	}
}

func TestGORMRequestDebugModuleAndFingerprint(t *testing.T) {
	t.Run("warn policy", testGORMRequestDebugModuleAndFingerprint)
	// 上一用例的模块策略不能改变随后构造的 Logger。
	base, path := newDatabaseFileLogger(t)
	base.WithModule("database/gorm").Info("ordinary query")
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "ordinary query") {
		t.Fatalf("module policy leaked after cleanup: %s, err=%v", data, err)
	}
}

func setGORMLogLevel(t testing.TB, level string) {
	t.Helper()
	if err := foundationlog.ApplyRuntimeConfig(&foundationlog.RuntimeConfig{Modules: []foundationlog.ModulePolicy{
		{Module: "database/gorm", Level: &level},
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := foundationlog.ApplyRuntimeConfig(&foundationlog.RuntimeConfig{}); err != nil {
			t.Error(err)
		}
	})
}

func testGORMRequestDebugModuleAndFingerprint(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	setGORMLogLevel(t, "warn")
	g := newGORMLogger(base.WithModule("database/gorm"), &config_pb.GormLogger{
		Level: config_pb.GormLogger_INFO.Enum(), SlowThreshold: durationpb.New(200 * time.Millisecond), ParameterizedQueries: proto.Bool(true),
	})
	query := func() (string, int64) { return "SELECT * FROM users WHERE email = ?", 1 }
	ctx := t.Context()
	g.Trace(ctx, time.Now(), query, nil)
	g.Trace(request.WithDebug(ctx), time.Now(), query, nil)
	g.Trace(ctx, time.Now().Add(-time.Second), query, nil)
	g.Trace(ctx, time.Now(), query, errors.New("database error"))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "INFO ") || strings.Contains(lines[0], "sql.fingerprint") ||
		!strings.HasPrefix(lines[1], "WARN ") || !strings.HasPrefix(lines[2], "ERROR ") {
		t.Fatalf("query levels: %s", data)
	}
	_, slow, found := strings.Cut(lines[1], "sql.fingerprint=")
	_, failed, _ := strings.Cut(lines[2], "sql.fingerprint=")
	if !found || len(slow) < 24 || !strings.HasPrefix(failed, slow[:24]) {
		t.Fatalf("fingerprints: %s", data)
	}
}

func TestGORMScanRespectsConnectionParameters(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	base, path := newDatabaseFileLogger(t)
	conf := &config_pb.Database{
		Default: proto.String("main"),
		Gorm:    &config_pb.Gorm{Logger: &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum()}},
		Connections: map[string]*config_pb.DBConnection{
			"main": {Driver: proto.String("sqlite3"), Dsn: ":memory:"},
			"plain": {Driver: proto.String("sqlite3"), Dsn: ":memory:", Gorm: &config_pb.Gorm{
				Logger: &config_pb.GormLogger{ParameterizedQueries: proto.Bool(false)},
			}},
		},
		Metrics: &config_pb.GormMetrics{Disable: proto.Bool(true)},
	}
	driver := new(recordingSQLiteDriver)
	m, cleanup, err := newManagerWithDrivers(base, testconfig.New(t, "database", conf), managerTestAppInfo{},
		newManagerTracingProvider(true), newManagerMetricsProvider(), map[string]DriverFactory{"sqlite3": driver.open})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	// 交替使用两个连接，Scan 的临时日志记录器不能改变其他连接的参数策略。
	for i, name := range []string{"main", "plain", "main"} {
		db := m.Connection(UseConnection(t.Context(), name))
		var got string
		value := fmt.Sprintf("scan-input-%s-%d", name, i)
		if err := db.Raw("SELECT ?", value).Scan(&got).Error; err != nil || got != value {
			t.Fatalf("Scan returned %q, err=%v", got, err)
		}
		if err := db.Table("missing_table").Where("email = ?", value).Scan(&got).Error; err == nil || !strings.Contains(err.Error(), "no such table") {
			t.Fatalf("expected missing table, got %v", err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	logs := string(data)
	// 两次失败的绑定值不同，指纹都应来自 SELECT * FROM `missing_table` WHERE email = ?。
	if strings.Contains(logs, "scan-input-main") || strings.Count(logs, "scan-input-plain") != 2 ||
		strings.Count(logs, "sql=SELECT ?") != 2 || strings.Count(logs, "sql.fingerprint=") != 2 ||
		strings.Count(logs, "sql.fingerprint=15327938a06cc527dd4d9f99") != 2 {
		t.Fatalf("Scan ignored per-connection parameterization: %s", logs)
	}
}

func TestGORMFingerprintUsesBoundTemplate(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("parameterized=%t", enabled), func(t *testing.T) {
			base, path := newDatabaseFileLogger(t)
			g := newGORMLogger(base, &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum(), ParameterizedQueries: proto.Bool(enabled)})
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{Logger: g})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := raw.Close(); err != nil {
					t.Error(err)
				}
			})
			for i, field := range []string{"label", "label", "other"} {
				err = db.WithContext(t.Context()).Exec("UPDATE missing_table SET "+field+" = ?", fmt.Sprintf("fixture-%d", i)).Error
				if err == nil || !strings.Contains(err.Error(), "no such table") {
					t.Fatalf("expected missing table: %v", err)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := string(data)
			// 两个模板各自的 SHA-256 前 12 字节，同一模板的绑定值不同。
			if enabled {
				if strings.Contains(lines, "fixture-") || strings.Count(lines, "sql.fingerprint=4e1ebe85640521a7f58b9efa") != 2 || strings.Count(lines, "sql.fingerprint=182920405ae6a4f91d5b655e") != 1 {
					t.Fatalf("unexpected template fingerprints: %s", lines)
				}
			} else if strings.Contains(lines, "sql.fingerprint=") || !strings.Contains(lines, "fixture-") {
				t.Fatalf("unexpected unparameterized query: %s", lines)
			}
		})
	}
}

func BenchmarkGORMQueryLogPolicy(b *testing.B) {
	for _, tc := range []struct {
		name, level string
		selected    bool
	}{
		{"all", "info", false}, {"filtered", "warn", false}, {"selected", "warn", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			base, path := newDatabaseFileLogger(b)
			setGORMLogLevel(b, tc.level)
			g := newGORMLogger(base.WithModule("database/gorm"), &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum(), ParameterizedQueries: proto.Bool(true)})
			ctx := b.Context()
			if tc.selected {
				ctx = request.WithDebug(ctx)
			}
			for b.Loop() {
				g.Trace(ctx, time.Now(), func() (string, int64) { return "SELECT count(*) FROM notifications WHERE user_id = ? AND state = ?", 1 }, nil)
			}
			size, err := os.Stat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				b.Fatal(err)
			}
			var bytes int64
			if size != nil {
				bytes = size.Size()
			}
			b.ReportMetric(float64(bytes)/float64(b.N), "log-B/op")
		})
	}
}

func TestGORMQueueQueriesUseDebugSessions(t *testing.T) {
	for _, minimum := range []kratoslog.Level{kratoslog.LevelDebug, kratoslog.LevelInfo} {
		t.Run(minimum.String(), func(t *testing.T) {
			base, path := newDatabaseFileLogger(t)
			g := newGORMLogger(base.WithLevel(minimum), &config_pb.GormLogger{
				Level:                     config_pb.GormLogger_INFO.Enum(),
				IgnoreRecordNotFoundError: proto.Bool(true),
				ParameterizedQueries:      proto.Bool(true),
			})
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "queue.db")), &gorm.Config{Logger: g})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := sqlDB.Close(); err != nil {
					t.Error(err)
				}
			})
			ctx := context.Background()
			repo, err := queuegorm.NewSimpleRepo(ctx, &manager{db: db}, queuegorm.SimpleConfig{Table: "debug_queue_tasks"})
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1700000000, 0).UTC()
			emptyCtx := foundationlog.WithKv(ctx, "request.id", "empty-poll")
			if record, err := repo.Claim(emptyCtx, now, now.Add(time.Hour), "lease-secret"); err != nil || record != nil {
				t.Fatalf("empty poll: %+v %v", record, err)
			}
			if err := repo.Insert(ctx, &databasequeue.TaskRecord{Task: queue.Task{ID: "task-secret", MessageVersion: "test", AvailableAt: now}}); err != nil {
				t.Fatal(err)
			}
			pollCtx := foundationlog.WithKv(ctx, "request.id", "poll-1")
			if record, err := repo.Claim(pollCtx, now, now.Add(time.Hour), "lease-secret"); err != nil || record == nil {
				t.Fatalf("claim task: %+v %v", record, err)
			}
			if err := db.WithContext(foundationlog.WithKv(ctx, "request.id", "business-1")).Exec("SELECT 1").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Migrator().DropTable("debug_queue_tasks"); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.Claim(foundationlog.WithKv(ctx, "request.id", "poll-error"), now, now.Add(time.Hour), "lease-secret"); err == nil {
				t.Fatal("missing table accepted")
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			content := string(written)
			var claimed, business, failed bool
			for _, line := range strings.Split(content, "\n") {
				switch {
				case strings.Contains(line, "request.id=empty-poll"):
					t.Errorf("unexpected empty poll log: %s", line)
				case strings.Contains(line, "request.id=poll-1"):
					if !strings.HasPrefix(line, "DEBUG ") || !strings.Contains(line, "event=database.gorm.query") || !strings.Contains(line, "sql=") || !strings.Contains(line, "?") {
						t.Errorf("queue query log = %s", line)
					}
					if strings.Contains(line, "sql=SELECT") && strings.Contains(line, "rows=1") && strings.Contains(line, "caller=gorm/reservation.go:") {
						claimed = true
					}
				case strings.Contains(line, "request.id=business-1"):
					business = strings.HasPrefix(line, "INFO ") && strings.Contains(line, "sql=SELECT 1")
				case strings.Contains(line, "request.id=poll-error"):
					failed = strings.HasPrefix(line, "ERROR ") && strings.Contains(line, "err=")
				}
			}
			if claimed != (minimum == kratoslog.LevelDebug) || !business || !failed {
				t.Fatalf("claimed=%t business=%t failed=%t: %s", claimed, business, failed, content)
			}
			if strings.Contains(content, "task-secret") || strings.Contains(content, "lease-secret") {
				t.Fatalf("query parameters leaked: %s", content)
			}
		})
	}
}

func TestGORMQueuePollOnlySkipsNormalEmptyResults(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	g := newGORMLogger(base, &config_pb.GormLogger{
		Level:                     config_pb.GormLogger_INFO.Enum(),
		ParameterizedQueries:      proto.Bool(true),
		SlowThreshold:             durationpb.New(time.Second),
		IgnoreRecordNotFoundError: proto.Bool(false),
	}).(*gormLogger)
	queue := g.WithDebugQueries().(*gormLogger)
	poll := queue.WithQueuePoll()
	for _, tc := range []struct {
		name   string
		logger gormlogger.Interface
		rows   int64
		err    error
		slow   bool
		want   string
	}{
		{name: "empty pluck", logger: poll},
		{name: "empty take", logger: poll, err: gorm.ErrRecordNotFound},
		{name: "slow empty pluck", logger: poll, slow: true, want: "WARN"},
		{name: "slow empty take", logger: poll, err: gorm.ErrRecordNotFound, slow: true, want: "WARN"},
		{name: "failed poll", logger: poll, err: errors.New("query failed"), want: "ERROR"},
		{name: "unknown rows", logger: poll, rows: -1, want: "DEBUG"},
		{name: "other queue query", logger: queue, want: "DEBUG"},
		{name: "business query", logger: g, want: "INFO"},
		{name: "business not found", logger: g, err: gorm.ErrRecordNotFound, want: "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			begin := time.Now()
			if tc.slow {
				begin = begin.Add(-2 * time.Second)
			}
			tc.logger.Trace(t.Context(), begin, func() (string, int64) { return "SELECT 1", tc.rows }, tc.err)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			line := string(data[before.Size():])
			level, _, _ := strings.Cut(line, " ")
			if level != tc.want {
				t.Fatalf("want level %q, got %q", tc.want, line)
			}
			wantFingerprint := tc.want == "WARN" || tc.want == "ERROR"
			if strings.Contains(line, "sql.fingerprint=") != wantFingerprint {
				t.Errorf("want fingerprint=%t, got %q", wantFingerprint, line)
			}
		})
	}
}

func TestGORMLoggerCorrelatesQueriesWithActiveSpan(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	base = base.With(
		foundationlog.TraceIDKey, kratostracing.TraceID(),
		foundationlog.SpanIDKey, kratostracing.SpanID(),
	)
	g := newGORMLogger(base, &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum()})
	provider := tracesdk.NewTracerProvider()
	ctx, span := provider.Tracer("gorm-log-test").Start(context.Background(), "request")
	spanContext := span.SpanContext()
	defer span.End()
	g.Trace(ctx, time.Now(), func() (string, int64) { return "SELECT 1", 1 }, nil)

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{
		"trace.id=" + spanContext.TraceID().String(),
		"span.id=" + spanContext.SpanID().String(),
	} {
		if !strings.Contains(string(written), fragment) {
			t.Errorf("GORM query log lacks %q: %s", fragment, written)
		}
	}
}

func TestGORMLoggerDoesNotInventTraceForBackgroundQuery(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	base = base.With(
		foundationlog.TraceIDKey, kratostracing.TraceID(),
		foundationlog.SpanIDKey, kratostracing.SpanID(),
	)
	g := newGORMLogger(base, &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum()})
	g.Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT 1", 1 }, nil)

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range strings.Fields(string(written)) {
		if (strings.HasPrefix(field, "trace.id=") && field != "trace.id=") ||
			(strings.HasPrefix(field, "span.id=") && field != "span.id=") {
			t.Fatalf("background query log contains synthetic trace value %q: %s", field, written)
		}
	}
}

func TestGORMLoggerWritesStructuredSlowAndFailedQueries(t *testing.T) {
	for _, test := range []struct {
		name     string
		config   *config_pb.GormLogger
		begin    time.Time
		err      error
		contains []string
	}{
		{
			name: "slow query",
			config: &config_pb.GormLogger{
				Level:         config_pb.GormLogger_WARN.Enum(),
				SlowThreshold: durationpb.New(time.Millisecond),
			},
			begin:    time.Now().Add(-time.Second),
			contains: []string{"WARN ", "event=database.gorm.query", "slow_threshold=1ms", "rows=3", "sql=SELECT slow"},
		},
		{
			name: "failed query",
			config: &config_pb.GormLogger{
				Level: config_pb.GormLogger_ERROR.Enum(),
			},
			begin:    time.Now(),
			err:      errors.New("driver failed"),
			contains: []string{"ERROR ", "event=database.gorm.query", "err=driver failed", "rows=3", "sql=SELECT failed"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, path := newDatabaseFileLogger(t)
			g := newGORMLogger(base, test.config)
			for _, logger := range []gormlogger.Interface{g, g.(*gormLogger).WithDebugQueries()} {
				logger.Trace(
					context.Background(),
					test.begin,
					func() (string, int64) { return "SELECT " + strings.Split(test.name, " ")[0], 3 },
					test.err,
				)
			}

			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, fragment := range test.contains {
				if strings.Count(string(written), fragment) != 2 {
					t.Errorf("original and derived GORM logs must both contain %q: %s", fragment, written)
				}
			}
		})
	}
}

// 调用方取消导致的查询中止不是数据库故障：降为 Info；超时、其他错误，以及 Context 未取消时的同名错误仍为 Error。
func TestGORMLoggerDowngradesCallerCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, release := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer release()
	for _, test := range []struct {
		name  string
		ctx   context.Context
		err   error
		level string
	}{
		{"caller canceled", canceled, context.Canceled, "INFO "},
		{"wrapped cancellation", canceled, fmt.Errorf("query rows: %w", context.Canceled), "INFO "},
		{"deadline exceeded", expired, context.DeadlineExceeded, "ERROR "},
		{"driver failure on canceled context", canceled, errors.New("driver failed"), "ERROR "},
		{"cancellation error on live context", context.Background(), context.Canceled, "ERROR "},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, path := newDatabaseFileLogger(t)
			g := newGORMLogger(base, &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum()})
			g.Trace(test.ctx, time.Now(), func() (string, int64) { return "SELECT 1", 0 }, test.err)
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(written), test.level) || !strings.Contains(string(written), "err=") {
				t.Fatalf("want %squery log with err: %s", test.level, written)
			}
		})
	}
}

func TestGORMLoggerIgnoresConfiguredRecordNotFound(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	g := newGORMLogger(base, &config_pb.GormLogger{
		Level:                     config_pb.GormLogger_ERROR.Enum(),
		IgnoreRecordNotFoundError: proto.Bool(true),
	})
	for _, logger := range []gormlogger.Interface{g, g.(*gormLogger).WithDebugQueries()} {
		logger.Trace(
			context.Background(),
			time.Now(),
			func() (string, int64) { return "SELECT missing", 0 },
			gorm.ErrRecordNotFound,
		)
	}

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 0 {
		t.Fatalf("ignored record-not-found log = %s", written)
	}
}

func TestGORMLoggerSupportsLogModeAndMessages(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	g := newGORMLogger(base, &config_pb.GormLogger{Level: config_pb.GormLogger_SILENT.Enum()})
	active := g.(*gormLogger).WithDebugQueries().LogMode(gormlogger.Info)
	active.Info(context.Background(), "info %s\n", "message")
	active.Warn(context.Background(), "warn %s", "message")
	active.Error(context.Background(), "error %s", "message")

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{
		"INFO ", "msg=info message",
		"WARN ", "msg=warn message",
		"ERROR ", "msg=error message",
	} {
		if !strings.Contains(string(written), fragment) {
			t.Errorf("GORM message log lacks %q: %s", fragment, written)
		}
	}
	if lines := strings.Count(string(written), "\n"); lines != 3 {
		t.Fatalf("GORM message logs contain embedded newlines: %q", written)
	}
}

func TestGORMLoggerDebugQueriesRespectLogMode(t *testing.T) {
	for _, level := range []gormlogger.LogLevel{gormlogger.Silent, gormlogger.Error, gormlogger.Warn, gormlogger.Info} {
		t.Run(fmt.Sprint(level), func(t *testing.T) {
			base, path := newDatabaseFileLogger(t)
			g := newGORMLogger(base, &config_pb.GormLogger{Level: config_pb.GormLogger_SILENT.Enum()}).(*gormLogger)
			for _, logger := range []gormlogger.Interface{
				g.WithDebugQueries().LogMode(level),
				g.LogMode(level).(*gormLogger).WithDebugQueries(),
			} {
				logger.Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT normal", 1 }, nil)
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if level == gormlogger.Info {
				want = 2
			}
			if strings.Count(string(written), "DEBUG ") != want || strings.Count(string(written), "\n") != want {
				t.Fatalf("normal SQL logs at GORM level %d: %s", level, written)
			}
		})
	}
}

func TestGORMLoggerFiltersParameters(t *testing.T) {
	for _, test := range []struct {
		name          string
		parameterized bool
		wantParams    int
	}{
		{name: "retain parameters", parameterized: false, wantParams: 2},
		{name: "hide parameters", parameterized: true, wantParams: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, _ := newDatabaseFileLogger(t)
			g := newGORMLogger(base, &config_pb.GormLogger{
				ParameterizedQueries: proto.Bool(test.parameterized),
			})
			for _, logger := range []gormlogger.Interface{g, g.(*gormLogger).WithDebugQueries().LogMode(gormlogger.Info)} {
				filter := logger.(gorm.ParamsFilter)
				sql, params := filter.ParamsFilter(context.Background(), "id IN (?, ?)", 1, 2)
				if sql != "id IN (?, ?)" || len(params) != test.wantParams {
					t.Fatalf("ParamsFilter() = (%q, %v), want unchanged SQL and %d params", sql, params, test.wantParams)
				}
			}
		})
	}
}

func TestGORMLogHandlerPreservesDerivedAttributes(t *testing.T) {
	base, path := newDatabaseFileLogger(t)
	handler := &gormLogHandler{logger: base}
	slog.New(handler).
		With("connection", "primary").
		WithGroup("scope").
		InfoContext(context.Background(), "configured", "queue", "jpush")

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{
		"msg=configured",
		"connection=primary",
		"scope.queue=jpush",
	} {
		if !strings.Contains(string(written), fragment) {
			t.Errorf("derived slog log lacks %q: %s", fragment, written)
		}
	}
}

func newDatabaseFileLogger(t testing.TB) (foundationlog.Logger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "database.log")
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

func TestMergeGORMConfigSlowThresholdReplacesDuration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		base     time.Duration
		override *durationpb.Duration
		want     time.Duration
	}{
		{"inherit", time.Second, nil, time.Second},
		{"replace_seconds", 1500 * time.Millisecond, durationpb.New(2 * time.Second), 2 * time.Second},
		{"replace_nanos", time.Second, durationpb.New(50 * time.Millisecond), 50 * time.Millisecond},
		{"disable", time.Second, durationpb.New(0), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &config_pb.Gorm{Logger: &config_pb.GormLogger{SlowThreshold: durationpb.New(tc.base)}}
			override := &config_pb.Gorm{Logger: &config_pb.GormLogger{SlowThreshold: tc.override}}
			got := mergeGORMConfig(base, override)
			if got.GetLogger().GetSlowThreshold().AsDuration() != tc.want {
				t.Fatalf("threshold=%v, want %v", got.GetLogger().GetSlowThreshold(), tc.want)
			}
			// 合并产物须独立拥有 Duration，不能修改传入配置快照。
			got.Logger.SlowThreshold.Seconds = 99
			if base.Logger.SlowThreshold.AsDuration() != tc.base {
				t.Fatal("base was mutated")
			}
			if tc.override != nil && tc.override.AsDuration() != tc.want {
				t.Fatal("override was mutated")
			}
		})
	}
}

func TestGORMCallerUsesQuerySource(t *testing.T) {
	l, path := newDatabaseFileLogger(t)
	g := newGORMLogger(l, &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum(), SlowThreshold: durationpb.New(time.Millisecond)})
	_, _, line, _ := runtime.Caller(0)
	g.Trace(context.Background(), time.Now().Add(-time.Second), func() (string, int64) { return "SELECT 1", 1 }, nil)
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("caller=database/gorm_config_test.go:%d", line+1); !strings.Contains(string(written), want) {
		t.Fatalf("want %s in %s", want, written)
	}
}

func TestGORMCallerFromRealQuery(t *testing.T) {
	l, path := newDatabaseFileLogger(t)
	g := newGORMLogger(l, &config_pb.GormLogger{Level: config_pb.GormLogger_INFO.Enum()})
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "caller.db")), &gorm.Config{Logger: g})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Error(err)
		}
	})
	_, _, line, _ := runtime.Caller(0)
	result := db.Exec("SELECT 1")
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("caller=database/gorm_config_test.go:%d", line+1); !strings.Contains(string(written), want) {
		t.Fatalf("want %s in %s", want, written)
	}
}

func TestGORMLogCallerValidatesAndNormalizesSource(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   string
	}{
		{"", ""}, {"source", ""}, {"repo.go:x", ""}, {"repo.go:0", ""},
		{"/srv/service/repo.go:110", "service/repo.go:110"},
		{`C:\service\repo.go:110`, "service/repo.go:110"},
		{"repo.go:110", "repo.go:110"},
	} {
		if got := normalizeGORMLogCaller(tc.source); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.source, got, tc.want)
		}
	}
}
