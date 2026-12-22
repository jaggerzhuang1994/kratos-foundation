package database

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func newGORMConfig(conf *config_pb.Gorm, gormLogger gormlogger.Interface) *gorm.Config {
	result := &gorm.Config{}
	if conf.GetSkipDefaultTransaction() {
		result.SkipDefaultTransaction = conf.GetSkipDefaultTransaction()
	}
	if conf.GetDefaultTransactionTimeout() != nil {
		result.DefaultTransactionTimeout = conf.GetDefaultTransactionTimeout().AsDuration()
	}
	if conf.GetDefaultContextTimeout() != nil {
		result.DefaultContextTimeout = conf.GetDefaultContextTimeout().AsDuration()
	}
	if conf.GetFullSaveAssociations() {
		result.FullSaveAssociations = conf.GetFullSaveAssociations()
	}
	if conf.GetDisableAutomaticPing() {
		result.DisableAutomaticPing = conf.GetDisableAutomaticPing()
	}
	if conf.GetDisableForeignKeyConstraintWhenMigrating() {
		result.DisableForeignKeyConstraintWhenMigrating = conf.GetDisableForeignKeyConstraintWhenMigrating()
	}
	if conf.GetIgnoreRelationshipsWhenMigrating() {
		result.IgnoreRelationshipsWhenMigrating = conf.GetIgnoreRelationshipsWhenMigrating()
	}
	if conf.GetDisableNestedTransaction() {
		result.DisableNestedTransaction = conf.GetDisableNestedTransaction()
	}
	if conf.GetAllowGlobalUpdate() {
		result.AllowGlobalUpdate = conf.GetAllowGlobalUpdate()
	}
	if conf.GetQueryFields() {
		result.QueryFields = conf.GetQueryFields()
	}
	if conf.GetCreateBatchSize() != 0 {
		result.CreateBatchSize = int(conf.GetCreateBatchSize())
	}
	if conf.GetTranslateError() {
		result.TranslateError = conf.GetTranslateError()
	}
	if conf.GetPropagateUnscoped() {
		result.PropagateUnscoped = conf.GetPropagateUnscoped()
	}
	result.Logger = gormLogger
	return result
}

// MergeGORMConfig applies explicitly configured connection fields over global fields.
func mergeGORMConfig(base, override *config_pb.Gorm) *config_pb.Gorm {
	result := new(config_pb.Gorm)
	if base != nil {
		result = proto.Clone(base).(*config_pb.Gorm)
	}
	if override != nil {
		proto.Merge(result, override)
		// Duration 表示一个完整阈值，不能把覆盖值的秒/纳秒分别与全局值合并。
		// 显式 0s 也必须替换全局值，使当前连接可以关闭慢操作判断。
		if threshold := override.GetLogger().GetSlowThreshold(); threshold != nil {
			result.Logger.SlowThreshold = proto.Clone(threshold).(*durationpb.Duration)
		}
	}
	return result
}

type gormLogHandler struct {
	logger        log.Logger
	slowThreshold time.Duration
	debugQueries  bool
	queuePoll     bool
	parameterized bool
	fields        []any
	groups        []string
}

type gormLogger struct {
	gormlogger.Interface
	filter  gorm.ParamsFilter
	handler *gormLogHandler
	config  gormlogger.Config
}

// Scan 会为本次 Rows 调用创建临时 Recorder，在转给原 Logger 前就已展开参数。
// 只包装当前连接上的临时记录器，保留其 Trace，不改进程共享的 RecorderParamsFilter。
type parameterizedRecorder struct {
	gormlogger.Interface
}

func (parameterizedRecorder) ParamsFilter(_ context.Context, sql string, _ ...any) (string, []any) {
	return sql, nil
}

func filterScanParameters(tx *gorm.DB) {
	// GORM 的 Recorder 类型未导出。普通 Row/Rows 和自定义 Logger 继续使用原有过滤逻辑。
	if reflect.TypeOf(tx.Logger) == reflect.TypeOf(&gormlogger.Recorder) {
		cfg := *tx.Config
		cfg.Logger = parameterizedRecorder{tx.Logger}
		tx.Config = &cfg
	}
}

func newGORMLoggerWithHandler(handler *gormLogHandler, config gormlogger.Config) *gormLogger {
	logger := gormlogger.NewSlogLogger(slog.New(handler), config)
	return &gormLogger{Interface: logger, filter: logger.(gorm.ParamsFilter), handler: handler, config: config}
}

