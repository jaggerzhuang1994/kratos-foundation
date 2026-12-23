package errors

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 日志字段只接受明确指定的短键和标量，不调用业务对象的 String 或 Marshal 方法。
var logKey = regexp.MustCompile("^[a-z][a-z0-9_]{0,47}$")

// 拦截常见误用，不根据字段名推断任意业务值都安全。
var privateLogKey = regexp.MustCompile(`(^|_)((password|passwd|token|secret|auth|authorization|cookie|otp|private_?key|api_?key|mnemonic|signature|credential|phone|email)s?|body|bodies)($|_)`)

// WithLogFields 附加最多 8 对本地日志字段，不写入响应、Metadata 或错误文本。
// 仅传入可记录的业务摘要，不要传入令牌、个人信息或请求原文。
func (e *Error) WithLogFields(kv ...any) *Error {
	if e == nil {
		return nil
	}
	out := clone(e)
	out.logFields = slices.Clone(e.logFields)
	for len(kv) >= 2 {
		key, _ := kv[0].(string)
		value := kv[1]
		kv = kv[2:]
		if !logKey.MatchString(key) || privateLogKey.MatchString(key) || !logScalar(value) {
			continue
		}
		switch key {
		case "source", "detail", "metadata_keys", "metadata_truncated":
			continue
		}
		name := "error." + key
		i := 0
		for ; i < len(out.logFields); i += 2 {
			if out.logFields[i] == name {
				out.logFields[i+1] = value
				break
			}
		}
		if i == len(out.logFields) && i < 16 {
			out.logFields = append(out.logFields, name, value)
		}
	}
	return out
}

func logScalar(v any) bool {
	switch x := v.(type) {
	case string:
		return len(x) <= 128 && utf8.ValidString(x) && !strings.ContainsAny(x, "=\u2028\u2029") && strings.IndexFunc(x, unicode.IsControl) < 0
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0)
	case float32:
		return logScalar(float64(x))
	}
	return false
}

// LogFields 返回带 error. 前缀的本地日志字段副本，供错误边界使用。
func (e *Error) LogFields() []any {
	if e == nil {
		return nil
	}
	return slices.Clone(e.logFields)
}
