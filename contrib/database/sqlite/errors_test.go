//go:build cgo

package sqlite

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/database"
	"github.com/mattn/go-sqlite3"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSQLiteConstraintErrors(t *testing.T) {
	for _, translate := range []bool{false, true} {
		t.Run(fmt.Sprintf("translate_error=%t", translate), func(t *testing.T) {
			conn, err := newConnection(database.DriverConfig{DSN: ":memory:"})
			if err != nil {
				t.Fatal(err)
			}
			conn.SQLDB.SetMaxOpenConns(1)
			t.Cleanup(func() {
				if err := conn.SQLDB.Close(); err != nil {
					t.Error(err)
				}
			})
			db, err := gorm.Open(conn.Dialector, &gorm.Config{
				TranslateError: translate,
				Logger:         logger.Default.LogMode(logger.Silent),
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, query := range []string{
				"PRAGMA foreign_keys = ON",
				"CREATE TABLE items (id INTEGER PRIMARY KEY, code INTEGER NOT NULL UNIQUE CHECK(code > 0), parent INTEGER REFERENCES items(id))",
				"INSERT INTO items VALUES (1, 1, NULL)",
			} {
				if err := db.Exec(query).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, tc := range []struct {
				name       string
				values     string
				code       sqlite3.ErrNoExtended
				translated error
				match      func(error) bool
			}{
				{"primary", "1, 2, NULL", sqlite3.ErrConstraintPrimaryKey, gorm.ErrDuplicatedKey, database.IsDuplicateKey},
				{"unique", "2, 1, NULL", sqlite3.ErrConstraintUnique, gorm.ErrDuplicatedKey, database.IsDuplicateKey},
				{"foreign key", "2, 2, 3", sqlite3.ErrConstraintForeignKey, gorm.ErrForeignKeyViolated, database.IsForeignKeyViolation},
				{"check", "2, -1, NULL", sqlite3.ErrConstraintCheck, nil, database.IsCheckConstraintViolation},
				{"not null", "2, NULL, NULL", sqlite3.ErrConstraintNotNull, nil, database.IsNotNullViolation},
			} {
				t.Run(tc.name, func(t *testing.T) {
					err := db.Exec("INSERT INTO items VALUES (" + tc.values + ")").Error
					if translate && tc.translated != nil {
						if !errors.Is(err, tc.translated) {
							t.Fatalf("expected GORM translation, got %v", err)
						}
					} else if raw, ok := errors.AsType[sqlite3.Error](err); !ok || raw.ExtendedCode != tc.code {
						t.Fatalf("expected SQLite %d, got %v", tc.code, err)
					}
					other := sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintTrigger}
					joined := errors.Join(other, fmt.Errorf("insert: %w", err))
					if !tc.match(joined) || tc.match(other) || tc.match(errors.New(err.Error())) {
						t.Fatalf("incorrect classification for %v", err)
					}
				})
			}
		})
	}
}

func TestSQLiteRowIDConflict(t *testing.T) {
	var typedNil *sqlite3.Error
	conflict := &sqlite3.Error{Code: sqlite3.ErrConstraint, ExtendedCode: sqlite3.ErrConstraintRowID}
	if !database.IsDuplicateKey(errors.Join(typedNil, conflict)) || database.IsDuplicateIndexName(conflict) {
		t.Fatal("incorrect rowid conflict classification")
	}
}
