package http

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"

	kratosjson "github.com/go-kratos/kratos/v2/encoding/json"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestJSONCodecPreservesV1Contract(t *testing.T) {
	t.Run("marshal", func(t *testing.T) {
		protocol := config_pb.Protocol_HTTP
		encoded, err := kratosjson.MarshalOptions.Marshal(&config_pb.ClientOption{Protocol: &protocol})
		if err != nil {
			t.Fatal(err)
		}
		body := string(encoded)
		if !strings.Contains(body, `"protocol":1`) || !strings.Contains(body, `"target":""`) {
			t.Fatalf("JSON response = %s, want numeric enum and default fields", body)
		}
	})

	t.Run("partial messages", func(t *testing.T) {
		message := newRequiredMessage(t)
		if _, err := kratosjson.MarshalOptions.Marshal(message); err != nil {
			t.Fatalf("marshal partial message: %v", err)
		}
		if err := kratosjson.UnmarshalOptions.Unmarshal([]byte(`{"future":true}`), message); err != nil {
			t.Fatalf("unmarshal partial message with unknown field: %v", err)
		}
	})

	if !kratosjson.MarshalOptions.EmitDefaultValues {
		t.Error("EmitDefaultValues is false, want v1-compatible true")
	}
}

func newRequiredMessage(t *testing.T) *dynamicpb.Message {
	t.Helper()
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:    protoString("v1_json_contract.proto"),
		Package: protoString("v1_json_contract"),
		Syntax:  protoString("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: protoString("RequiredMessage"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name:   protoString("id"),
				Number: protoInt32(1),
				Label:  descriptorpb.FieldDescriptorProto_LABEL_REQUIRED.Enum(),
				Type:   descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
			}},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return dynamicpb.NewMessage(file.Messages().ByName("RequiredMessage"))
}

func protoString(value string) *string { return &value }

func protoInt32(value int32) *int32 { return &value }

func TestEncoderEncodesFoundationErrorAndHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	err := foundationerrors.New(http.StatusTooManyRequests, "RATE_LIMITED", "slow down").WithReasonCode(42).WithMetadata(map[string]string{"request_id": "r1"}).WithHTTPData(map[string]string{"retry": "later"}).WithHTTPHeaders(http.Header{"Retry-After": {"5"}})
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), err)
	if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") != "5" {
		t.Fatalf("status=%d headers=%v", recorder.Code, recorder.Header())
	}
	if got := recorder.Body.String(); !strings.Contains(got, `"code":42`) || !strings.Contains(got, `"request_id":"r1"`) || !strings.Contains(got, `"reason_code":"42"`) || !strings.Contains(got, `"retry":"later"`) {
		t.Fatalf("unexpected body: %s", got)
	}
}

func TestEncoderBackfillsV1HTTPErrorMetadata(t *testing.T) {
	recorder := httptest.NewRecorder()
	err := foundationerrors.New(http.StatusConflict, "CONFLICT", "conflict").
		WithReasonCode(40901).
		WithHTTPData(map[string]any{"id": json.Number("9007199254740993")}).
		WithHTTPHeaders(http.Header{"Retry-After": {"5", "7"}})

	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), err)

	var response errResponse
	if decodeErr := json.Unmarshal(recorder.Body.Bytes(), &response); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if got := response.Metadata["http_data"]; got != `{"id":9007199254740993}` {
		t.Fatalf("legacy http_data = %q", got)
	}
	if got := response.Metadata["http_header"]; got != `{"Retry-After":"5"}` {
		t.Fatalf("legacy http_header = %q", got)
	}
	if got := response.Metadata["http_headers"]; got != `{"Retry-After":["5","7"]}` {
		t.Fatalf("v2 http_headers = %q", got)
	}
}

