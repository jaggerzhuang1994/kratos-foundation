package database

import (
	"errors"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"gorm.io/gorm"
)

var (
	// ErrDuplicateIndexName 表示创建索引时名称已存在。
	ErrDuplicateIndexName = errors.New("duplicate index name")
	// ErrNotNullViolation 表示向非空列写入 NULL。
	ErrNotNullViolation = errors.New("not null constraint violated")
	// ErrDeadlock 表示数据库检测到死锁。
	ErrDeadlock = errors.New("database deadlock")
	// ErrLockWaitTimeout 表示数据库等待获取锁超时。
	ErrLockWaitTimeout = errors.New("database lock wait timeout")
)

// ErrorClassifier 将单个驱动错误节点映射到 GORM、database 或驱动自定义的哨兵错误。
// 只处理本驱动的结构化错误，无法识别时返回 nil。分类器须无状态且支持并发调用。
// 包装和聚合错误由 database 统一遍历，分类器无需解包。
type ErrorClassifier func(node error) error

// IsError 判断错误链或聚合错误中是否包含 target 或能被已注册驱动归入 target 的错误。
// GORM 哨兵错误无需注册驱动即可识别。原始驱动错误需要导入对应的 contrib 包。
// err 或 target 为空时返回 false。判断不会改写原始错误，也不会创建连接或冻结注册表。
func IsError(err, target error) bool {
	return matchesError(err, target, databaseDrivers.errorClassifiers())
}

// Is 只使用当前分类器和原始错误链判断，便于驱动提供限定自身范围的判断函数。
func (classify ErrorClassifier) Is(err, target error) bool {
	return matchesError(err, target, []ErrorClassifier{classify})
}

func matchesError(err, target error, classifiers []ErrorClassifier) bool {
	if errtree.IsNil(err) || errtree.IsNil(target) {
		return false
	}
	if errtree.Is(err, target) {
		return true
	}
	return errtree.Any(err, func(node error) bool {
		for _, classify := range classifiers {
			if classify != nil && errtree.Is(classify(node), target) {
				return true
			}
		}
		return false
	})
}

// IsRecordNotFound 判断查询是否返回 gorm.ErrRecordNotFound。
func IsRecordNotFound(err error) bool {
	return IsError(err, gorm.ErrRecordNotFound)
}

// IsDuplicateKey 判断是否违反主键或唯一索引约束，无法确定具体的索引名。
func IsDuplicateKey(err error) bool {
	return IsError(err, gorm.ErrDuplicatedKey)
}

// IsDuplicateIndexName 判断创建索引时名称是否已存在。
func IsDuplicateIndexName(err error) bool {
	return IsError(err, ErrDuplicateIndexName)
}

// IsForeignKeyViolation 判断是否违反外键约束。
func IsForeignKeyViolation(err error) bool {
	return IsError(err, gorm.ErrForeignKeyViolated)
}

// IsCheckConstraintViolation 判断是否违反 CHECK 约束。
func IsCheckConstraintViolation(err error) bool {
	return IsError(err, gorm.ErrCheckConstraintViolated)
}

// IsNotNullViolation 判断是否违反非空约束。
func IsNotNullViolation(err error) bool {
	return IsError(err, ErrNotNullViolation)
}

// IsDeadlock 判断数据库是否检测到死锁。
func IsDeadlock(err error) bool {
	return IsError(err, ErrDeadlock)
}

// IsLockWaitTimeout 判断数据库是否等待获取锁超时。
func IsLockWaitTimeout(err error) bool {
	return IsError(err, ErrLockWaitTimeout)
}
