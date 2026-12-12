//go:build cgo

package sqlite

import (
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/database"
	"github.com/mattn/go-sqlite3"
	"gorm.io/gorm"
)

func classifyError(node error) error {
	var code sqlite3.ErrNoExtended
	switch err := node.(type) {
	case sqlite3.Error:
		code = err.ExtendedCode
	case *sqlite3.Error:
		code = err.ExtendedCode
	default:
		return nil
	}

	switch code {
	case sqlite3.ErrConstraintPrimaryKey, sqlite3.ErrConstraintUnique, sqlite3.ErrConstraintRowID:
		return gorm.ErrDuplicatedKey
	case sqlite3.ErrConstraintForeignKey:
		return gorm.ErrForeignKeyViolated
	case sqlite3.ErrConstraintCheck:
		return gorm.ErrCheckConstraintViolated
	case sqlite3.ErrConstraintNotNull:
		return database.ErrNotNullViolation
	default:
		return nil
	}
}
