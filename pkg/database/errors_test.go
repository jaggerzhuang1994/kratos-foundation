package database

import (
	"errors"
	"fmt"
	"testing"

	"gorm.io/gorm"
)

func TestIsErrorRecognizesGORMErrorsWithoutDriver(t *testing.T) {
	previous := databaseDrivers
	databaseDrivers = newDriverRegistry()
	t.Cleanup(func() { databaseDrivers = previous })

	for _, target := range []error{
		gorm.ErrRecordNotFound, gorm.ErrInvalidTransaction, gorm.ErrNotImplemented,
		gorm.ErrMissingWhereClause, gorm.ErrUnsupportedRelation, gorm.ErrPrimaryKeyRequired,
		gorm.ErrModelValueRequired, gorm.ErrModelAccessibleFieldsRequired, gorm.ErrSubQueryRequired,
		gorm.ErrInvalidData, gorm.ErrUnsupportedDriver, gorm.ErrRegistered, gorm.ErrInvalidField,
		gorm.ErrEmptySlice, gorm.ErrDryRunModeUnsupported, gorm.ErrInvalidDB, gorm.ErrInvalidValue,
		gorm.ErrInvalidValueOfLength, gorm.ErrPreloadNotAllowed, gorm.ErrDuplicatedKey,
		gorm.ErrForeignKeyViolated, gorm.ErrCheckConstraintViolated,
	} {
		err := errors.Join(errors.New("unrelated"), fmt.Errorf("query: %w", target))
		if !IsError(err, target) || IsError(errors.New(target.Error()), target) {
			t.Errorf("incorrect match for %v", target)
		}
	}
	if IsError(nil, nil) || IsError(gorm.ErrInvalidDB, nil) {
		t.Fatal("matched a nil target")
	}
}

func TestErrorPredicates(t *testing.T) {
	cases := []struct {
		target error
		match  func(error) bool
	}{
		{gorm.ErrRecordNotFound, IsRecordNotFound},
		{gorm.ErrDuplicatedKey, IsDuplicateKey},
		{gorm.ErrForeignKeyViolated, IsForeignKeyViolation},
		{gorm.ErrCheckConstraintViolated, IsCheckConstraintViolation},
		{ErrDuplicateIndexName, IsDuplicateIndexName},
		{ErrNotNullViolation, IsNotNullViolation},
		{ErrDeadlock, IsDeadlock},
		{ErrLockWaitTimeout, IsLockWaitTimeout},
	}
	for _, tc := range cases {
		if tc.match(nil) || tc.match(errors.New(tc.target.Error())) {
			t.Errorf("matched nil or error text for %v", tc.target)
		}
		for _, cause := range cases {
			wrapped := fmt.Errorf("operation: %w", cause.target)
			if tc.match(wrapped) != (cause.target == tc.target) {
				t.Errorf("incorrect classification of %v as %v", cause.target, tc.target)
			}
		}
	}
}

func TestDriverErrorClassification(t *testing.T) {
	previous := databaseDrivers
	databaseDrivers = newDriverRegistry()
	t.Cleanup(func() { databaseDrivers = previous })

	raw := errors.New("driver error")
	custom := errors.New("custom constraint")
	other := errors.New("second driver error")
	joined := errors.Join(other, fmt.Errorf("save: %w", raw))
	if IsError(joined, custom) {
		t.Fatal("recognized an unregistered classification")
	}
	classify := ErrorClassifier(func(node error) error {
		if node == raw {
			return custom
		}
		return nil
	})
	MustRegisterDriverWithClassifier("example", stubDriver, classify)
	if !IsError(joined, custom) || IsDuplicateKey(joined) {
		t.Fatal("custom classification missing or misclassified")
	}
	second := func(node error) error {
		if node == other {
			return gorm.ErrDuplicatedKey
		}
		return nil
	}
	if err := RegisterDriverWithClassifier(" EXAMPLE ", stubDriver, second); err == nil || IsDuplicateKey(joined) {
		t.Fatal("duplicate registration installed a classifier")
	}
	if err := RegisterDriverWithClassifier("second", stubDriver, second); err != nil {
		t.Fatal(err)
	}
	_ = driverSnapshot()
	if !IsDuplicateKey(joined) || !IsError(joined, custom) || classify.Is(joined, gorm.ErrDuplicatedKey) {
		t.Fatal("incorrect global or driver-specific recognition after freeze")
	}
	if err := RegisterDriverWithClassifier("late", stubDriver, func(error) error { return ErrDeadlock }); err == nil || IsDeadlock(raw) {
		t.Fatal("frozen registry accepted a classifier")
	}
}