func TestEncoderMapsUnknownErrorAndGatesDiagnosticsByEnvironment(t *testing.T) {
	for _, test := range []struct {
		env, debug string
		exposed    bool
	}{
		{env: "local", exposed: true},
		{env: "test", exposed: true},
		{env: "pre", exposed: false},
		{env: "pre", debug: "true", exposed: true},
		{env: "prod", debug: "true", exposed: false},
	} {
		t.Run(test.env+"/"+test.debug, func(t *testing.T) {
			t.Setenv("APP_ENV", test.env)
			t.Setenv("APP_DEBUG", cmp.Or(test.debug, "false"))
			recorder := httptest.NewRecorder()
			Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), errors.New("sql: password=private"))
			var response errResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusInternalServerError || response.Message != http.StatusText(http.StatusInternalServerError) {
				t.Fatalf("status=%d response=%+v", recorder.Code, response)
			}
			if _, ok := response.Metadata["err_stack"]; ok != test.exposed {
				t.Fatalf("err_stack present=%v, want %v: %+v", ok, test.exposed, response.Metadata)
			}
			if strings.Contains(recorder.Body.String(), "password=private") {
				t.Fatalf("private cause leaked in response: %s", recorder.Body.String())
			}
		})
	}
}

func TestDecoderReadsV1HTTPErrorContractAndClosesBody(t *testing.T) {
	body := &trackingReadCloser{Reader: strings.NewReader(`{"code":17,"message":"bad","data":{"field":"name"},"reason":"INVALID","metadata":{"public":"yes","reason_code":"17","http_data":"{\"field\":\"name\"}","http_headers":"{\"Retry-After\":[\"3\"]}"}}`)}
	err := Decoder()(context.Background(), &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Header: http.Header{"X-Trace": {"t"}}, Body: body})
	se := foundationerrors.FromError(err)
	if se == nil || se.Reason != "INVALID" || se.ReasonCode() != 17 || se.PublicMetadata()["public"] != "yes" || se.HTTPHeaders().Get("Retry-After") != "3" || se.HTTPHeaders().Get("X-Trace") != "t" || !body.closed {
		t.Fatalf("decoded=%v closed=%t", se, body.closed)
	}
	if Decoder()(context.Background(), &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("ignored"))}) != nil {
		t.Fatal("successful response returned an error")
	}
}

func TestDecoderRestoresLegacyMetadataAndPrefersExplicitFields(t *testing.T) {
	const legacy = `"reason":"LEGACY","metadata":{"reason_code":"40901","http_data":"{\"id\":9007199254740993}","http_header":"{\"Retry-After\":\"3\",\"Content-Length\":\"1\"}"}`
	for _, tc := range []struct {
		name, fields, data string
		code               int
	}{
		{name: "metadata only", fields: legacy, data: `{"id":9007199254740993}`, code: 40901},
		{name: "explicit code and null", fields: `"code":0,"data":null,` + legacy, data: `null`, code: 0},
		{name: "explicit data", fields: `"code":40902,"data":{"field":"name"},` + legacy, data: `{"field":"name"}`, code: 40902},
		{
			name:   "null v2 headers",
			fields: strings.Replace(legacy, `"metadata":{`, `"metadata":{"http_headers":"null",`, 1),
			data:   `{"id":9007199254740993}`, code: 40901,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			recorder.Header().Set("Content-Length", "1")
			recorder.WriteHeader(http.StatusConflict)
			_, _ = recorder.WriteString("{" + tc.fields + "}")
			upstream := recorder.Result()
			se := foundationerrors.FromError(Decoder()(t.Context(), upstream))
			data, err := json.Marshal(se.HTTPData())
			if err != nil || string(data) != tc.data || se.Code != http.StatusConflict || se.ReasonCode() != tc.code {
				t.Fatalf("decoded %v data=%s err=%v", se, data, err)
			}
			if headers := se.HTTPHeaders(); headers.Get("Retry-After") != "3" || headers.Get("Content-Length") != "" || upstream.Header.Get("Content-Length") != "1" {
				t.Fatalf("decoded headers=%v, upstream=%v", headers, upstream.Header)
			}
		})
	}
}

func TestEncoderRecomputesLengthAndKeepsBusinessHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Length", "2")
	err := foundationerrors.New(422, "VALIDATOR", "invalid").
		WithHTTPHeaders(http.Header{"Content-Length": {"1"}, "Retry-After": {"3", "5"}})
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), err)
	var response errResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if recorder.Header().Get("Content-Length") != "" || strings.Contains(response.Metadata["http_header"], "Content-Length") ||
		strings.Contains(response.Metadata["http_headers"], "Content-Length") {
		t.Fatalf("stale response length survived: %+v, body=%s", recorder.Header(), recorder.Body)
	}
	if !strings.Contains(response.Metadata["http_header"], `"Retry-After":"3"`) || strings.Join(recorder.Header().Values("Retry-After"), ",") != "3,5" {
		t.Fatalf("business headers lost: %+v, body=%s", recorder.Header(), recorder.Body)
	}
}

