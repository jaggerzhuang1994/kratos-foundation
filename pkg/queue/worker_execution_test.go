package queue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	kratostracing "github.com/go-kratos/kratos/v2/middleware/tracing"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	fe "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	foundationlog "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestExecutionPersistsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attempt int
		handler taskHandler
		want    string
		result  string
	}{
		{"success", 1, func(_ context.Context, t *Task) error { t.Payload[0] = 'X'; return nil }, "ack", "success"},
		{"retry", 1, func(context.Context, *Task) error { return errors.New("temporary") }, "release", "retry"},
		{"exhausted", 3, func(context.Context, *Task) error { return errors.New("temporary") }, "retry_exhausted", "failed"},
		{"crashed repeatedly", 4, func(context.Context, *Task) error { panic("must not run") }, "retry_exhausted", "failed"},
		{"permanent", 1, func(context.Context, *Task) error { return Permanent(errors.New("invalid")) }, "permanent", "failed"},
		{"unknown type", 1, nil, "permanent", "failed"},
		{"panic", 1, func(context.Context, *Task) error { panic("handler panic value") }, "release", "retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs, exporter := testObservability(t)
			outcome := ""
			var at time.Time
			store := &storeStub{ack: func(context.Context, *Reservation) error { outcome = "ack"; return nil }, release: func(_ context.Context, _ *Reservation, n time.Time) error { outcome = "release"; at = n; return nil }, fail: func(_ context.Context, _ *Reservation, r string, _ time.Time) error { outcome = r; return nil }}
			handlers := map[string]taskHandler{"other": func(context.Context, *Task) error { return nil }}
			if tc.handler != nil {
				handlers["email"] = tc.handler
			}
			worker, err := newWorker[*Task](workerConfig{Name: "test", Queue: "mail"}, store, handlers, obs)
			if err != nil {
				t.Fatal(err)
			}
			r := &Reservation{Task: &Task{ID: "one", MessageVersion: "email", Payload: []byte("data")}, Token: "token", Attempts: tc.attempt}
			before := time.Now()
			if err = worker.execute(context.Background(), r, before); err != nil {
				t.Fatal(err)
			}
			if outcome != tc.want || string(r.Task.Payload) != "data" {
				t.Fatalf("outcome %s snapshot %s", outcome, r.Task.Payload)
			}
			logs := strings.Join(obs.Logger.(*testLog).events, "\n")
			if !strings.Contains(logs, "INFO eventqueue.task.execution.started") ||
				!strings.Contains(logs, "INFO eventqueue.task.execution.finished") ||
				!strings.Contains(logs, "result"+tc.result) ||
				!strings.Contains(logs, "duration") {
				t.Fatalf("incomplete execution lifecycle log: %s", logs)
			}
			// 开始与结束各记一条 Info，不记录 Payload 或租约 Token。
			if strings.Count(logs, "eventqueue.task.execution.") != 2 || strings.Contains(logs, "data") || strings.Contains(logs, "token") {
				t.Fatalf("noisy or unsafe execution log: %s", logs)
			}
			if tc.name != "success" {
				cause := map[string]string{"retry": "handler_error", "exhausted": "handler_error", "crashed repeatedly": "attempts_exhausted", "permanent": "handler_error", "unknown type": "handler_missing", "panic": "panic"}[tc.name]
				if !strings.Contains(logs, "error"+cause) || !strings.Contains(logs, "task.message_versionemail") {
					t.Fatalf("incomplete failure log: %s", logs)
				}
				assertAttemptException(t, exporter, cause)
			}
			if strings.Contains(logs, "error.detail") {
				t.Fatal("raw error field in queue log")
			}
			for _, raw := range []string{"temporary", "handler panic value", "permanent queue error:", "goroutine "} {
				if strings.Contains(logs, raw) || strings.Contains(fmt.Sprint(exporter.GetSpans()), raw) {
					t.Fatalf("private detail %q in diagnostics", raw)
				}
			}
			if outcome == "release" && at.Before(before.Add(500*time.Millisecond)) {
				t.Fatal("retry was not delayed")
			}
		})
	}
}

