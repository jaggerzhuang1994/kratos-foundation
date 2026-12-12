package mysql

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/database"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMySQLErrorClassification(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		match    func(error) bool
		local    func(error) bool
		sentinel error
		numbers  []uint16
	}{
		{"duplicate key", database.IsDuplicateKey, IsDuplicateKey, gorm.ErrDuplicatedKey, []uint16{1062, 1022, 1169, 1586}},
		{"duplicate index name", database.IsDuplicateIndexName, IsDuplicateIndexName, database.ErrDuplicateIndexName, []uint16{1061}},
		{"foreign key", database.IsForeignKeyViolation, IsForeignKeyViolation, gorm.ErrForeignKeyViolated, []uint16{1451, 1452, 1216, 1217}},
		{"check", database.IsCheckConstraintViolation, IsCheckConstraintViolation, gorm.ErrCheckConstraintViolated, []uint16{3819}},
		{"not null", database.IsNotNullViolation, nil, database.ErrNotNullViolation, []uint16{1048}},
		{"deadlock", database.IsDeadlock, nil, database.ErrDeadlock, []uint16{1213}},
		{"lock wait timeout", database.IsLockWaitTimeout, nil, database.ErrLockWaitTimeout, []uint16{1205}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var nilDriverError *drivermysql.MySQLError
			other := &drivermysql.MySQLError{Number: 1064, Message: "Duplicate entry"}
			for _, err := range []error{nil, nilDriverError, other, gorm.ErrRecordNotFound,
				errors.New("Error 1062: Duplicate entry"), errors.New(gorm.ErrDuplicatedKey.Error()),
			} {
				if tc.match(err) || (tc.local != nil && tc.local(err)) {
					t.Errorf("unexpected match for %T", err)
				}
			}
			for _, sentinel := range []error{gorm.ErrDuplicatedKey, gorm.ErrForeignKeyViolated, gorm.ErrCheckConstraintViolated,
				database.ErrDuplicateIndexName, database.ErrNotNullViolation, database.ErrDeadlock, database.ErrLockWaitTimeout} {
				if tc.match(fmt.Errorf("write: %w", sentinel)) != (sentinel == tc.sentinel) {
					t.Errorf("incorrect classification for %v", sentinel)
				}
			}
			for _, number := range tc.numbers {
				raw := &drivermysql.MySQLError{Number: number}
				for _, translate := range []bool{false, true} {
					db := &gorm.DB{Config: &gorm.Config{Dialector: gormmysql.Dialector{}, TranslateError: translate}}
					err := db.AddError(raw)
					wrapped := fmt.Errorf("write: %w", err)
					joined := errors.Join(other, nilDriverError, wrapped)
					if !tc.match(err) || !tc.match(wrapped) || !tc.match(joined) || !database.IsError(joined, tc.sentinel) {
						t.Errorf("missed MySQL %d, translate_error=%t", number, translate)
					}
					if tc.local != nil && !tc.local(joined) {
						t.Errorf("driver-specific matcher missed MySQL %d", number)
					}
				}
			}
		})
	}
}

func TestExternalMySQLConstraintErrors(t *testing.T) {
	dsn := os.Getenv("FOUNDATION_TEST_MYSQL_DSN")
	if dsn == "" || !strings.Contains(dsn, "/foundation_test?") {
		t.Skip("set FOUNDATION_TEST_MYSQL_DSN (database foundation_test) for Docker integration tests")
	}
	for _, translate := range []bool{false, true} {
		t.Run(fmt.Sprintf("translate_error=%t", translate), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			connection, err := newConnection(database.DriverConfig{Name: "constraints", DSN: dsn})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := connection.SQLDB.Close(); err != nil {
					t.Error(err)
				}
			})
			db, err := gorm.Open(connection.Dialector, &gorm.Config{
				TranslateError: translate,
				Logger:         logger.Default.LogMode(logger.Silent),
			})
			if err != nil {
				t.Fatal(err)
			}
			table := fmt.Sprintf("foundation_constraints_%d", time.Now().UnixNano())
			exec := func(query string) error {
				return db.WithContext(ctx).Exec(strings.ReplaceAll(query, "{table}", table)).Error
			}
			if err := exec("CREATE TABLE {table} (id INT PRIMARY KEY, code INT NOT NULL, parent_id INT," +
				" UNIQUE KEY uk_code (code), CHECK (code > 0), FOREIGN KEY (parent_id) REFERENCES {table}(id)) ENGINE=InnoDB"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				if err := db.WithContext(ctx).Exec("DROP TABLE " + table).Error; err != nil {
					t.Error(err)
				}
			})
			if err := exec("INSERT INTO {table} VALUES (1, 1, NULL), (2, 2, 1)"); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name       string
				query      string
				number     uint16
				translated error
				match      func(error) bool
			}{
				{"primary", "INSERT INTO {table} VALUES (1, 3, NULL)", 1062, gorm.ErrDuplicatedKey, database.IsDuplicateKey},
				{"unique", "INSERT INTO {table} VALUES (3, 1, NULL)", 1062, gorm.ErrDuplicatedKey, database.IsDuplicateKey},
				{"index name", "ALTER TABLE {table} ADD INDEX uk_code (parent_id)", 1061, nil, database.IsDuplicateIndexName},
				{"missing parent", "INSERT INTO {table} VALUES (3, 3, 9)", 1452, gorm.ErrForeignKeyViolated, database.IsForeignKeyViolation},
				{"referenced parent", "DELETE FROM {table} WHERE id = 1", 1451, gorm.ErrForeignKeyViolated, database.IsForeignKeyViolation},
				{"check", "INSERT INTO {table} VALUES (3, -1, NULL)", 3819, nil, database.IsCheckConstraintViolation},
				{"not null", "INSERT INTO {table} VALUES (3, NULL, NULL)", 1048, nil, database.IsNotNullViolation},
			} {
				t.Run(tc.name, func(t *testing.T) {
					err := exec(tc.query)
					raw, isRaw := errors.AsType[*drivermysql.MySQLError](err)
					if translate && tc.translated != nil {
						if !errors.Is(err, tc.translated) || isRaw {
							t.Fatalf("expected GORM translation, got %v", err)
						}
					} else if !isRaw || raw.Number != tc.number {
						t.Fatalf("expected MySQL %d, got %v", tc.number, err)
					}
					if !tc.match(err) || !tc.match(fmt.Errorf("write: %w", err)) {
						t.Fatalf("unrecognized constraint error: %v", err)
					}
					if database.IsDuplicateKey(err) != (tc.number == 1062) || database.IsDuplicateIndexName(err) != (tc.number == 1061) {
						t.Fatalf("incorrect duplicate classification: %v", err)
					}
				})
			}
		})
	}
}