func TestForwardedLegacyErrorKeepsBusinessHeadersWithoutTransportHeaders(t *testing.T) {
	body := `{"message":"invalid","reason":"VALIDATOR","metadata":{"http_header":"{\"content-encoding\":\"gzip\",\"retry-after\":\"3\",\"content-length\":\"99\",\"connection\":\"X-Legacy-Hop\",\"X-Legacy-Hop\":\"legacy\"}"}}`
	upstream := &http.Response{
		StatusCode: http.StatusUnprocessableEntity,
		Status:     "422 Unprocessable Entity",
		Body:       io.NopCloser(strings.NewReader(body)),
		Header: http.Header{
			"Connection": {"X-Wire-Hop, Keep-Alive"}, "X-Wire-Hop": {"upstream"},
			"Date": {"old-date"}, "Content-Type": {"application/json"},
			"Set-Cookie": {"session=synthetic; HttpOnly"}, "Transfer-Encoding": {"chunked"},
		},
	}
	decoded := Decoder()(t.Context(), upstream)
	se := foundationerrors.FromError(decoded)
	for _, key := range []string{"Content-Length", "Content-Encoding", "Content-Type", "Connection", "X-Legacy-Hop", "X-Wire-Hop", "Date", "Transfer-Encoding"} {
		if se.HTTPHeaders().Get(key) != "" || strings.Contains(strings.ToLower(se.Metadata["http_header"]), strings.ToLower(key)) {
			t.Fatalf("stale %s survives decoding: %v", key, se.HTTPHeaders())
		}
	}
	for _, currentEncoding := range []string{"", "gzip"} {
		// 当前响应的压缩中间件仍可以设置自己的 Content-Encoding。
		recorder := httptest.NewRecorder()
		if currentEncoding != "" {
			recorder.Header().Set("Content-Encoding", currentEncoding)
		}
		Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), decoded)
		var response errResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if recorder.Header().Get("Content-Encoding") != currentEncoding || recorder.Header().Get("Retry-After") != "3" ||
			recorder.Header().Get("Set-Cookie") != "" || recorder.Header().Get("Date") != "" ||
			strings.Contains(recorder.Body.String(), "session=synthetic") || strings.Contains(strings.ToLower(recorder.Body.String()), "transfer-encoding") {
			t.Fatalf("forwarded headers=%v, metadata=%v", recorder.Header(), response.Metadata)
		}
	}
}

func TestReencodedErrorUsesCurrentResponsePolicy(t *testing.T) {
	for _, body := range []string{`{"message":"busy"}`, "busy", ""} {
		t.Run(body, func(t *testing.T) {
			upstream := http.Header{
				"Set-Cookie":                       {"upstream=1", "upstream=2"},
				"access-control-allow-origin":      {"https://upstream.example"},
				"Access-Control-Allow-Credentials": {"true"},
				"Retry-After":                      {"30"}, "X-Request-Id": {"trace"},
			}
			stale := []string{"ETag", "Digest", "Content-MD5", "Content-Digest", "Repr-Digest", "Last-Modified"}
			for _, name := range stale {
				upstream.Set(name, "stale")
			}
			err := Decoder()(t.Context(), &http.Response{
				StatusCode: 503, Status: "503 Service Unavailable", Header: upstream,
				Body: io.NopCloser(strings.NewReader(body)),
			})
			received := foundationerrors.HTTPHeaders(err)
			if !slices.Equal(received.Values("Set-Cookie"), upstream.Values("Set-Cookie")) {
				t.Fatal("caller lost upstream cookies")
			}
			w := httptest.NewRecorder()
			w.Header().Set("Access-Control-Allow-Origin", "https://local.example")
			w.Header().Add("Set-Cookie", "local=1")
			for _, name := range stale {
				w.Header().Set(name, "stale")
			}
			Encoder()(w, httptest.NewRequest(http.MethodGet, "/", nil), fmt.Errorf("relay: %w", err))
			for _, name := range stale {
				if received.Get(name) != "" || w.Header().Get(name) != "" || upstream.Get(name) != "stale" {
					t.Errorf("stale or mutated %s: received=%v, outgoing=%v", name, received, w.Header())
				}
			}
			if !slices.Equal(w.Header().Values("Access-Control-Allow-Origin"), []string{"https://local.example"}) ||
				w.Header().Get("Access-Control-Allow-Credentials") != "" ||
				!slices.Equal(w.Header().Values("Set-Cookie"), []string{"local=1"}) ||
				w.Header().Get("Retry-After") != "30" || w.Header().Get("X-Request-Id") != "trace" {
				t.Errorf("unexpected forwarded headers: %v", w.Header())
			}
			for _, value := range []string{"stale", "access-control-", "upstream=", "local=1"} {
				if strings.Contains(strings.ToLower(w.Body.String()), value) {
					t.Errorf("response body contains %q: %s", value, w.Body)
				}
			}
		})
	}
}