func assertAttemptException(t *testing.T, exporter *tracetest.InMemoryExporter, want string) {
	t.Helper()
	var messages []string
	for _, span := range exporter.GetSpans() {
		if span.Name != "queue.execute" {
			continue
		}
		for _, event := range span.Events {
			if event.Name != "exception" {
				continue
			}
			for _, attr := range event.Attributes {
				if attr.Key == "exception.message" {
					messages = append(messages, attr.Value.AsString())
				}
			}
		}
	}
	if len(messages) != 1 || messages[0] != want {
		t.Fatalf("attempt exceptions = %q, want only %q", messages, want)
	}
}

func TestExecutionTimeoutAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, exporter := testObservability(t)
		released := false
		store := &storeStub{release: func(context.Context, *Reservation, time.Time) error { released = true; return nil }}
		worker, err := newWorker[*Task](workerConfig{Name: "test", Queue: "mail", Timeout: time.Second}, store, map[string]taskHandler{"email": func(ctx context.Context, _ *Task) error { <-ctx.Done(); return nil }}, obs)
		if err != nil {
			t.Fatal(err)
		}
		r := &Reservation{Task: &Task{ID: "one", MessageVersion: "email"}, Token: "t", Attempts: 1}
		if err = worker.execute(context.Background(), r, time.Now()); err != nil || !released {
			t.Fatalf("timeout %v released=%v", err, released)
		}
		assertAttemptException(t, exporter, "timeout")
		exporter.Reset()
		// 执行 Context 被取消（停机中止）时立即释放，不按失败退避。
		var releasedAt time.Time
		store.release = func(_ context.Context, _ *Reservation, at time.Time) error {
			released, releasedAt = true, at
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		released = false
		if err = worker.execute(ctx, r, time.Now()); err != nil || !released || !releasedAt.Equal(time.Now().UTC()) {
			t.Fatalf("cancel %v released=%v at %v", err, released, releasedAt)
		}
		logs := strings.Join(obs.Logger.(*testLog).events, "\n")
		if !strings.Contains(logs, "resultstopped") || !strings.Contains(logs, "duration") {
			t.Fatalf("canceled lifecycle log: %s", logs)
		}
		for _, span := range exporter.GetSpans() {
			for _, event := range span.Events {
				if event.Name == "exception" {
					t.Fatalf("shutdown reported an exception: %v", event)
				}
			}
		}
		if err = worker.execute(context.Background(), &Reservation{}, time.Now()); err == nil {
			t.Fatal("accepted invalid reservation")
		}
	})
}

func TestExecutionDeadlineBeforeShutdown(t *testing.T) {
	for _, returnDeadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("returnDeadline=%t", returnDeadline), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				obs, spans := testObservability(t)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				var releasedAt time.Time
				store := &recorderStub{storeStub: &storeStub{release: func(_ context.Context, _ *Reservation, at time.Time) error {
					releasedAt = at
					return nil
				}}}
				handler := func(ctx context.Context, _ *Task) error {
					<-ctx.Done()
					stop()
					if returnDeadline {
						return ctx.Err()
					}
					return nil
				}
				w, err := newWorker[*Task](workerConfig{Name: "worker", Queue: "mail", Timeout: time.Second}, store, map[string]taskHandler{"v1": handler}, obs)
				if err != nil {
					t.Fatal(err)
				}
				r := &Reservation{Task: &Task{ID: "id", MessageVersion: "v1"}, Token: "t", Attempts: 1}
				if err := w.execute(ctx, r, time.Now()); err != nil || !releasedAt.Equal(time.Now()) || len(store.released)+len(store.failed) != 0 {
					t.Fatalf("shutdown did not release immediately: %v, %v", err, releasedAt)
				}
				assertAttemptException(t, spans, "timeout")
				if logs := strings.Join(obs.Logger.(*testLog).events, "\n"); !strings.Contains(logs, "resulttimeout") {
					t.Fatal(logs)
				}
			})
		})
	}
}