// ParamsFilter 沿用上游参数过滤，派生会话保留原有参数配置。
func (logger *gormLogger) ParamsFilter(ctx context.Context, sql string, params ...any) (string, []any) {
	return logger.filter.ParamsFilter(ctx, sql, params...)
}

// LogMode 调整独立会话的 GORM 日志生成级别，保留普通 SQL 的输出策略。
func (logger *gormLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	config := logger.config
	config.LogLevel = level
	return newGORMLoggerWithHandler(logger.handler, config)
}

// WithDebugQueries 返回普通 SQL 使用 DEBUG 的独立日志会话，保留慢查询和错误级别。
func (logger *gormLogger) WithDebugQueries() gormlogger.Interface {
	handler := *logger.handler
	handler.debugQueries = true
	return newGORMLoggerWithHandler(&handler, logger.config)
}

// WithQueuePoll 只用于领取候选任务。Take 查无记录与 Pluck 返回零行都表示正常空轮询。
func (logger *gormLogger) WithQueuePoll() gormlogger.Interface {
	handler := *logger.handler
	handler.queuePoll = true
	config := logger.config
	config.IgnoreRecordNotFoundError = true
	return newGORMLoggerWithHandler(&handler, config)
}

func newGORMLogger(base log.Logger, config *config_pb.GormLogger) gormlogger.Interface {
	level := gormlogger.Silent
	switch config.GetLevel() {
	case config_pb.GormLogger_INFO:
		level = gormlogger.Info
	case config_pb.GormLogger_WARN:
		level = gormlogger.Warn
	case config_pb.GormLogger_ERROR:
		level = gormlogger.Error
	}

	configValue := gormlogger.Config{
		SlowThreshold:             config.GetSlowThreshold().AsDuration(),
		IgnoreRecordNotFoundError: config.GetIgnoreRecordNotFoundError(),
		ParameterizedQueries:      config.GetParameterizedQueries(),
		LogLevel:                  level,
	}
	handler := &gormLogHandler{
		logger:        base,
		parameterized: configValue.ParameterizedQueries,
		slowThreshold: configValue.SlowThreshold,
	}
	// 复用 GORM 对日志级别、慢查询和参数过滤的判定，只在输出边界转换为 Foundation 结构化字段。
	return newGORMLoggerWithHandler(handler, configValue)
}

func (handler *gormLogHandler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (handler *gormLogHandler) Handle(ctx context.Context, record slog.Record) error {
	logger := handler.logger.WithContext(ctx)
	if caller := gormLogCaller(record.PC); caller != "" {
		logger = logger.With(log.CallerKey, caller)
	}

	attributes := make([]slog.Attr, 0, record.NumAttrs())
	record.Attrs(func(attribute slog.Attr) bool {
		attributes = append(attributes, attribute)
		return true
	})

	fields := append([]any(nil), handler.fields...)
	fields = appendGORMLogAttributes(fields, handler.groups, attributes, record.Message == "SQL executed")
	if record.Message == "SQL executed" {
		// GORM 已将慢查询和错误分到 WARN / ERROR。行数未知时不省略日志。
		if handler.queuePoll && record.Level == slog.LevelInfo {
			for i := len(handler.fields); i+1 < len(fields); i += 2 {
				if fields[i] == "rows" && fields[i+1] == int64(0) {
					return nil
				}
			}
		}
		// GORM slog logger 将查询字段放在 trace 组内；输出时展平，便于日志系统直接检索。
		fields = append([]any{"event", "database.gorm.query"}, fields...)
		if record.Level == slog.LevelWarn && handler.slowThreshold > 0 {
			fields = append(fields, "slow_threshold", handler.slowThreshold)
		}
		if handler.parameterized && record.Level >= slog.LevelWarn {
			for i := len(fields) - 2; i >= 0; i -= 2 {
				if fields[i] == "sql" {
					if sql, ok := fields[i+1].(string); ok && sql != "" {
						digest := sha256.Sum256([]byte(sql))
						fields = append(fields, "sql.fingerprint", fmt.Sprintf("%x", digest[:12]))
					}
					break
				}
			}
		}
		level := gormLogLevel(record.Level)
		// 调用方取消（客户端断开、上游放弃等待）导致的查询中止不是数据库故障，降为 Info；超时与其他错误仍为 Error。
		if level == kratoslog.LevelError && ctx.Err() == context.Canceled && gormQueryCanceled(attributes) {
			level = kratoslog.LevelInfo
		}
		// 队列轮询只降低普通 SQL，慢查询和失败仍保留诊断级别。
		if handler.debugQueries && record.Level == slog.LevelInfo {
			level = kratoslog.LevelDebug
		}
		return logger.Log(level, fields...)
	}

	message := formatGORMLogMessage(record.Message, attributes)
	logger = logger.With(fields...)
	switch gormLogLevel(record.Level) {
	case kratoslog.LevelDebug:
		logger.Debug(message)
	case kratoslog.LevelWarn:
		logger.Warn(message)
	case kratoslog.LevelError:
		logger.Error(message)
	default:
		logger.Info(message)
	}
	return nil
}

// gormQueryCanceled 报告查询记录中的错误是否为 context.Canceled。
func gormQueryCanceled(attributes []slog.Attr) bool {
	for _, attribute := range attributes {
		value := attribute.Value.Resolve()
		if value.Kind() == slog.KindGroup {
			if gormQueryCanceled(value.Group()) {
				return true
			}
			continue
		}
		if attribute.Key != "error" {
			continue
		}
		if err, ok := value.Any().(error); ok {
			return errors.Is(err, context.Canceled)
		}
		// GORM 的 slog 适配把错误写成文本；包装过的取消错误以该文本结尾或包含它。
		return strings.Contains(value.String(), context.Canceled.Error())
	}
	return false
}

func (handler *gormLogHandler) WithAttrs(attributes []slog.Attr) slog.Handler {
	next := *handler
	next.fields = append([]any(nil), handler.fields...)
	next.fields = appendGORMLogAttributes(next.fields, handler.groups, attributes, false)
	return &next
}

func (handler *gormLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return handler
	}
	next := *handler
	next.groups = append(append([]string(nil), handler.groups...), name)
	return &next
}