func TestEncoderKeepsLocalCookies(t *testing.T) {
	cookies := []string{"local=1", "second=2"}
	err := foundationerrors.New(401, "AUTH", "login").WithHTTPHeaders(http.Header{"Set-Cookie": cookies})
	w := httptest.NewRecorder()
	Encoder()(w, httptest.NewRequest(http.MethodGet, "/", nil), err)
	if !slices.Equal(w.Header().Values("Set-Cookie"), cookies) || strings.Contains(w.Body.String(), "local=1") {
		t.Fatalf("local cookies changed: %v, %s", w.Header(), w.Body)
	}
}

func TestDecoderPrefersWireHeadersOverMetadata(t *testing.T) {
	wire, err := json.Marshal(errResponse{
		Code: 40901, Message: "conflict", Reason: "CONFLICT",
		Metadata: map[string]string{
			"http_header":  `{"Retry-After":"3","X-Legacy-Only":"metadata","Connection":"X-Wire"}`,
			"http_headers": `{"Retry-After":["3","5"],"X-Multi-Only":["metadata"]}`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	upstream := &http.Response{
		StatusCode: http.StatusConflict,
		Header:     http.Header{"Retry-After": {"7", "9"}, "X-Wire": {"observed"}},
		Body:       io.NopCloser(strings.NewReader(string(wire))),
	}
	decoded := Decoder()(t.Context(), upstream)
	recorder := httptest.NewRecorder()
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), decoded)
	for _, headers := range []http.Header{foundationerrors.HTTPHeaders(decoded), recorder.Header()} {
		if !slices.Equal(headers.Values("Retry-After"), []string{"7", "9"}) || headers.Get("X-Wire") != "observed" {
			t.Fatalf("response headers lost the wire values: %v", headers)
		}
		if headers.Get("X-Legacy-Only") != "" || headers.Get("X-Multi-Only") != "" {
			t.Fatalf("response headers were added from error metadata: %v", headers)
		}
	}
	for _, name := range []string{"X-Legacy-Only", "X-Multi-Only"} {
		if strings.Contains(recorder.Body.String(), name) {
			t.Fatalf("discarded header %s was mirrored into the next error body", name)
		}
	}
}

func TestEncoderKeepsLegacyErrorDataConsistent(t *testing.T) {
	err := foundationerrors.New(http.StatusConflict, "CONFLICT", "conflict").
		WithHTTPData(map[string]string{"field": "latest"}).
		WithMetadata(map[string]string{"http_data": `{"field":"old"}`})
	recorder := httptest.NewRecorder()
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), err)
	var response errResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Metadata["http_data"] != `{"field":"latest"}` {
		t.Fatalf("legacy payload does not match data: %s", recorder.Body)
	}
}

func TestEncoderPrefersGatewaySingletonHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Retry-After", "99")
	w.Header().Add("Www-Authenticate", "Basic")
	err := foundationerrors.NewHTTPResponseError(503, "BUSY", "busy").WithHTTPHeaders(http.Header{
		"Retry-After": {"3"}, "Www-Authenticate": {"Bearer"}, "X-Trace": {"a", "b"},
	})
	Encoder()(w, httptest.NewRequest(http.MethodGet, "/", nil), err)
	if !slices.Equal(w.Header().Values("Retry-After"), []string{"99"}) ||
		!slices.Equal(w.Header().Values("Www-Authenticate"), []string{"Basic", "Bearer"}) ||
		!slices.Equal(w.Header().Values("X-Trace"), []string{"a", "b"}) {
		t.Fatalf("outgoing headers = %v", w.Header())
	}
	var body errResponse
	if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
		t.Fatal(e)
	}
	for _, key := range []string{"http_header", "http_headers"} {
		if strings.Contains(body.Metadata[key], "Retry-After") {
			t.Fatalf("stale retry metadata: %s", body.Metadata[key])
		}
	}
	if err.HTTPHeaders().Get("Retry-After") != "3" {
		t.Fatal("mutated upstream headers")
	}
}