func TestExecutionStorageFailureAndBackoff(t *testing.T) {
	obs, _ := testObservability(t)
	failure := errors.New("store failed")
	store := &storeStub{release: func(_ context.Context, _ *Reservation, at time.Time) error {
		if at.Before(time.Now().Add(900 * time.Millisecond)) {
			t.Fatal("backoff not doubled")
		}
		return failure
	}}
	w, err := newWorker[*Task](workerConfig{Name: "test", Queue: "mail"}, store, map[string]taskHandler{"x": func(context.Context, *Task) error {
		return fe.New(500, "WRITE_FAILED", "private-marker").WithLogFields("stage", "persist")
	}}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.execute(context.Background(), &Reservation{Task: &Task{MessageVersion: "x"}, Token: "t", Attempts: 2}, time.Now()); !errors.Is(err, failure) {
		t.Fatalf("lost failure %v", err)
	}
	logs := strings.Join(obs.Logger.(*testLog).events, "\n")
	if !strings.Contains(logs, "resultstorage_error") || !strings.Contains(logs, "duration") {
		t.Fatalf("storage failure lifecycle log: %s", logs)
	}
	if !strings.Contains(logs, "queue.task.handler_failed") || !strings.Contains(logs, "error.stagepersist") || strings.Contains(logs, "queue.task.retry_scheduled") || strings.Contains(logs, "private-marker") {
		t.Fatal(logs)
	}
}

func TestFailureNotificationAfterArchive(t *testing.T) {
	for _, tc := range []struct {
		name          string
		archiveErr    error
		attempt       int
		payload       string
		callbackPanic bool
	}{
		{name: "bad message", attempt: 1, payload: "{"},
		{name: "retry exhausted", attempt: 3, payload: `"valid"`},
		{name: "claim exhausted", attempt: 4, payload: `"valid"`},
		{name: "archive offline", archiveErr: errors.New("offline"), attempt: 1, payload: "{"},
		{name: "lease lost", archiveErr: ErrLeaseLost, attempt: 1, payload: "{"},
		{name: "callback panic", attempt: 1, payload: "{", callbackPanic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs, _ := testObservability(t)
			archived, notified := false, false
			store := &storeStub{fail: func(context.Context, *Reservation, string, time.Time) error {
				archived = tc.archiveErr == nil
				return tc.archiveErr
			}}
			q, err := buildTestWorker(Definition[string]{Queue: "q", Version: 1}, store, func(context.Context, string) error { return errors.New("temporary") }, WorkerConfig{OnFailed: func(ctx context.Context, event FailureEvent) error {
				notified = true
				if !archived || event.Task.ID != "id" || event.Attempts != tc.attempt || event.MaxAttempts != 3 || event.FailedAt.IsZero() {
					t.Errorf("event before archive or wrong event: %+v", event)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Error("callback lacks timeout")
				}
				wantCause := "decode_error"
				if tc.attempt == 3 {
					wantCause = "handler_error"
					// 普通 Store 不持久化原文，回调仍能读取本次执行的快照。
					if event.LastError != "temporary" || !event.LastErrorAt.Equal(event.FailedAt) {
						t.Errorf("failure snapshot without ErrorRecorder: %+v", event)
					}
				}
				if tc.attempt == 4 {
					wantCause = "attempts_exhausted"
				}
				if event.Cause != wantCause {
					t.Errorf("cause=%s want=%s", event.Cause, wantCause)
				}
				event.Task.ID = "changed"
				if tc.callbackPanic {
					panic("private callback data")
				}
				return errors.New("private callback error")
			}}, obs)
			if err != nil {
				t.Fatal(err)
			}
			r := &Reservation{Task: &Task{ID: "id", MessageVersion: "string.v1", Payload: []byte(tc.payload)}, Token: "token", Attempts: tc.attempt}
			err = q.execute(context.Background(), r, time.Now())
			if !errors.Is(err, tc.archiveErr) || notified != archived || r.Task.ID != "id" {
				t.Fatalf("err=%v notified=%v archived=%v task=%s", err, notified, archived, r.Task.ID)
			}
			logs := strings.Join(obs.Logger.(*testLog).events, "\n")
			if strings.Contains(logs, "temporary") {
				t.Fatalf("handler error exposed in execution logs: %s", logs)
			}
			wantReason := "reasonerror"
			if tc.callbackPanic {
				wantReason = "reasonpanic"
			}
			if strings.Contains(logs, "private callback") || (notified && (!strings.Contains(logs, "queue.failure.callback_failed") || !strings.Contains(logs, wantReason))) {
				t.Fatalf("callback logs: %s", logs)
			}
		})
	}
}

