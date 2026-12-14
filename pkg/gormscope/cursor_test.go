package gormscope

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestGetSortKeySupportsQualifiedColumns(t *testing.T) {
	t.Parallel()

	type user struct {
		ID uint64
	}
	keys := SortKeys{NumberAscSortKey("users.id")}

	got, err := keys.GetSortKey(user{ID: 42}, ":")
	if err != nil {
		t.Fatal(err)
	}
	if got != "42" {
		t.Fatalf("GetSortKey() = %q, want %q", got, "42")
	}
}

func TestGetSortKeySupportsTaggedColumnNames(t *testing.T) {
	t.Parallel()

	type user struct {
		Identifier uint64 `gorm:"column:custom_id"`
	}
	keys := SortKeys{NumberAscSortKey("users.custom_id")}

	got, err := keys.GetSortKey(user{Identifier: 7}, ":")
	if err != nil {
		t.Fatal(err)
	}
	if got != "7" {
		t.Fatalf("GetSortKey() = %q, want %q", got, "7")
	}
}

func TestCursorPaginationHandlesMixedDirections(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	if err := db.AutoMigrate(&scopeRecord{}); err != nil {
		t.Fatal(err)
	}
	records := []scopeRecord{
		{ID: 1, Name: "one", Score: 20},
		{ID: 2, Name: "two", Score: 20},
		{ID: 3, Name: "three", Score: 10},
		{ID: 4, Name: "four", Score: 10},
	}
	if err := db.Create(&records).Error; err != nil {
		t.Fatal(err)
	}
	keys := SortKeys{NumberDescSortKey("score"), NumberAscSortKey("id")}

	var first []scopeRecord
	if err := db.Scopes(ScopeFromSortKey(nil, keys, ":")).Limit(2).Find(&first).Error; err != nil {
		t.Fatal(err)
	}
	if ids := recordIDs(first); len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("first cursor page IDs = %v, want [1 2]", ids)
	}
	cursor, err := keys.GetSortKey(first[len(first)-1], ":")
	if err != nil {
		t.Fatal(err)
	}

	var second []scopeRecord
	if err = db.Scopes(ScopeFromSortKey(&cursor, keys, ":")).Limit(2).Find(&second).Error; err != nil {
		t.Fatal(err)
	}
	if ids := recordIDs(second); len(ids) != 2 || ids[0] != 3 || ids[1] != 4 {
		t.Fatalf("second cursor page IDs = %v, want [3 4]", ids)
	}
}

func TestTimeCursorPagination(t *testing.T) {
	t.Parallel()

	second := time.Unix(1700000000, 0).UTC()
	fraction := second.Add(123456789 * time.Nanosecond)
	for _, tc := range []struct {
		name       string
		key        SortKey
		at         time.Time
		step       time.Duration
		wantCursor string
		wantIDs    []uint64
	}{
		{"seconds asc", TimeAscSortKey("created_at"), second, time.Second, "1700000000|1", []uint64{1, 2, 3}},
		{"seconds desc", TimeDescSortKey("created_at"), second, time.Second, "1700000001|3", []uint64{3, 1, 2}},
		{"nano asc", TimeNanoAscSortKey("created_at"), fraction, time.Nanosecond, "1700000000123456789|1", []uint64{1, 2, 3}},
		{"nano desc", TimeNanoDescSortKey("created_at"), fraction, time.Nanosecond, "1700000000123456790|3", []uint64{3, 1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := openTestDB(t).WithContext(t.Context())
			if err := db.AutoMigrate(&scopeRecord{}); err != nil {
				t.Fatal(err)
			}
			records := []scopeRecord{
				{ID: 1, CreatedAt: tc.at},
				{ID: 2, CreatedAt: tc.at},
				{ID: 3, CreatedAt: tc.at.Add(tc.step)},
			}
			if err := db.Create(&records).Error; err != nil {
				t.Fatal(err)
			}
			keys := SortKeys{tc.key, NumberAscSortKey("id")}
			var cursor string
			var ids []uint64
			for page := 0; page <= len(records); page++ {
				var rows []scopeRecord
				if err := db.Scopes(ScopeFromSortKey(&cursor, keys, "|")).Limit(1).Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if len(rows) == 0 {
					break
				}
				ids = append(ids, rows[0].ID)
				next, err := keys.GetSortKey(rows[0], "|")
				if err != nil {
					t.Fatal(err)
				}
				if page == 0 && next != tc.wantCursor {
					t.Fatalf("first cursor = %q, want %q", next, tc.wantCursor)
				}
				cursor = next
			}
			if !slices.Equal(ids, tc.wantIDs) {
				t.Fatalf("paged IDs = %v, want %v", ids, tc.wantIDs)
			}
		})
	}
}

