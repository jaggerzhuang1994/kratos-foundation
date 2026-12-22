package database

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/dbroute"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	foundationconfig "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/config"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	foundationmetrics "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// ErrManagerClosed 表示 Manager 已关闭。
var ErrManagerClosed = errors.New("database manager is closed")

// ErrConnectionUnknown 表示 Context 选择了当前 Manager 未配置的具名连接。
var ErrConnectionUnknown = errors.New("database connection is not configured")

// ErrConnectionInTransaction 表示在某个连接的事务内选择了另一个连接；事务无法跨连接，
// 静默沿用原事务会把数据写进错误的数据库，因此直接拒绝。
var ErrConnectionInTransaction = errors.New("database transaction is bound to another connection")

// Manager 提供请求级数据库访问；连接池由 cleanup 统一释放。
type Manager interface {
	Connection(context.Context) *gorm.DB
	TransactionManager
}

// manager 管理具名数据库连接及其生命周期。
type manager struct {
	// db 默认连接使用的 GORM 实例。
	db *gorm.DB
	// log 数据库组件日志。
	log log.Logger
	// connections 构造期建立的具名连接，各自拥有独立的 GORM 根实例。
	connections map[string]*gorm.DB
	// connectionFactory 负责跟踪和关闭底层连接池。
	connectionFactory *connectionFactory
	// metricsCollector 当前 Manager 拥有的指标采集器。
	metricsCollector *metricsCollector
	// replicated 配置了只读副本的连接根实例，UsePrimary 只对它们追加主库子句。
	replicated map[*gorm.DB]struct{}

	// stateMu 保护关闭状态及清理时的资源快照。
	stateMu sync.RWMutex
	// closed 是否已关闭，受 stateMu 保护。
	closed bool
	// closeOnce 保证资源清理仅执行一次。
	closeOnce sync.Once
	// closeErr 首次清理的结果。
	closeErr error
}

// newManagerWithDrivers 使用固定驱动快照组装连接、插件与指标。
func newManagerWithDrivers(
	log log.Logger,
	configManager foundationconfig.Manager,
	appInfo appinfo.AppInfo,
	tracingProvider tracing.Provider,
	metricsProvider foundationmetrics.Provider,
	drivers map[string]DriverFactory,
) (*manager, func(), error) {
	config, err := loadConfig(configManager, drivers)
	if err != nil {
		return nil, nil, err
	}
	databaseLogger := log.WithModule("database")
	gormModuleLogger := log.WithModule("database/gorm")
	connectionFactory := newConnectionFactory(drivers)
	fail := func(err error) (*manager, func(), error) {
		return nil, nil, closeConnectionFactoryAfterError(connectionFactory, err)
	}
	// 每个具名连接单独 gorm.Open，方言、ClauseBuilders、回调和配置均不共享。
	connections := make(map[string]*gorm.DB, len(config.GetConnections()))
	replicated := make(map[*gorm.DB]struct{})
	enabledDrivers := make(map[string]struct{})
	for _, name := range slices.Sorted(maps.Keys(config.GetConnections())) {
		connection := config.GetConnections()[name]
		aesPlugin, err := newAESFieldPlugin(name, connection.GetAes())
		if err != nil {
			return fail(err)
		}
		dialector, err := connectionFactory.make(name, connection)
		if err != nil {
			return fail(err)
		}
		effective := mergeGORMConfig(config.GetGorm(), connection.GetGorm())
		db, err := gorm.Open(dialector, newGORMConfig(effective, newGORMLogger(gormModuleLogger, effective.GetLogger())))
		if err != nil {
			return fail(fmt.Errorf("open database connection %q: %w", name, err))
		}
		if effective.GetLogger().GetParameterizedQueries() {
			if err := db.Callback().Row().After("gorm:row").Register("foundation:scan_parameters", filterScanParameters); err != nil {
				return fail(fmt.Errorf("register scan parameter filter for %q: %w", name, err))
			}
		}
		if len(connection.GetReadReplicas()) > 0 {
			replicas, err := connectionFactory.makeReplicas(name, connection)
			if err != nil {
				return fail(fmt.Errorf("open database connection %q: %w", name, err))
			}
			// 查询在事务外随机分发到副本；写入、事务、FOR UPDATE 与 UsePrimary 走主连接。
			if err := db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicas, Policy: dbresolver.RandomPolicy{}})); err != nil {
				return fail(fmt.Errorf("register database read replicas for %q: %w", name, err))
			}
			replicated[db] = struct{}{}
		}
		if tracingPlugin := newTracingPlugin(config, appInfo, tracingProvider); tracingPlugin != nil {
			if err := db.Use(tracingPlugin); err != nil {
				return fail(fmt.Errorf("register database tracing plugin for %q: %w", name, err))
			}
		}
		if err := db.Use(aesPlugin); err != nil {
			return fail(fmt.Errorf("register database AES field plugin for %q: %w", name, err))
		}
		connections[name] = db
		enabledDrivers[normalizeDriverName(connection.GetDriver())] = struct{}{}
	}
	metricsCollector, err := newMetricsCollector(
		connectionFactory,
		config,
		metricsProvider,
	)
	if err != nil {
		return fail(err)
	}

	if metricsCollector != nil {
		metricsCollector.sql, err = newSQLMetrics(metricsCollector.registerer)
		if err != nil {
			metricsCollector.close()
			return fail(err)
		}
		for name, db := range connections {
			effective := mergeGORMConfig(config.GetGorm(), config.GetConnections()[name].GetGorm())
			if err := metricsCollector.sql.install(db, name, effective.GetLogger().GetSlowThreshold().AsDuration()); err != nil {
				metricsCollector.close()
				return fail(fmt.Errorf("install database SQL metrics for %q: %w", name, err))
			}
		}
	}

	// 连接池参数在连接建立后才能写回，因此订阅放在全部连接就绪之后。
	cancelPoolUpdates, err := subscribeConnectionPools(
		configManager,
		databaseLogger,
		config,
		connectionFactory,
		drivers,
	)
	if err != nil {
		metricsCollector.close()
		return fail(err)
	}

	result := &manager{
		db:                connections[config.GetDefault()],
		log:               databaseLogger,
		connections:       connections,
		connectionFactory: connectionFactory,
		metricsCollector:  metricsCollector,
		replicated:        replicated,
	}
	databaseLogger.With("event", "database.manager.ready", "connections", len(connections), "drivers", slices.Sorted(maps.Keys(enabledDrivers))).Info("database manager ready")
	var cleanupOnce sync.Once
	return result, func() {
		cleanupOnce.Do(func() {
			// 先停订阅再关连接，避免回调向已关闭的连接池写入参数。
			cancelPoolUpdates()
			if closeErr := result.close(); closeErr != nil {
				result.log.With("event", "database.cleanup.failed", "error", closeErr).Error("database manager cleanup failed")
			} else {
				result.log.With("event", "database.manager.closed").Info("database manager closed")
			}
		})
	}, nil
}