func TestFailureCallbackSuccessAndTimeout(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			obs, _ := testObservability(t)
			worker := &Worker[string]{onFailed: func(ctx context.Context, _ FailureEvent) error {
				if timeout {
					<-ctx.Done()
				}
				return nil
			}, log: obs.Logger, config: workerConfig{StorageTimeout: time.Second}}
			worker.notifyFailure(context.Background(), FailureEvent{FailedTask: FailedTask{Task: &Task{ID: "id"}}})
			logs := strings.Join(obs.Logger.(*testLog).events, "\n")
			logged := strings.Contains(logs, "queue.failure.callback_failed")
			if logged != timeout || (timeout && !strings.Contains(logs, "reasontimeout")) {
				t.Fatalf("callback failure logged=%v timeout=%v", logged, timeout)
			}
		})
	}
}

// recorderStub 在 storeStub 之上实现 ErrorRecorder，记录 Worker 写入的执行错误。
type recorderStub struct {
	*storeStub
	released, failed []ExecutionError
	reasons          []string
}

func (s *recorderStub) ReleaseWithError(_ context.Context, _ *Reservation, at time.Time, executionError ExecutionError) error {
	if at.Before(executionError.At) {
		return errors.New("retry scheduled before the failure")
	}
	s.released = append(s.released, executionError)
	return nil
}

func (s *recorderStub) FailWithError(_ context.Context, _ *Reservation, reason string, at time.Time, executionError ExecutionError) error {
	if !at.Equal(executionError.At) {
		return errors.New("failure time differs from error time")
	}
	s.failed = append(s.failed, executionError)
	s.reasons = append(s.reasons, reason)
	return nil
}