func appendGORMLogAttributes(
	fields []any,
	groups []string,
	attributes []slog.Attr,
	isQuery bool,
) []any {
	for _, attribute := range attributes {
		attribute.Value = attribute.Value.Resolve()
		if attribute.Value.Kind() == slog.KindGroup {
			nextGroups := groups
			if attribute.Key != "" && (!isQuery || attribute.Key != "trace") {
				nextGroups = append(append([]string(nil), groups...), attribute.Key)
			}
			fields = appendGORMLogAttributes(fields, nextGroups, attribute.Value.Group(), isQuery)
			continue
		}
		if !isQuery && attribute.Key == "data" {
			continue
		}
		key := attribute.Key
		if isQuery && key == "error" {
			key = "err"
		}
		if len(groups) > 0 {
			key = strings.Join(append(append([]string(nil), groups...), key), ".")
		}
		fields = append(fields, key, attribute.Value.Any())
	}
	return fields
}

func formatGORMLogMessage(message string, attributes []slog.Attr) string {
	// GORM 的 callback 管理日志格式串自带换行，输出前压平以保持一条事件占一行。
	message = strings.ReplaceAll(message, "\n", " ")
	for _, attribute := range attributes {
		if attribute.Key != "data" {
			continue
		}
		data, ok := attribute.Value.Any().([]any)
		if ok {
			return fmt.Sprintf(message, data...)
		}
	}
	return message
}

func gormLogLevel(level slog.Level) kratoslog.Level {
	switch {
	case level >= slog.LevelError:
		return kratoslog.LevelError
	case level >= slog.LevelWarn:
		return kratoslog.LevelWarn
	case level >= slog.LevelInfo:
		return kratoslog.LevelInfo
	default:
		return kratoslog.LevelDebug
	}
}

func gormLogCaller(programCounter uintptr) string {
	if programCounter == 0 {
		return ""
	}
	frame, _ := runtime.CallersFrames([]uintptr{programCounter}).Next()
	if frame.File == "" || frame.Line <= 0 {
		return ""
	}
	return normalizeGORMLogCaller(frame.File + ":" + strconv.Itoa(frame.Line))
}

// normalizeGORMLogCaller 保留查询来源的末两级目录和行号，避免输出构建机绝对路径。
func normalizeGORMLogCaller(source string) string {
	source = strings.ReplaceAll(source, "\\", "/")
	colon := strings.LastIndexByte(source, ':')
	if colon <= 0 {
		return ""
	}
	line, err := strconv.Atoi(source[colon+1:])
	if err != nil || line <= 0 {
		return ""
	}
	if slash := strings.LastIndexByte(source[:colon], '/'); slash >= 0 {
		if parent := strings.LastIndexByte(source[:slash], '/'); parent >= 0 {
			source = source[parent+1:]
		}
	}
	return source
}