func TestDecoderSafeDiagnostics(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	const raw = "<html>synthetic-private</html>"
	for _, tc := range []struct{ header, want string }{
		{"text/html; charset=utf-8", "text/html"}, {"", "unknown"}, {"invalid synthetic-private", "unknown"},
	} {
		res := &http.Response{StatusCode: 502, Status: "502 Bad Gateway", Header: http.Header{"Content-Type": {tc.header}}, Body: io.NopCloser(strings.NewReader(raw))}
		err := Decoder()(request.WithDebug(t.Context()), res)
		cause := errors.Unwrap(err)
		var syntax *json.SyntaxError
		if !errors.As(cause, &syntax) || !strings.Contains(cause.Error(), fmt.Sprintf("content-type=%s, bytes=%d", tc.want, len(raw))) || strings.Contains(cause.Error(), "synthetic-private") {
			t.Errorf("unsafe or missing diagnostics: %v", cause)
		}
	}
}

func TestDecoderFallsBackForMalformedBody(t *testing.T) {
	for _, body := range []string{"not-json", "null", ""} {
		t.Run(body, func(t *testing.T) {
			response := &http.Response{
				StatusCode: http.StatusBadGateway,
				Status:     "502 Bad Gateway",
				Header: http.Header{
					"Retry-After": {"18"}, "X-Request-Id": {"test"},
					"Connection": {"X-Hop"}, "X-Hop": {"drop"}, "Content-Encoding": {"gzip"},
				},
				Body: io.NopCloser(strings.NewReader(body)),
			}
			err := Decoder()(t.Context(), response)
			se := foundationerrors.FromError(err)
			if se == nil || se.Code != http.StatusBadGateway || se.Message != "502 Bad Gateway" || se.Unwrap() == nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !foundationerrors.HTTPResponseReceived(err) {
				t.Fatal("complete error was marked as interrupted")
			}
			w := httptest.NewRecorder()
			Encoder()(w, httptest.NewRequest(http.MethodGet, "/", nil), err)
			for _, h := range []http.Header{se.HTTPHeaders(), w.Header()} {
				if h.Get("Retry-After") != "18" || h.Get("X-Request-Id") != "test" ||
					h.Get("Connection") != "" || h.Get("X-Hop") != "" || h.Get("Content-Encoding") != "" {
					t.Fatalf("unexpected forwarded headers: %v", h)
				}
			}
		})
	}
}

func TestGatewayDistinguishesPartialHTTPErrorFromDeliveredError(t *testing.T) {
	ctx := t.Context()
	body, writer := io.Pipe()
	t.Cleanup(func() {
		if err := body.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := writer.CloseWithError(context.DeadlineExceeded); err != nil {
		t.Fatal(err)
	}
	response := &http.Response{StatusCode: 499, Status: "499 Client Closed Request", Body: body}
	partialErr := Decoder()(ctx, response)
	if !errors.Is(partialErr, context.DeadlineExceeded) || foundationerrors.HTTPResponseReceived(partialErr) ||
		foundationerrors.Code(foundationerrors.Normalize(partialErr)) != http.StatusGatewayTimeout {
		t.Fatalf("partial response state = %v", partialErr)
	}
	upstream := foundationerrors.UpstreamResult{ContextErr: context.DeadlineExceeded}
	if gatewayErr := foundationerrors.NormalizeGateway(ctx, partialErr, upstream); foundationerrors.Code(gatewayErr) != 504 {
		t.Fatalf("partial response masked the outbound deadline: %v", gatewayErr)
	}

	for _, tc := range []struct{ name, body string }{
		{name: "structured", body: `{"reason":"CLIENT_CANCELED","message":"Client Closed Request"}`},
		{name: "plain text", body: "closed by upstream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response.Body = io.NopCloser(strings.NewReader(tc.body))
			completeErr := Decoder()(t.Context(), response)
			gatewayErr := foundationerrors.NormalizeGateway(t.Context(), completeErr, upstream)
			if !foundationerrors.HTTPResponseReceived(completeErr) ||
				foundationerrors.Code(gatewayErr) != 502 || foundationerrors.Reason(gatewayErr) != "UPSTREAM_CANCELED" {
				t.Fatalf("late deadline masked the complete upstream cancellation: %v", gatewayErr)
			}
		})
	}
}

func TestErrorDataRoundTripPreservesLargeNumbers(t *testing.T) {
	const data = `{"id":9007199254740993,"values":[-9223372036854775808,18446744073709551615,1.234567890123456789]}`
	recorder := httptest.NewRecorder()
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil),
		foundationerrors.New(400, "INVALID", "invalid").WithHTTPData(json.RawMessage(data)))
	decoded := Decoder()(t.Context(), recorder.Result())
	encoded, err := json.Marshal(foundationerrors.HTTPData(decoded))
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != data {
		t.Fatalf("round trip data = %s, want %s", encoded, data)
	}
}