func TestExecutionRecordsErrorDetail(t *testing.T) {
	obs, _ := testObservability(t)
	// storeStub 未设置 release/fail：若走普通 Release/Fail 会因 nil 函数 panic，证明使用了 ErrorRecorder。
	store := &recorderStub{storeStub: &storeStub{ack: func(context.Context, *Reservation) error { return nil }}}
	var event FailureEvent
	handlerErr := fmt.Errorf("call provider: %w", errors.New("balance \xff too low"))
	q, err := buildTestWorker(Definition[string]{Queue: "q", Version: 1}, store, func(_ context.Context, message string) error {
		if message == "ok" {
			return nil
		}
		return handlerErr
	}, WorkerConfig{OnFailed: func(_ context.Context, e FailureEvent) error { event = e; return nil }}, obs)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		r := &Reservation{Task: &Task{ID: "id", MessageVersion: "string.v1", Payload: []byte(`"bad"`)}, Token: "token", Attempts: attempt}
		if err = q.execute(context.Background(), r, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	want := "call provider: balance � too low"
	if len(store.released) != 2 || len(store.failed) != 1 || store.reasons[0] != "retry_exhausted" {
		t.Fatalf("released=%v failed=%v reasons=%v", store.released, store.failed, store.reasons)
	}
	for _, recorded := range append(store.released, store.failed...) {
		if recorded.Message != want || recorded.At.IsZero() || recorded.At.Location() != time.UTC {
			t.Fatalf("recorded %+v", recorded)
		}
	}
	if event.LastError != want || !event.LastErrorAt.Equal(store.failed[0].At) {
		t.Fatalf("failure event %+v", event)
	}
	ok := &Reservation{Task: &Task{ID: "id", MessageVersion: "string.v1", Payload: []byte(`"ok"`)}, Token: "token", Attempts: 1}
	if err = q.execute(context.Background(), ok, time.Now()); err != nil || len(store.released)+len(store.failed) != 3 {
		t.Fatalf("success touched the error record: %v", err)
	}
}

func TestHandlerDiagnosticsStayLocal(t *testing.T) {
	for _, scenario := range []string{"retry", "permanent", "panic", "shutdown-failure", "shutdown-panic", "shutdown-dependency-timeout"} {
		t.Run(scenario, func(t *testing.T) {
			obs, spans := testObservability(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stopping := strings.HasPrefix(scenario, "shutdown")
			panicked := strings.HasSuffix(scenario, "panic")
			released := false
			store := &recorderStub{storeStub: &storeStub{release: func(context.Context, *Reservation, time.Time) error { released = true; return nil }}}
			handler := func(ctx context.Context, _ *Task) error {
				if stopping {
					cancel()
				}
				if scenario == "shutdown-dependency-timeout" {
					return fmt.Errorf("downstream: %w", context.DeadlineExceeded)
				}
				if panicked {
					panic("private-marker")
				}
				err := fe.New(500, "WRITE_FAILED", "unavailable").WithCause(fe.WithStack(errors.New("private-marker"))).WithLogFields("stage", "callback-stage", "auth", "private-marker")
				if stopping {
					return errors.Join(ctx.Err(), err)
				}
				if scenario == "permanent" {
					return Permanent(err)
				}
				return err
			}
			w, err := newWorker[*Task](workerConfig{Name: "worker", Queue: "callbacks"}, store, map[string]taskHandler{"v1": handler}, obs)
			if err != nil {
				t.Fatal(err)
			}
			r := &Reservation{Task: &Task{ID: "id", MessageVersion: "v1"}, Token: "t", Attempts: 1}
			if err = w.execute(ctx, r, time.Now()); err != nil {
				t.Fatal(err)
			}
			logs := strings.Join(obs.Logger.(*testLog).events, "\n")
			trace := fmt.Sprint(spans.GetSpans())
			if strings.Contains(logs+trace, "private-marker") || strings.Contains(trace, "callback-stage") || strings.Contains(trace, "error.stage") {
				t.Fatal(logs, trace)
			}
			if panicked {
				if strings.Count(logs, "queue.task.panic.recovered") != 1 || strings.Count(logs, "stackgithub.com/") != 1 || !strings.Contains(logs, "TestHandlerDiagnosticsStayLocal.func") {
					t.Fatal(logs)
				}
				assertAttemptException(t, spans, "panic")
			} else if !stopping {
				for _, want := range []string{"error.stagecallback-stage", "error.sourceworker_execution_test.go:", "WRITE_FAILED", "TestHandlerDiagnosticsStayLocal.func"} {
					if !strings.Contains(logs, want) {
						t.Fatal(want, logs)
					}
				}
			}
			records := append(store.failed, store.released...)
			if stopping {
				if !released || len(records) != 0 || strings.Contains(logs, "resultstopped") {
					t.Fatal(logs, records)
				}
				if !panicked {
					assertAttemptException(t, spans, "handler_error")
				}
				return
			}
			if len(records) != 1 || strings.Contains(records[0].Message, "callback-stage") || strings.Contains(records[0].Message, "private-marker") != panicked {
				t.Fatal(records)
			}
		})
	}
}

func TestExecutionTimeoutKeepsHandlerError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, _ := testObservability(t)
		store := &recorderStub{storeStub: &storeStub{}}
		worker, err := newWorker[*Task](workerConfig{Name: "test", Queue: "mail", Timeout: time.Second}, store, map[string]taskHandler{"email": func(ctx context.Context, _ *Task) error {
			<-ctx.Done()
			return Permanent(fmt.Errorf("query upstream: %w", errors.New("connection reset")))
		}}, obs)
		if err != nil {
			t.Fatal(err)
		}
		if err = worker.execute(context.Background(), &Reservation{Task: &Task{ID: "one", MessageVersion: "email"}, Token: "t", Attempts: 1}, time.Now()); err != nil {
			t.Fatal(err)
		}
		// 超时仍按可重试处理（不受 Handler 返回的 Permanent 影响），错误原文保留 Handler 的说明。
		if len(store.released) != 1 || store.released[0].Message != "context deadline exceeded: permanent queue error: query upstream: connection reset" {
			t.Fatalf("released %+v failed %+v", store.released, store.failed)
		}
		logs := strings.Join(obs.Logger.(*testLog).events, "\n")
		if !strings.Contains(logs, "errortimeout") {
			t.Fatalf("timeout cause missing: %s", logs)
		}
	})
}