// close 幂等停止指标采集并释放 Manager 拥有的全部连接池。
func (mgr *manager) close() error {
	mgr.closeOnce.Do(func() {
		mgr.stateMu.Lock()
		mgr.closed = true
		factory := mgr.connectionFactory
		collector := mgr.metricsCollector
		mgr.metricsCollector = nil
		mgr.stateMu.Unlock()
		// 先注销应用侧指标再释放连接池，避免暴露已经关闭的资源。
		collector.close()
		mgr.closeErr = factory.close()
	})
	return mgr.closeErr
}

// Connection 返回绑定请求 Context、事务与显式连接选择的 GORM 会话。
func (mgr *manager) Connection(ctx context.Context) *gorm.DB {
	mgr.stateMu.RLock()
	closed := mgr.closed
	mgr.stateMu.RUnlock()
	if closed {
		db := mgr.db.Session(&gorm.Session{})
		db.Error = ErrManagerClosed
		return db
	}
	selected := mgr.db
	name, explicit := getConnection(ctx)
	if explicit {
		var ok bool
		selected, ok = mgr.connections[name]
		if !ok {
			db := mgr.db.WithContext(ctx)
			db.Error = fmt.Errorf("%w: %q", ErrConnectionUnknown, name)
			return db
		}
	}
	if frame, ok := getTxFrame(ctx, mgr); ok {
		// 事务固定已选连接；派生 Context 只更新超时、链路和值，不改变事务所属数据库。
		if explicit && selected != frame.root {
			db := mgr.db.WithContext(ctx)
			db.Error = fmt.Errorf("%w: %q", ErrConnectionInTransaction, frame.name)
			return db
		}
		return frame.db.WithContext(ctx)
	}
	if _, ok := mgr.replicated[selected]; ok && dbroute.Primary(ctx) {
		return selected.Clauses(dbresolver.Write).WithContext(ctx)
	}
	return selected.WithContext(ctx)
}

// NewManager 在一个入口内完成连接、GORM 插件与指标采集组装。
func NewManager(
	logger log.Logger,
	configManager foundationconfig.Manager,
	appInfo appinfo.AppInfo,
	tracingProvider tracing.Provider,
	metricsProvider foundationmetrics.Provider,
) (Manager, func(), error) {
	manager, cleanup, err := newManagerWithDrivers(
		logger,
		configManager,
		appInfo,
		tracingProvider,
		metricsProvider,
		driverSnapshot(),
	)
	if err != nil {
		return nil, nil, err
	}
	return manager, cleanup, nil
}