type trackingReadCloser struct {
	io.Reader
	closed bool
}

func (r *trackingReadCloser) Close() error { r.closed = true; return nil }

func TestDecoderLimitsActualErrorBodyReadAndClosesBody(t *testing.T) {
	for _, length := range []int64{-1, 1, 16 << 20} {
		t.Run(strconv.FormatInt(length, 10), func(t *testing.T) {
			body := &countingErrorBody{remaining: 16 << 20}
			err := Decoder()(t.Context(), &http.Response{StatusCode: 502, Status: "502 Bad Gateway", ContentLength: length, Body: body})
			if body.read > (1<<20)+1 {
				t.Errorf("read %d bytes, want at most 1 MiB + 1", body.read)
			}
			if !body.closed {
				t.Error("oversized error body was not closed")
			}
			se := foundationerrors.FromError(err)
			if se == nil || se.Code != 502 || se.Message != "502 Bad Gateway" {
				t.Fatalf("unexpected status error: %v", err)
			}
			if se.Unwrap() == nil || !strings.Contains(se.Unwrap().Error(), "exceeds") {
				t.Fatalf("missing controlled size error: %v", err)
			}
		})
	}
}

func TestDecoderAcceptsErrorBodyAtLimit(t *testing.T) {
	const prefix = `{"code":17,"reason":"INVALID","message":"`
	const suffix = `"}`
	message := strings.Repeat("a", (1<<20)-len(prefix)-len(suffix))
	body := &trackingReadCloser{Reader: strings.NewReader(prefix + message + suffix)}
	err := Decoder()(t.Context(), &http.Response{StatusCode: 400, Body: body})
	se := foundationerrors.FromError(err)
	if se == nil {
		t.Fatalf("valid error body at limit returned no business error: %v", err)
	}
	if se.Reason != "INVALID" || se.Message != message || se.ReasonCode() != 17 || !body.closed {
		t.Fatalf("valid error body at limit failed: reason=%q, closed=%t", se.Reason, body.closed)
	}
}

type countingErrorBody struct {
	remaining, read int
	closed          bool
}

func (b *countingErrorBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.remaining)
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	b.remaining -= n
	b.read += n
	return n, nil
}

func (b *countingErrorBody) Close() error { b.closed = true; return nil }

func TestEncoderPreservesLegacyExplicitStatuses(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	for _, code := range []int{422, 503} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			// Kratos 状态访问器与旧 cyberkite 错误具有相同契约。
			legacy := kratoserrors.New(code, "LEGACY", "safe message").WithMetadata(map[string]string{"reason_code": "1234", "http_data": `{"id":9007199254740993}`, "http_header": `{"Retry-After":"7"}`, "err_stack": "private-stack"})
			recorder := httptest.NewRecorder()
			Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), fmt.Errorf("wrapped: %w", legacy))
			body := recorder.Body.String()
			if recorder.Code != code || recorder.Header().Get("Retry-After") != "7" || !strings.Contains(body, `"code":1234`) || !strings.Contains(body, `9007199254740993`) || !strings.Contains(body, `"reason":"LEGACY"`) || !strings.Contains(body, `"reason_code":"1234"`) || !strings.Contains(body, "private-stack") {
				t.Fatalf("code=%d header=%v body=%s", recorder.Code, recorder.Header(), body)
			}
		})
	}
}