func TestExecutionTimeoutPreservesLastErrorAndCallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result error
		want   string
	}{
		{"nil", nil, "context deadline exceeded"},
		{"wrapped timeout", fmt.Errorf("publish: %w", context.DeadlineExceeded), "publish: context deadline exceeded"},
		{"unrelated failure", errors.New("private-marker"), "context deadline exceeded: private-marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				obs, spans := testObservability(t)
				store := &recorderStub{storeStub: &storeStub{}}
				var event FailureEvent
				worker, err := buildTestWorker(Definition[string]{Queue: "callback", Version: 1}, store,
					func(ctx context.Context, _ string) error {
						<-ctx.Done()
						return tc.result
					}, WorkerConfig{Timeout: time.Second, Retry: &RetryPolicy{MaxAttempts: 1},
						OnFailed: func(_ context.Context, e FailureEvent) error { event = e; return nil }}, obs)
				if err != nil {
					t.Fatal(err)
				}
				task := &Task{ID: "one", MessageVersion: "string.v1", Payload: []byte(`"callback"`)}
				if err := worker.execute(t.Context(), &Reservation{Task: task, Token: "t", Attempts: 1}, time.Now()); err != nil {
					t.Fatal(err)
				}
				if len(store.failed) != 1 || store.failed[0].Message != tc.want || event.LastError != tc.want || event.Cause != "timeout" {
					t.Fatalf("archive=%v callback=%+v", store.failed, event)
				}
				assertAttemptException(t, spans, "timeout")
				if strings.Contains(fmt.Sprint(obs.Logger.(*testLog).events, spans.GetSpans()), "private-marker") {
					t.Fatal("LastError leaked into diagnostics")
				}
			})
		})
	}
}

func TestErrorMessageTruncatesOnRuneBoundary(t *testing.T) {
	if got := errorMessage(errors.New("short")); got != "short" {
		t.Fatalf("short message %q", got)
	}
	long := errorMessage(errors.New(strings.Repeat("a", MaxErrorMessageBytes-15) + strings.Repeat("错", 100)))
	if len(long) > MaxErrorMessageBytes || !utf8.ValidString(long) || !strings.HasSuffix(long, "...(truncated)") {
		t.Fatalf("truncated message len=%d valid=%v", len(long), utf8.ValidString(long))
	}
}

