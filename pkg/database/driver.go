package database

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"gorm.io/gorm"
)

// DriverConfig 是数据库驱动工厂创建连接所需的最小配置。
type DriverConfig struct {
	// Name 连接的逻辑名称。
	Name string
	// DSN 驱动连接串，可能包含凭据，不应写入日志。
	DSN string
}

// DriverConnection 是数据库驱动工厂返回的 SQL 连接与 GORM 方言组合。
type DriverConnection struct {
	// SQLDB 成功时须非 nil，由连接工厂纳管；构造失败时返回的非 nil 池也会被关闭。
	SQLDB *sql.DB
	// Dialector 使用 SQLDB 的 GORM 方言；成功时须非 nil。
	Dialector gorm.Dialector
}

// DriverFactory 根据配置创建数据库连接；调用方负责接管并关闭 SQLDB。
type DriverFactory func(DriverConfig) (DriverConnection, error)

type driverRegistry struct {
	// mu 保护驱动注册表和冻结状态。
	mu sync.RWMutex
	// factories 按驱动名称保存的无状态工厂。
	factories map[string]DriverFactory
	// classifiers 仅在驱动注册成功时追加，已发布的元素不会被修改。
	classifiers []ErrorClassifier
	// frozen 取得快照后禁止继续注册。
	frozen bool
}

var databaseDrivers = newDriverRegistry()

func newDriverRegistry() *driverRegistry {
	return &driverRegistry{factories: make(map[string]DriverFactory)}
}

func normalizeDriverName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func (r *driverRegistry) register(name string, factory DriverFactory, classify ErrorClassifier) error {
	name = normalizeDriverName(name)
	if name == "" {
		return errors.New("database driver name is empty")
	}
	if factory == nil {
		return fmt.Errorf("database driver %q factory is nil", name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen {
		return errors.New("database driver registry is frozen")
	}
	if _, exists := r.factories[name]; exists {
		return fmt.Errorf("database driver %q is already registered", name)
	}
	r.factories[name] = factory
	if classify != nil {
		r.classifiers = append(r.classifiers, classify)
	}
	return nil
}

// 只读取已注册的分类器，保持注册表可用，调用驱动代码时不持锁。
func (r *driverRegistry) errorClassifiers() []ErrorClassifier {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clip(r.classifiers)
}

func (r *driverRegistry) names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.factories))
	for name := range r.factories {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (r *driverRegistry) snapshotAndFreeze() map[string]DriverFactory {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = true
	snapshot := make(map[string]DriverFactory, len(r.factories))
	maps.Copy(snapshot, r.factories)
	return snapshot
}

// RegisterDriver 注册数据库驱动工厂。首次构造 Manager 后注册表会被冻结。
func RegisterDriver(name string, factory DriverFactory) error {
	return RegisterDriverWithClassifier(name, factory, nil)
}

// RegisterDriverWithClassifier 同时注册驱动工厂和可选的无状态错误分类器。
// 注册失败时两者都不会生效。首次构造 Manager 后禁止继续注册。
func RegisterDriverWithClassifier(name string, factory DriverFactory, classify ErrorClassifier) error {
	return databaseDrivers.register(name, factory, classify)
}

// MustRegisterDriver 注册数据库驱动工厂，注册失败时 panic，适合驱动包的 init 使用。
func MustRegisterDriver(name string, factory DriverFactory) {
	MustRegisterDriverWithClassifier(name, factory, nil)
}

// MustRegisterDriverWithClassifier 用于驱动包的 init，注册失败时 panic。
func MustRegisterDriverWithClassifier(name string, factory DriverFactory, classify ErrorClassifier) {
	if err := RegisterDriverWithClassifier(name, factory, classify); err != nil {
		panic(err)
	}
}

// RegisteredDrivers 返回已注册驱动名称的有序副本。
func RegisteredDrivers() []string {
	return databaseDrivers.names()
}

func driverSnapshot() map[string]DriverFactory {
	return databaseDrivers.snapshotAndFreeze()
}