func TestEncoderHandlesTypedNilCausesInDiagnostics(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	var foundationCause *foundationerrors.Error
	var kratosCause *kratoserrors.Error
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{name: "foundation", cause: foundationCause},
		{name: "legacy", cause: fmt.Errorf("wrapper: %w", kratosCause)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outer := foundationerrors.New(http.StatusUnprocessableEntity, "VALIDATOR", "invalid").
				WithMetadata(map[string]string{"err_stack": "origin-frame"}).WithCause(tc.cause)
			recorder := httptest.NewRecorder()
			Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), outer)
			var response errResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil ||
				recorder.Code != http.StatusUnprocessableEntity || response.Metadata["err_stack"] != "origin-frame" {
				t.Fatalf("unexpected response: %s, status=%d, err=%v", recorder.Body, recorder.Code, err)
			}
		})
	}
}

func TestEncoderPreservesGRPCDiagnosticsOutsideProduction(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	origin := foundationerrors.New(500, "INTERNAL", "internal error").WithMetadata(map[string]string{"err_stack": "private-origin-frame"}).WithCause(errors.New("private-database-cause"))
	remote := origin.GRPCStatus().Err()
	if !strings.Contains(foundationerrors.ErrStack(remote), "private-origin-frame") || !strings.Contains(foundationerrors.ErrStack(remote), "private-database-cause") {
		t.Fatal("gateway did not receive complete diagnostics")
	}
	recorder := httptest.NewRecorder()
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), remote)
	if recorder.Code != 500 || !strings.Contains(recorder.Body.String(), "private-origin-frame") || !strings.Contains(recorder.Body.String(), "private-database-cause") || !strings.Contains(recorder.Body.String(), "err_stack") {
		t.Fatalf("gateway diagnostics missing: %s", recorder.Body.String())
	}

	// 生产网关即使收到上游（非 prod）携带的堆栈，也不得回写到 HTTP 响应。
	t.Setenv("APP_ENV", "prod")
	recorder = httptest.NewRecorder()
	Encoder()(recorder, httptest.NewRequest(http.MethodGet, "/", nil), remote)
	if recorder.Code != 500 || strings.Contains(recorder.Body.String(), "err_stack") || strings.Contains(recorder.Body.String(), "private-") {
		t.Fatalf("production response leaked diagnostics: %s", recorder.Body.String())
	}
}

func TestHTTPEncoderKeepsGRPCForwardingAllowlistOnFallback(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	origin := foundationerrors.New(422, "VALIDATOR", "declared validation message").
		WithMetadata(map[string]string{"public_info": "synthetic marker"}).
		WithHTTPData(map[string]string{"field": "order_id"}).
		GRPCStatus().Err()
	ctx := httptest.NewRequest(http.MethodGet, "/", nil)

	legacy := httptest.NewRecorder()
	Encoder()(legacy, ctx, origin)
	if legacy.Code != 422 || !strings.Contains(legacy.Body.String(), "synthetic marker") {
		t.Fatalf("ordinary HTTP fallback changed: %d %s", legacy.Code, legacy.Body)
	}

	filtered := httptest.NewRecorder()
	Encoder()(filtered, ctx, foundationerrors.ForwardGRPCStatus(origin, &errdetails.BadRequest{}))
	if filtered.Code != 500 || strings.Contains(filtered.Body.String(), "synthetic marker") ||
		strings.Contains(filtered.Body.String(), "order_id") || strings.Contains(filtered.Body.String(), "declared validation message") {
		t.Fatalf("HTTP fallback bypassed gRPC detail filtering: %d %s", filtered.Code, filtered.Body)
	}
}

// 下游错误响应体与头部不可信：任意状态码与正文都只能解码为错误，不能 panic。
func FuzzDecoderHandlesUntrustedResponses(f *testing.F) {
	f.Add(500, `{"code":500,"reason":"X","message":"m","metadata":{"a":"b"},"data":{"n":1}}`)
	f.Add(422, `{"code":42201,"metadata":{"err_stack":"s","http_data":"[1,"}}`)
	f.Add(404, `not json`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		if status < 100 || status > 999 {
			status = 500
		}
		response := &http.Response{StatusCode: status, Status: strconv.Itoa(status), Header: http.Header{"X-A": {body}}, Body: io.NopCloser(strings.NewReader(body))}
		if err := Decoder()(context.Background(), response); status >= 200 && status <= 299 {
			if err != nil {
				t.Fatalf("2xx decoded as error: %v", err)
			}
		} else if err == nil {
			t.Fatal("non-2xx decoded as success")
		}
	})
}