// 同一次请求批量投递的任务各自一条 trace（以 Link 关联投递方）：trace.id 由任务 ID 确定，重试共用；
// Handler 内通过 Context 输出的业务日志带同一个 trace.id 与任务定位字段，重试时另带 task.retry。
func TestExecutionUsesOneTracePerTaskLinkedToProducer(t *testing.T) {
	obs, exporter := testObservability(t)
	logger, logPath := newQueueTraceLogger(t)
	obs.Logger = logger

	// 一个投递方 span 内连续投递两个任务。
	stored := []*Task{}
	store := &storeStub{
		enqueue: func(_ context.Context, task *Task) error { stored = append(stored, task); return nil },
		ack:     func(context.Context, *Reservation) error { return nil },
		release: func(context.Context, *Reservation, time.Time) error { return nil },
	}
	dispatcher, err := newDispatcher("mail", store, obs)
	if err != nil {
		t.Fatal(err)
	}
	producerCtx, producerSpan := obs.Tracing.Tracer("test").Start(context.Background(), "cron")
	producerTrace := producerSpan.SpanContext().TraceID()
	for range 2 {
		if _, err = dispatcher.dispatch(producerCtx, &Task{MessageVersion: "email"}); err != nil {
			t.Fatal(err)
		}
	}
	producerSpan.End()

	handlerTraces := []trace.TraceID{}
	failFirstAttempt := true
	worker, err := newWorker[*Task](workerConfig{Name: "test", Queue: "mail", Timeout: time.Second}, store, map[string]taskHandler{"email": func(ctx context.Context, _ *Task) error {
		handlerTraces = append(handlerTraces, trace.SpanContextFromContext(ctx).TraceID())
		logger.WithContext(ctx).Info("business log")
		if failFirstAttempt {
			failFirstAttempt = false
			return errors.New("upstream unavailable")
		}
		return nil
	}}, obs)
	if err != nil {
		t.Fatal(err)
	}
	// 第一个任务首次执行失败后重试一次，第二个任务一次成功。
	for _, reservation := range []*Reservation{
		{Task: stored[0], Token: "t", Attempts: 1},
		{Task: stored[0], Token: "t", Attempts: 2},
		{Task: stored[1], Token: "t", Attempts: 1},
	} {
		if err = worker.execute(context.Background(), reservation, time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	if len(handlerTraces) != 3 || handlerTraces[0] != handlerTraces[1] {
		t.Fatalf("retry must reuse the task trace: %v", handlerTraces)
	}
	if handlerTraces[0] == handlerTraces[2] || handlerTraces[0] == producerTrace || handlerTraces[2] == producerTrace {
		t.Fatalf("tasks must not share a trace: producer=%s handlers=%v", producerTrace, handlerTraces)
	}
	// 任务 ID 是 UUID 时 trace.id 就是去掉连字符的任务 ID。
	if handlerTraces[0].String() != strings.ReplaceAll(stored[0].ID, "-", "") {
		t.Fatalf("trace %s is not derived from task id %s", handlerTraces[0], stored[0].ID)
	}
	handlerTraces = []trace.TraceID{handlerTraces[0], handlerTraces[2]}
	executions := 0
	for _, span := range exporter.GetSpans() {
		if span.Name != "queue.execute" {
			continue
		}
		executions++
		if span.Parent.TraceID() == producerTrace || len(span.Links) != 1 || span.Links[0].SpanContext.TraceID() != producerTrace {
			t.Fatalf("execute span parent=%v links=%v, want task trace linked to producer %s", span.Parent, span.Links, producerTrace)
		}
	}
	if executions != 3 {
		t.Fatalf("execute spans = %d, want 3", executions)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for index, task := range stored {
		lines, retryLines := 0, 0
		for line := range strings.SplitSeq(string(data), "\n") {
			if !strings.Contains(line, "task.id="+task.ID) {
				continue
			}
			lines++
			if strings.Contains(line, "task.retry=1") {
				retryLines++
			}
			if strings.Count(line, "dispatch.trace.id="+producerTrace.String()) != 1 {
				t.Fatalf("missing dispatch trace: %s", line)
			}
			// 框架日志与业务日志共用本次执行的 trace.id，任务定位字段不重复。
			if !strings.Contains(line, "trace.id="+handlerTraces[index].String()) || strings.Count(line, "task.id=") != 1 || strings.Count(line, "queue=mail") != 1 {
				t.Fatalf("task %d log line lacks its trace or duplicates fields: %s", index, line)
			}
		}
		// 每次执行 started、business log、finished 各一行；第一个任务多一行重试调度，且重试那次执行的三行都带 task.retry=1。
		wantLines, wantRetryLines := 3, 0
		if index == 0 {
			wantLines, wantRetryLines = 7, 3
		}
		if lines != wantLines || retryLines != wantRetryLines {
			t.Fatalf("task %d log lines = %d (retry %d), want %d (retry %d): %s", index, lines, retryLines, wantLines, wantRetryLines, data)
		}
	}
	if !strings.Contains(string(data), "dispatch.trace.id="+producerTrace.String()) || !strings.Contains(string(data), "business log") {
		t.Fatalf("producer trace or business log missing: %s", data)
	}
}

func newQueueTraceLogger(t *testing.T) (foundationlog.Logger, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "queue.log")
	logger, cleanup, err := testlog.New(testlog.Config{
		Level:       kratoslog.LevelDebug,
		FilterEmpty: true,
		TimeFormat:  time.RFC3339,
		Std:         testlog.OutputConfig{Disable: true, Level: kratoslog.LevelDebug},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: kratoslog.LevelDebug},
			Path:         logPath,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	// 与 bootstrap 相同：trace.id 由 Context 中的 span 求值。
	logger = logger.With(foundationlog.TraceIDKey, kratostracing.TraceID(), foundationlog.SpanIDKey, kratostracing.SpanID())
	return logger, logPath
}
