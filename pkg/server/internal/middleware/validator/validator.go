// Package validator 提供 server 私有的请求校验中间件。
package validator

import (
	"context"
	"regexp"
	"strings"

	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/protobuf/proto"
)

// Config 是请求校验中间件对应的 protobuf 配置类型。
type Config = *config_pb.Middleware_Validator

// Validator 创建请求校验中间件，并把 protobuf 校验细节转换为稳定业务错误。
func Validator(config Config) middleware.Middleware {
	if config.GetDisable() {
		return nil
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if validator, ok := req.(interface{ ValidateAll() error }); ok {
				if err := validator.ValidateAll(); err != nil {
					validationErr := errors.ParseValidationError(err)
					rejected := kratos_foundation_pb.ErrorValidator("request invalid").
						WithCause(err).
						WithValidationError(validationErr)
					if _, ok := req.(proto.Message); ok && len(validationErr) != 0 {
						rejected = rejected.WithLogFields(validationFields(validationErr)...)
					}
					return nil, rejected
				}
			}
			return handler(ctx, req)
		}
	}
}

var fieldName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]{0,63}$")
var validationRule = regexp.MustCompile(`^(?:value (?:must be |must |is )?)?(required|in list|inside range|greater than or equal to|less than or equal to|greater than|less than|length|match|embedded message)\b`)

// 仅使用本次 ValidateAll 返回的字段名和固定规则类别。索引可能是用户给出的 map 键。
func validationFields(details []*errors.ValidationError) []any {
	fields := []any{"validation_count", len(details)}
	first := details[0]
	name, _, _ := strings.Cut(first.Field, "[")
	if name != "unknown" && fieldName.MatchString(name) {
		fields = append(fields, "field", name)
	}
	if match := validationRule.FindStringSubmatch(first.Reason); match != nil {
		return append(fields, "rule", strings.ReplaceAll(match[1], " ", "_"))
	}
	return fields
}
