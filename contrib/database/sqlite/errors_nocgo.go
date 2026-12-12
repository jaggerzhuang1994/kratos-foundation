//go:build !cgo

package sqlite

// 未启用 CGO 时 go-sqlite3 只有占位驱动，不提供 sqlite3.Error 类型。
func classifyError(error) error {
	return nil
}
