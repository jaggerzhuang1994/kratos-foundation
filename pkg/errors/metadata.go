package errors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errstatus"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"
)

// PublicMetadata 返回可对外暴露的元数据副本，并过滤框架私有字段。
func (e *Error) PublicMetadata() map[string]string {
	if e == nil {
		return nil
	}
	md := make(map[string]string, len(e.Metadata))
	for k, v := range e.Metadata {
		if isPrivateMetadata(k) {
			continue
		}
		md[k] = v
	}
	return md
}

// isPrivateMetadata 判断字段是否只供框架内部的错误传输与呈现使用。
func isPrivateMetadata(key string) bool {
	switch key {
	case mdErrStackKey,
		mdLegacyHTTPHeaderKey,
		mdReasonCodeKey,
		mdHTTPCodeKey,
		mdHTTPDataKey,
		mdHTTPHeadersKey,
		mdValidationErrorKey:
		return true
	default:
		return false
	}
}

// WithMetadata 返回合并元数据后的错误副本，不修改原错误。
func (e *Error) WithMetadata(md map[string]string) *Error {
	err := clone(e)
	maps.Copy(err.Metadata, md)
	return err
}

// WithErrStack 返回附带调用栈的错误副本，默认从调用点开始记录。
func (e *Error) WithErrStack(optionalSkip ...int) *Error {
	// 默认跳过 runtime.Callers、栈辅助函数和本方法，使首帧直接指向业务调用点。
	var skip = 3
	if len(optionalSkip) > 0 {
		skip = optionalSkip[0]
	}
	err := clone(e)
	err.Metadata[mdErrStackKey] += fmt.Sprintf("%+v", callers(skip))
	return err
}

// 文件名含 .go 最多 255 字节，行号最多 10 位。只读取首帧，不在后续诊断文本里搜索。
var firstFrame = regexp.MustCompile(`^\n[^\r\n]+\n\t(?:[^\r\n]*[/\\])?([A-Za-z0-9_.-]{1,252}\.go:[1-9][0-9]{0,9})(?:\n|$)`)

// SourceLocation 返回本地文件名和行号。内部故障优先使用单条原因链上最早的业务栈。
func (e *Error) SourceLocation() string {
	if e == nil || e.receivedHTTPStatus || e.receivedGRPCStack || e.gatewayStatus {
		return ""
	}
	// 归一化的超时已经丢弃原业务状态，不再从原因链取回那个状态的来源。
	timeout := e.Code == http.StatusGatewayTimeout && e.Reason == "DEADLINE_EXCEEDED" && errtree.Is(e.cause, context.DeadlineExceeded)
	if e.Code >= 500 && !timeout {
		return failureSource(e)
	}
	return sourceLine(e.Metadata[mdErrStackKey])
}

func sourceLine(raw string) string {
	if frame := firstFrame.FindStringSubmatch(raw); frame != nil {
		return frame[1]
	}
	return ""
}

// ErrStack 返回已保存的调用栈和底层原因。
func (e *Error) ErrStack() string {
	return e.errStack("")
}

func (e *Error) errStack(known string) string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	if stack := e.Metadata[mdErrStackKey]; stack != "" && !strings.Contains(known, stack) {
		_, _ = fmt.Fprintf(&b, "%s\n", stack)
	}
	if detail := causeDiagnostics(e.cause, known+b.String()); detail != "" {
		_, _ = fmt.Fprintf(&b, "Cause by: %s", detail)
	}
	return b.String()
}

// CapturedStack 返回错误链中已采集或已收到的诊断栈，保留 HTTP 出口的既有语义。
// 只读取 err_stack，底层 cause 的原文由 ErrStack 在本地诊断时展开。
func (e *Error) CapturedStack() string {
	if e == nil {
		return ""
	}
	var captured strings.Builder
	appendCapturedStack(&captured, e)
	return captured.String()
}

