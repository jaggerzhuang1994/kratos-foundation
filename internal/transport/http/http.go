package http

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"mime"
	nethttp "net/http"
	"strings"

	kratosjson "github.com/go-kratos/kratos/v2/encoding/json"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/env"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
)

func init() {
	// 保持 v1 HTTP JSON 契约，避免升级后枚举表示和宽松解析行为发生变化。
	kratosjson.MarshalOptions.AllowPartial = true
	kratosjson.MarshalOptions.UseEnumNumbers = true
	kratosjson.MarshalOptions.EmitUnpopulated = true
	kratosjson.MarshalOptions.EmitDefaultValues = true
	kratosjson.UnmarshalOptions.AllowPartial = true
	kratosjson.UnmarshalOptions.DiscardUnknown = true
}

type errResponse struct {
	// Code 保存业务原因码，区别于 HTTP 响应状态码。
	Code int `json:"code"`
	// Message 保存对外展示的错误消息。
	Message string `json:"message"`
	// Data 保存错误附加数据；未指定时可使用校验错误明细。
	Data any `json:"data"`
	// Reason 保存稳定错误原因标识。
	Reason string `json:"reason"`
	// Metadata 保留错误元数据；err_stack 仅在非正式环境返回，其余内部字段由公开网关过滤。
	Metadata map[string]string `json:"metadata"`
}

// Encoder 返回标准 HTTP 服务端错误编码器；调用方必须显式挂载，不修改全局行为。
func Encoder() kratoshttp.EncodeErrorFunc {
	return func(w nethttp.ResponseWriter, r *nethttp.Request, err error) {
		se := errors.FromError(errors.Normalize(err))
		if se == nil {
			se = errors.New(nethttp.StatusInternalServerError, "UNKNOWN", nethttp.StatusText(nethttp.StatusInternalServerError))
		}
		headers := errorResponseHeaders(se)
		// 网关已经写入的单值头优先。兼容 metadata 也不能再携带上游旧值。
		for _, key := range []string{"Retry-After", "Location", "Content-Location", "Content-Disposition", "Content-Range", "Expires"} {
			if len(w.Header().Values(key)) > 0 {
				headers.Del(key)
			}
		}
		for k, vv := range headers {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}

		httpData := se.HTTPData()
		validationErr := se.ValidationError()
		if len(validationErr) > 0 && httpData == nil {
			httpData = validationErr
		}

		rsp := errResponse{
			Code:     se.ReasonCode(),
			Message:  se.Message,
			Data:     httpData,
			Reason:   se.Reason,
			Metadata: compatibilityMetadata(se, httpData, headers),
		}

		statusCode := int(se.Code)
		body, marshalErr := json.Marshal(rsp)
		if statusCode < 100 || statusCode > 599 || marshalErr != nil {
			body = []byte(internalServerErrorBody)
			statusCode = nethttp.StatusInternalServerError
		}
		// 写入方可能已为原正文设置了长度或摘要。保留当前压缩中间件的编码。
		stripBodyValidators(w.Header())
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(statusCode)
		_, _ = w.Write(body)
	}
}

const (
	legacyHTTPDataMetadataKey   = "http_data"
	legacyHTTPHeaderMetadataKey = "http_header"
	httpHeadersMetadataKey      = "http_headers"
	errStackMetadataKey         = "err_stack"
)

// errorResponseHeaders 合并可转发的业务头，旧 http_header 只补齐多值表示中缺失的项。
func errorResponseHeaders(se *errors.Error) nethttp.Header {
	headers := make(nethttp.Header)
	mergeResponseHeaders(headers, se.HTTPHeaders())
	var legacy map[string]string
	if json.Unmarshal([]byte(se.Metadata[legacyHTTPHeaderMetadataKey]), &legacy) == nil {
		for key, value := range legacy {
			if len(headers.Values(key)) == 0 {
				headers.Set(key, value)
			}
		}
	}
	stripTransportHeaders(headers)
	if errors.HTTPResponseReceived(se) {
		// 上游 Cookie 和跨域策略只供客户端读取，当前服务自行决定对外策略。
		for key := range headers {
			if key == "Set-Cookie" || strings.HasPrefix(key, "Access-Control-") {
				delete(headers, key)
			}
		}
	}
	return headers
}

// receivedErrorHeaders 只从远端错误正文恢复约定的退避提示，已收到的响应头优先。
func receivedErrorHeaders(se *errors.Error, received nethttp.Header) nethttp.Header {
	headers := make(nethttp.Header, len(received))
	mergeResponseHeaders(headers, received)
	if len(headers.Values("Retry-After")) == 0 {
		if retryAfter := errorResponseHeaders(se).Values("Retry-After"); len(retryAfter) > 0 {
			headers["Retry-After"] = retryAfter
		}
	}
	stripTransportHeaders(headers)
	return headers
}

func mergeResponseHeaders(headers, source nethttp.Header) {
	for key, values := range source {
		canonical := nethttp.CanonicalHeaderKey(key)
		headers[canonical] = append(headers[canonical], values...)
	}
}

