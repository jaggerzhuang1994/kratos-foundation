package mysql

import (
	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/database"
	"gorm.io/gorm"
)

// MySQL 方言只翻译部分编号。这里使用原始编号补全未翻译的错误分类。
func classifyError(node error) error {
	err, ok := node.(*drivermysql.MySQLError)
	if !ok {
		return nil
	}
	switch err.Number {
	case 1022, 1062, 1169, 1586:
		return gorm.ErrDuplicatedKey
	case 1061:
		return database.ErrDuplicateIndexName
	case 1216, 1217, 1451, 1452:
		return gorm.ErrForeignKeyViolated
	case 3819:
		return gorm.ErrCheckConstraintViolated
	case 1048:
		return database.ErrNotNullViolation
	case 1213:
		return database.ErrDeadlock
	case 1205:
		return database.ErrLockWaitTimeout
	default:
		return nil
	}
}

// IsDuplicateKey 判断是否违反主键或唯一索引约束，兼容 GORM 翻译前后的错误。
// 两类冲突可能共用同一错误码，无法据此判定具体的索引或业务键。
func IsDuplicateKey(err error) bool {
	return database.ErrorClassifier(classifyError).Is(err, gorm.ErrDuplicatedKey)
}

// IsDuplicateIndexName 判断创建索引时是否与已有索引重名（ER_DUP_KEYNAME）。
func IsDuplicateIndexName(err error) bool {
	return database.ErrorClassifier(classifyError).Is(err, database.ErrDuplicateIndexName)
}

// IsForeignKeyViolation 判断是否违反外键约束，包括引用不存在的父行和删除仍被引用的父行。
func IsForeignKeyViolation(err error) bool {
	return database.ErrorClassifier(classifyError).Is(err, gorm.ErrForeignKeyViolated)
}

// IsCheckConstraintViolation 判断是否违反 CHECK 约束。
func IsCheckConstraintViolation(err error) bool {
	return database.ErrorClassifier(classifyError).Is(err, gorm.ErrCheckConstraintViolated)
}