func appendCapturedStack(captured *strings.Builder, err error) {
	if errtree.IsNil(err) {
		return
	}
	stack := storedStack(err)
	if stack != "" && !strings.Contains(captured.String(), stack) {
		if captured.Len() != 0 && !strings.HasSuffix(captured.String(), "\n") && !strings.HasPrefix(stack, "\n") {
			captured.WriteByte('\n')
		}
		captured.WriteString(stack)
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		appendCapturedStack(captured, wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		for _, cause := range wrapped.Unwrap() {
			appendCapturedStack(captured, cause)
		}
	}
}

// WithReasonCode 返回携带业务错误码的错误副本。
func (e *Error) WithReasonCode(reasonCode int) *Error {
	err := clone(e)
	err.Metadata[mdReasonCodeKey] = strconv.Itoa(reasonCode)
	return err
}

// ReasonCode 返回业务错误码；未设置或格式无效时回退到 HTTP 状态码。
func (e *Error) ReasonCode() int {
	if e == nil {
		return http.StatusOK
	}
	if e.Metadata == nil || e.Metadata[mdReasonCodeKey] == "" {
		return int(e.Code)
	}
	reasonCode, convErr := strconv.Atoi(e.Metadata[mdReasonCodeKey])
	if convErr != nil {
		return int(e.Code)
	}
	return reasonCode
}

// WithHTTPData 返回携带 HTTP 响应数据快照的错误副本。
func (e *Error) WithHTTPData(data any) *Error {
	err := clone(e)
	err.httpData = cloneHTTPData(data)
	delete(err.Metadata, mdHTTPDataKey)
	return err
}

// HTTPData 返回 HTTP 错误响应数据的独立副本。
func (e *Error) HTTPData() any {
	if e == nil {
		return nil
	}
	return cloneHTTPData(e.httpData)
}

// cloneHTTPData 通过 JSON 边界复制可传输数据；不可编码值保留给编码器统一报错。
func cloneHTTPData(data any) any {
	// 普通错误通常没有附加数据，无需为 nil 构建 JSON 编解码器。
	if data == nil {
		return nil
	}
	encoded, marshalErr := json.Marshal(data)
	if marshalErr != nil {
		return data
	}
	var snapshot any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	// 保留数字原文，避免大整数和高精度小数在复制时被 float64 舍入。
	decoder.UseNumber()
	if unmarshalErr := decoder.Decode(&snapshot); unmarshalErr != nil {
		return data
	}
	return snapshot
}

// WithHTTPHeaders 返回合并 HTTP 响应头后的错误副本，并去除重复值。
func (e *Error) WithHTTPHeaders(headers http.Header) *Error {
	err := clone(e)
	mergedHeaders := err.HTTPHeaders()
	for k, v := range headers {
		for _, vv := range v {
			if !slices.Contains(mergedHeaders.Values(k), vv) {
				mergedHeaders.Add(k, vv)
			}
		}
	}
	jsonData, _ := json.Marshal(mergedHeaders)
	err.Metadata[mdHTTPHeadersKey] = string(jsonData)
	return err
}

// HTTPHeaders 返回 HTTP 错误响应头副本；缺失或损坏时返回空集合。
func (e *Error) HTTPHeaders() http.Header {
	if e == nil || e.Metadata == nil || e.Metadata[mdHTTPHeadersKey] == "" {
		return http.Header{}
	}
	headers := http.Header{}
	_ = json.Unmarshal([]byte(e.Metadata[mdHTTPHeadersKey]), &headers)
	return headers
}

// WithValidationError 返回携带结构化参数校验失败信息的错误副本。
func (e *Error) WithValidationError(validationError []*ValidationError) *Error {
	err := clone(e)

	data, _ := json.Marshal(validationError)
	err.Metadata[mdValidationErrorKey] = string(data)
	return err
}

// ValidationError 返回错误中携带的结构化参数校验失败信息。
func (e *Error) ValidationError() []*ValidationError {
	if e == nil || e.Metadata == nil || e.Metadata[mdValidationErrorKey] == "" {
		return nil
	}

	var errs []*ValidationError
	_ = json.Unmarshal([]byte(e.Metadata[mdValidationErrorKey]), &errs)
	return errs
}

// ErrStack 返回错误链中保存的调用栈和原因。
func ErrStack(err error) string {
	if errtree.IsNil(err) {
		return ""
	}
	if failureSource(err) != "" && errstatus.Resolve(err).Local == nil {
		return causeDiagnostics(err, "")
	}
	return FromError(err).ErrStack()
}

// ReasonCode 返回错误链中的业务错误码；nil 表示成功。
func ReasonCode(err error) int {
	if errtree.IsNil(err) {
		return 200
	}
	return FromError(err).ReasonCode()
}

// HTTPData 返回错误链携带的 HTTP 响应数据。
func HTTPData(err error) any {
	if errtree.IsNil(err) {
		return nil
	}
	return FromError(err).HTTPData()
}

// HTTPHeaders 返回错误链携带的 HTTP 响应头。
func HTTPHeaders(err error) http.Header {
	if errtree.IsNil(err) {
		return http.Header{}
	}
	return FromError(err).HTTPHeaders()
}

func storedStack(err error) string {
	if captured, ok := err.(*stackError); ok {
		return fmt.Sprintf("%+v", captured.frames)
	}
	if local, ok := err.(errstatus.Structured); ok {
		return local.GetMetadata()[mdErrStackKey]
	}
	if remote, ok := err.(interface{ GRPCStatus() *status.Status }); ok {
		if state := remote.GRPCStatus(); state != nil {
			for _, detail := range state.Details() {
				if info, ok := detail.(*errdetails.ErrorInfo); ok {
					return info.Metadata[mdErrStackKey]
				}
			}
		}
	}
	return ""
}

// causeDiagnostics 展开包装链中的远端诊断，避免普通 %w 包装丢失 gRPC details。
// 已出现在上层诊断中的内容不再追加，防止透明转发时重复堆叠远端栈。
func causeDiagnostics(err error, known string) string {
	if errtree.IsNil(err) {
		return ""
	}
	if local, ok := err.(*Error); ok {
		return local.Error() + local.errStack(known)
	}
	text := fmt.Sprintf("%+v", err)
	appendDiagnostic := func(value string) {
		if value != "" && !strings.Contains(known, value) && !strings.Contains(text, value) {
			text += "\n" + value
		}
	}
	if stack := storedStack(err); stack != "" && strings.Contains(known, stack) {
		// 旧版错误的 %+v 已包含其原始栈，保留其余原因文本。
		text = strings.Replace(text, stack, "", 1)
	} else {
		appendDiagnostic(stack)
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok && wrapped.Unwrap() != nil {
		appendDiagnostic(causeDiagnostics(wrapped.Unwrap(), known+text))
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if child != nil {
				appendDiagnostic(causeDiagnostics(child, known+text))
			}
		}
	}
	return text
}