// stripTransportHeaders 去除上一跳的连接状态和原响应体描述，业务头可以随错误继续转发。
func stripTransportHeaders(headers nethttp.Header) {
	for _, value := range append(headers.Values("Connection"), headers.Values("Proxy-Connection")...) {
		for _, name := range strings.Split(value, ",") {
			headers.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailer", "Transfer-Encoding", "Upgrade",
		"Content-Type", "Content-Encoding", "Date", "Server",
	} {
		headers.Del(name)
	}
	stripBodyValidators(headers)
}

// 重编码后的 JSON 不再对应原表示的长度、摘要或缓存校验信息。
func stripBodyValidators(headers nethttp.Header) {
	for key := range headers {
		switch nethttp.CanonicalHeaderKey(key) {
		case "Content-Length", "Content-Md5", "Digest", "Content-Digest", "Repr-Digest", "Etag", "Last-Modified":
			delete(headers, key)
		}
	}
}

// compatibilityMetadata 保留诊断和旧版响应所需的元数据。重建响应头快照，避免继续传播旧响应体的长度和编码。
func compatibilityMetadata(se *errors.Error, httpData any, headers nethttp.Header) map[string]string {
	metadata := maps.Clone(se.Metadata)
	if metadata == nil {
		metadata = make(map[string]string, 2)
	}
	delete(metadata, errStackMetadataKey)
	if env.ExposeDiagnostics() {
		if stack := se.CapturedStack(); stack != "" {
			metadata[errStackMetadataKey] = stack
		}
	}
	if httpData != nil {
		if encoded, err := json.Marshal(httpData); err == nil {
			metadata[legacyHTTPDataMetadataKey] = string(encoded)
		}
	}
	delete(metadata, legacyHTTPHeaderMetadataKey)
	delete(metadata, httpHeadersMetadataKey)
	// Set-Cookie 仍可作为响应头发送，JSON 正文不镜像 cookie。
	headers = headers.Clone()
	headers.Del("Set-Cookie")
	if len(headers) > 0 {
		multi, _ := json.Marshal(headers)
		metadata[httpHeadersMetadataKey] = string(multi)
		// v1 读取单值头，v2 仍保留完整的多值响应头。
		legacy := make(map[string]string, len(headers))
		for key, values := range headers {
			if len(values) > 0 {
				legacy[key] = values[0]
			}
		}
		single, _ := json.Marshal(legacy)
		metadata[legacyHTTPHeaderMetadataKey] = string(single)
	}
	return metadata
}

const internalServerErrorBody = `{"code":500,"message":"Internal Server Error","data":null,"reason":"UNKNOWN","metadata":{}}`

const maxErrorBodySize = 1 << 20

// Decoder 返回标准 HTTP 客户端错误解码器；非成功响应最多读取 1 MiB + 1 字节并关闭响应体。
func Decoder() kratoshttp.DecodeErrorFunc {
	return func(_ context.Context, res *nethttp.Response) error {
		if res.StatusCode >= 200 && res.StatusCode <= 299 {
			return nil
		}
		defer res.Body.Close()

		// 以实际读取量判定上限，兼容 chunked 或不可信的 Content-Length。
		data, err := io.ReadAll(io.LimitReader(res.Body, maxErrorBodySize+1))
		if len(data) > maxErrorBodySize {
			return errors.New(res.StatusCode, "", res.Status).
				WithCause(fmt.Errorf("http error response body exceeds %d bytes", maxErrorBodySize))
		}
		if err != nil {
			// 连接生命周期也可中断读体。此时错误表示本地取消，已收到的状态仅供观测。
			if stderrors.Is(err, context.Canceled) || stderrors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return errors.New(res.StatusCode, "", res.Status).WithCause(err)
		}
		decoded, err := decodeErrorResponse(res, data)
		if err != nil {
			// 仅附加媒体类型和实际字节数，避免参数、正文或调试预览进入日志。
			mediaType, _, parseErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
			if parseErr != nil || !strings.Contains(mediaType, "/") {
				mediaType = "unknown"
			}
			cause := fmt.Errorf("decode http error body (content-type=%s, bytes=%d): %w", mediaType, len(data), err)
			decoded = errors.NewHTTPResponseError(res.StatusCode, "", res.Status).WithCause(cause)
		}
		// 已完整收到的错误响应共用同一套头部过滤规则，与正文格式无关。
		headers := receivedErrorHeaders(decoded, res.Header)
		delete(decoded.Metadata, legacyHTTPHeaderMetadataKey)
		delete(decoded.Metadata, httpHeadersMetadataKey)
		return decoded.WithHTTPHeaders(headers)
	}
}

func decodeErrorResponse(res *nethttp.Response, body []byte) (*errors.Error, error) {
	var wire *struct {
		Code     *int              `json:"code"`
		Message  string            `json:"message"`
		Data     json.RawMessage   `json:"data"`
		Reason   string            `json:"reason"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return nil, err
	}
	if wire == nil {
		return nil, fmt.Errorf("http error response is null")
	}
	se := errors.NewHTTPResponseError(res.StatusCode, wire.Reason, wire.Message).WithMetadata(wire.Metadata)
	// 仅当顶层字段缺失时读旧字段，显式的 0 和 null 保持原义。
	if wire.Code != nil {
		se = se.WithReasonCode(*wire.Code)
	}
	if len(wire.Data) == 0 {
		wire.Data = json.RawMessage(wire.Metadata[legacyHTTPDataMetadataKey])
	}
	if json.Valid(wire.Data) {
		se = se.WithHTTPData(wire.Data)
	}
	return se, nil
}