func TestCursorEncodesTimeNumberAndStringValues(t *testing.T) {
	t.Parallel()

	type cursorModel struct {
		CreatedAt time.Time
		Amount    float64
		Name      string
	}
	createdAt := time.Unix(1700000000, 123456789).UTC()
	keys := SortKeys{
		TimeNanoAscSortKey("created_at"),
		NumberDescSortKey("amount"),
		StringAscSortKey("name"),
	}
	got, err := keys.GetSortKey(cursorModel{CreatedAt: createdAt, Amount: 12.5, Name: "alice"}, "|")
	if err != nil {
		t.Fatal(err)
	}
	if got != "1700000000123456789|12.5|alice" {
		t.Fatalf("GetSortKey() = %q", got)
	}
	if _, err = keys.GetSortKey(cursorModel{Name: "a|b"}, "|"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("GetSortKey() separator error = %v, want %v", err, ErrInvalidCursor)
	}
}

func TestGetSortKeyRejectsInvalidModelsFieldsAndValues(t *testing.T) {
	t.Parallel()

	if _, err := (SortKeys{NumberAscSortKey("id")}).GetSortKey(nil, ":"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("nil model error = %v, want ErrInvalidCursor", err)
	}
	type model struct {
		ID   uint64
		When *time.Time
		Name string
	}
	var missing *model
	for _, value := range []any{missing, &missing} {
		if _, err := (SortKeys{NumberAscSortKey("id")}).GetSortKey(value, ":"); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("nil %T: %v", value, err)
		}
	}
	if _, err := (SortKeys{NumberAscSortKey("missing")}).GetSortKey(model{}, ":"); !errors.Is(err, ErrInvalidCursor) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing field error = %v", err)
	}
	if _, err := (SortKeys{TimeAscSortKey("when")}).GetSortKey(model{}, ":"); !errors.Is(err, ErrInvalidCursor) || !strings.Contains(err.Error(), "encode") {
		t.Fatalf("nil time field error = %v", err)
	}
	if _, err := (SortKeys{NumberAscSortKey("name")}).GetSortKey(model{Name: "not-a-number"}, ":"); !errors.Is(err, ErrInvalidCursor) || !strings.Contains(err.Error(), "encode") {
		t.Fatalf("invalid number field error = %v", err)
	}
	if _, err := (SortKeys{NumberAscSortKey("id")}).GetSortKey(make(chan int), ":"); err == nil || !strings.Contains(err.Error(), "parse cursor model") {
		t.Fatalf("unparseable model error = %v", err)
	}
}

func TestScopeFromSortKeySkipsEmptyKeys(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	if err := db.AutoMigrate(&scopeRecord{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]scopeRecord{{ID: 1}, {ID: 2}, {ID: 3}}).Error; err != nil {
		t.Fatal(err)
	}
	ignored := "not:a:cursor"
	for _, keys := range []SortKeys{nil, {}} {
		for _, cursor := range []*string{nil, &ignored} {
			var rows []scopeRecord
			err := db.Where("id > ?", 1).Order("id DESC").
				Scopes(ScopeFromSortKey(cursor, keys, "")).Find(&rows).Error
			if err != nil || !slices.Equal(recordIDs(rows), []uint64{3, 2}) {
				t.Fatalf("keys=%#v cursor=%v: IDs=%v err=%v", keys, cursor, recordIDs(rows), err)
			}
		}
		if _, err := keys.GetSortKey(scopeRecord{ID: 1}, ":"); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("GetSortKey with no keys: %v", err)
		}
	}
}

func TestNewCursorScopeOnlyMapsValueCount(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	keys := SortKeys{NumberAscSortKey("score"), NumberAscSortKey("id")}
	legacy := errors.New("legacy cursor value count")
	calls := 0
	page := NewCursorScope("||", func() error {
		calls++
		return legacy
	})
	for _, test := range []struct {
		name   string
		cursor string
		keys   SortKeys
		want   error
	}{
		{"first", "", keys, nil},
		{"valid", "1||2", keys, nil},
		{"missing", "1", keys, legacy},
		{"extra", "1||2||3", keys, legacy},
		{"decode", "1||bad", keys, ErrInvalidCursor},
		{"empty keys", "1", nil, nil},
		{"bad key", "1", SortKeys{nil, nil}, ErrInvalidCursor},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := page(&test.cursor, test.keys)(db.Session(&gorm.Session{DryRun: true}))
			if test.want == legacy && result.Error != legacy {
				t.Fatalf("custom error was replaced or wrapped: %v", result.Error)
			}
			if !errors.Is(result.Error, test.want) {
				t.Fatalf("error = %v, want %v", result.Error, test.want)
			}
		})
	}
	if calls != 2 {
		t.Fatalf("custom errors = %d, want 2", calls)
	}
	cursor := "1"
	for _, factory := range []func() error{nil, func() error { return nil }} {
		result := NewCursorScope("|", factory)(&cursor, keys)(db.Session(&gorm.Session{DryRun: true}))
		if !errors.Is(result.Error, ErrInvalidCursor) {
			t.Fatalf("fallback error = %v, want ErrInvalidCursor", result.Error)
		}
	}
}

