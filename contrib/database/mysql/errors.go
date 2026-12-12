package mysql

import (
	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"gorm.io/gorm"
)

// IsDuplicateKey 判断是否违反主键或唯一索引约束，兼容 GORM 翻译前后的错误。
// 两类冲突可能共用同一错误码，无法据此判定具体的索引或业务键。
func IsDuplicateKey(err error) bool {
	return errtree.Is(err, gorm.ErrDuplicatedKey) || hasErrorNumber(err, 1062, 1022, 1169, 1586)
}

// IsDuplicateIndexName 判断创建索引时是否与已有索引重名（ER_DUP_KEYNAME）。
func IsDuplicateIndexName(err error) bool {
	return hasErrorNumber(err, 1061)
}

// IsForeignKeyViolation 判断是否违反外键约束，包括引用不存在的父行和删除仍被引用的父行。
func IsForeignKeyViolation(err error) bool {
	return errtree.Is(err, gorm.ErrForeignKeyViolated) || hasErrorNumber(err, 1451, 1452, 1216, 1217)
}

// IsCheckConstraintViolation 判断是否违反 CHECK 约束。
func IsCheckConstraintViolation(err error) bool {
	return errtree.Is(err, gorm.ErrCheckConstraintViolated) || hasErrorNumber(err, 3819)
}

// MySQLError.Is 只比较 Number。逐个匹配可覆盖 errors.Join 中第二个及后续的 MySQL 错误。
func hasErrorNumber(err error, numbers ...uint16) bool {
	for _, number := range numbers {
		if errtree.Is(err, &drivermysql.MySQLError{Number: number}) {
			return true
		}
	}
	return false
}
