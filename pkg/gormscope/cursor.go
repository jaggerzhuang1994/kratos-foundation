package gormscope

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// ErrInvalidCursor indicates a malformed or incompatible cursor.
var ErrInvalidCursor = errors.New("invalid GORM cursor")

var schemaCache sync.Map

// SortKeys defines a deterministic lexicographic cursor order. Include a
// unique final key (usually the primary key) to avoid skipped duplicate rows.
type SortKeys []SortKey

// SortKey describes one cursor column and its direction/value encoding.
type SortKey interface {
	implementation() sortKey
}

// GetSortKey 从模型提取字段值并用 sep 连接为游标。
func (keys SortKeys) GetSortKey(model any, sep string) (string, error) {
	if err := validateSortKeys(keys, sep); err != nil {
		return "", err
	}
	modelValue := reflect.ValueOf(model)
	for modelValue.Kind() == reflect.Pointer {
		modelValue = modelValue.Elem()
	}
	if !modelValue.IsValid() {
		return "", fmt.Errorf("%w: model is nil", ErrInvalidCursor)
	}
	modelSchema, err := schema.Parse(model, &schemaCache, schema.NamingStrategy{})
	if err != nil {
		return "", fmt.Errorf("parse cursor model: %w", err)
	}
	values := make([]string, 0, len(keys))
	for _, column := range keys {
		key := column.implementation()
		fieldName := key.name
		if separator := strings.LastIndexByte(fieldName, '.'); separator >= 0 {
			fieldName = fieldName[separator+1:]
		}
		field := modelSchema.LookUpField(fieldName)
		if field == nil {
			return "", fmt.Errorf("%w: model field %q not found", ErrInvalidCursor, key.name)
		}
		value, _ := field.ValueOf(context.Background(), modelValue)
		encoded, encodeErr := key.encode(value)
		if encodeErr != nil {
			return "", fmt.Errorf("%w: encode %q: %v", ErrInvalidCursor, key.name, encodeErr)
		}
		// 空游标表示首页。复合键有分隔符，可以保留其中的空字符串。
		if len(keys) == 1 && encoded == "" {
			return "", fmt.Errorf("%w: single sort value is empty", ErrInvalidCursor)
		}
		if strings.Contains(encoded, sep) {
			return "", fmt.Errorf("%w: value for %q contains separator", ErrInvalidCursor, key.name)
		}
		values = append(values, encoded)
	}
	return strings.Join(values, sep), nil
}

// ScopeFromSortKey 应用确定性排序，并按可选游标添加字典序查找条件。
// 没有排序键时直接保留原查询，忽略游标和分隔符。
func ScopeFromSortKey(cursor *string, keys SortKeys, sep string) Scope {
	return scopeFromSortKey(cursor, keys, sep, nil)
}

// NewCursorScope 固定分隔符，并允许旧接口仅在非空游标的值数量不符时自定义错误。
// 每次执行到该分支才调用 valueCountError。未提供或返回 nil 时沿用 ErrInvalidCursor。
// 排序键配置错误和游标值解码失败仍沿用 ScopeFromSortKey 的行为。
func NewCursorScope(sep string, valueCountError func() error) func(*string, SortKeys) Scope {
	return func(cursor *string, keys SortKeys) Scope {
		return scopeFromSortKey(cursor, keys, sep, valueCountError)
	}
}

func scopeFromSortKey(cursor *string, keys SortKeys, sep string, valueCountError func() error) Scope {
	if len(keys) == 0 {
		return func(db *gorm.DB) *gorm.DB { return db }
	}
	if err := validateSortKeys(keys, sep); err != nil {
		return func(db *gorm.DB) *gorm.DB { return addError(db, err) }
	}
	return func(db *gorm.DB) *gorm.DB {
		if cursor != nil && *cursor != "" {
			values := strings.Split(*cursor, sep)
			if len(values) != len(keys) {
				if valueCountError != nil {
					if err := valueCountError(); err != nil {
						return addError(db, err)
					}
				}
				return addError(db, fmt.Errorf("%w: expected %d values", ErrInvalidCursor, len(keys)))
			}
			query, arguments, err := cursorQuery(db, keys, values)
			if err != nil {
				return addError(db, err)
			}
			db = db.Where(query, arguments...)
		}
		for _, item := range keys {
			key := item.implementation()
			column, err := clauseColumn(key.name)
			if err != nil {
				return addError(db, err)
			}
			db = db.Order(clause.OrderByColumn{Column: column, Desc: !key.direction})
		}
		return db
	}
}

// cursorQuery 递归构造复合排序键的字典序查询。
func cursorQuery(db *gorm.DB, keys SortKeys, values []string) (string, []any, error) {
	key := keys[0].implementation()
	value, err := key.decode(values[0])
	if err != nil {
		return "", nil, fmt.Errorf("%w: decode %q: %v", ErrInvalidCursor, key.name, err)
	}
	quoted, err := QuoteIdentifier(db, key.name)
	if err != nil {
		return "", nil, err
	}
	operator := ">"
	if !key.direction {
		operator = "<"
	}
	if len(keys) == 1 {
		return quoted + " " + operator + " ?", []any{value}, nil
	}
	nextQuery, nextArguments, err := cursorQuery(db, keys[1:], values[1:])
	if err != nil {
		return "", nil, err
	}
	arguments := make([]any, 0, len(nextArguments)+2)
	arguments = append(arguments, value, value)
	arguments = append(arguments, nextArguments...)
	return fmt.Sprintf("(%s %s ? OR (%s = ? AND %s))", quoted, operator, quoted, nextQuery), arguments, nil
}

// validateSortKeys 校验排序键集合和分隔符。
func validateSortKeys(keys SortKeys, sep string) error {
	if len(keys) == 0 {
		return fmt.Errorf("%w: no sort keys", ErrInvalidCursor)
	}
	if sep == "" {
		return fmt.Errorf("%w: separator is empty", ErrInvalidCursor)
	}
	for _, key := range keys {
		if key == nil || key.implementation().name == "" {
			return fmt.Errorf("%w: sort key is nil or empty", ErrInvalidCursor)
		}
	}
	return nil
}

// clauseColumn 将安全标识符转换为 GORM clause 列。
func clauseColumn(identifier string) (clause.Column, error) {
	parts := strings.Split(identifier, ".")
	switch len(parts) {
	case 1:
		if parts[0] != "" {
			return clause.Column{Name: parts[0]}, nil
		}
	case 2:
		if parts[0] != "" && parts[1] != "" {
			return clause.Column{Table: parts[0], Name: parts[1]}, nil
		}
	}
	return clause.Column{}, fmt.Errorf("invalid GORM identifier %q", identifier)
}