func TestCursorScopesRejectKeyShapeValueCountAndDecodeErrors(t *testing.T) {
	t.Parallel()

	db := openTestDB(t)
	invalidKeys := []SortKeys{
		{nil},
		{NumberAscSortKey("")},
	}
	for _, keys := range invalidKeys {
		result := ScopeFromSortKey(nil, keys, ":")(db.Session(&gorm.Session{DryRun: true}))
		if !errors.Is(result.Error, ErrInvalidCursor) {
			t.Errorf("invalid keys %v error = %v, want ErrInvalidCursor", keys, result.Error)
		}
	}

	wrongCount := "1"
	result := ScopeFromSortKey(&wrongCount, SortKeys{NumberAscSortKey("score"), NumberAscSortKey("id")}, ":")(db.Session(&gorm.Session{DryRun: true}))
	if !errors.Is(result.Error, ErrInvalidCursor) || !strings.Contains(result.Error.Error(), "expected 2 values") {
		t.Fatalf("value-count error = %v", result.Error)
	}
	for _, test := range []struct {
		name   string
		cursor string
		key    SortKey
	}{
		{name: "time", cursor: "not-a-time", key: TimeAscSortKey("created_at")},
		{name: "number", cursor: "NaN", key: NumberAscSortKey("score")},
		{name: "unknown kind", cursor: "value", key: sortKey{name: "score", direction: true, kind: sortKind(255)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := ScopeFromSortKey(&test.cursor, SortKeys{test.key}, ":")(db.Session(&gorm.Session{DryRun: true}))
			if !errors.Is(result.Error, ErrInvalidCursor) || !strings.Contains(result.Error.Error(), "decode") {
				t.Fatalf("decode error = %v, want wrapped ErrInvalidCursor", result.Error)
			}
		})
	}
	recursiveDecode := "1:NaN"
	result = ScopeFromSortKey(&recursiveDecode, SortKeys{NumberAscSortKey("id"), NumberAscSortKey("score")}, ":")(db.Session(&gorm.Session{DryRun: true}))
	if !errors.Is(result.Error, ErrInvalidCursor) || !strings.Contains(result.Error.Error(), `decode "score"`) {
		t.Fatalf("recursive decode error = %v", result.Error)
	}
	invalidQuotedField := "1"
	result = ScopeFromSortKey(&invalidQuotedField, SortKeys{NumberAscSortKey("users.id.extra")}, ":")(db.Session(&gorm.Session{DryRun: true}))
	if result.Error == nil || !strings.Contains(result.Error.Error(), "invalid GORM identifier") {
		t.Fatalf("cursor identifier error = %v", result.Error)
	}
	for _, field := range []string{".id", "users.", "users.id.extra"} {
		result := ScopeFromSortKey(nil, SortKeys{NumberAscSortKey(field)}, ":")(db.Session(&gorm.Session{DryRun: true}))
		if result.Error == nil || !strings.Contains(result.Error.Error(), "invalid GORM identifier") {
			t.Errorf("field %q error = %v", field, result.Error)
		}
	}
}

// 游标来自客户端，任意内容只能被拒绝或转成参数化条件，不能 panic。
func FuzzScopeFromSortKeyHandlesUntrustedCursor(f *testing.F) {
	f.Add("1700000000|42|abc")
	f.Add("1700000000000000000|42|abc")
	f.Add("x|1e1000000|")
	f.Add("||||")
	keys := SortKeys{TimeDescSortKey("created_at"), NumberAscSortKey("id"), StringAscSortKey("name")}
	db := openTestDB(f)
	f.Fuzz(func(t *testing.T, cursor string) {
		_ = ScopeFromSortKey(&cursor, keys, "|")(db.Session(&gorm.Session{DryRun: true})).Find(&[]map[string]any{})
	})
}

func TestEmptyStringCursorRequiresTieBreaker(t *testing.T) {
	t.Parallel()
	row := scopeRecord{ID: 1}
	for _, key := range []SortKey{StringAscSortKey("name"), StringDescSortKey("name")} {
		if _, err := (SortKeys{key}).GetSortKey(&row, ":"); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("empty %T: %v", key, err)
		}
	}
	db := openTestDB(t)
	if err := db.AutoMigrate(&scopeRecord{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]scopeRecord{row, {ID: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	keys := SortKeys{StringAscSortKey("name"), NumberAscSortKey("id")}
	cursor := ""
	for _, want := range []uint64{1, 2} {
		var page []scopeRecord
		if err := db.Scopes(ScopeFromSortKey(&cursor, keys, ":")).Limit(1).Find(&page).Error; err != nil {
			t.Fatal(err)
		}
		if len(page) != 1 || page[0].ID != want {
			t.Fatalf("cursor %q returned %+v, want id %d", cursor, page, want)
		}
		next, err := keys.GetSortKey(&page[0], ":")
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
	}
}
