package queue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/trace"
)

func TestWorkerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, _ := testObservability(t)
		store := &storeStub{reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) { return nil, nil }}
		w, err := newWorker[*Task](workerConfig{Name: "worker", Queue: "mail", Concurrency: 2}, store, map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}, obs)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- w.Start(context.Background()) }()
		synctest.Wait()
		if err = w.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		logs := strings.Join(obs.Logger.(*testLog).events, "\n")
		for _, event := range []string{"queue.worker.started", "queue.worker.stopped"} {
			if strings.Count(logs, "INFO event"+event) != 1 || !strings.Contains(logs, "queuemailworkerworker") {
				t.Fatalf("incomplete worker lifecycle log: %s", logs)
			}
		}
		if err = w.Start(context.Background()); err == nil {
			t.Fatal("restarted worker")
		}
		if err = w.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		w, err = newWorker[*Task](workerConfig{Name: "worker", Queue: "mail"}, store, map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}, obs)
		if err != nil {
			t.Fatal(err)
		}
		if err = w.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err = w.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

// 存储瞬时故障（含存储操作自身超时、与租约冲突合并的故障）不退出 Worker，按 500ms 起倍增退避重试，恢复后记录一次。
func TestWorkerRetriesTransientStorageErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, _ := testObservability(t)
		failures := []error{errors.New("offline"), context.Canceled, context.DeadlineExceeded, errors.Join(ErrLeaseLost, errors.New("offline"))}
		var calls []time.Time
		recovered := make(chan struct{})
		store := &storeStub{reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
			calls = append(calls, time.Now())
			if len(calls) <= len(failures) {
				return nil, failures[len(calls)-1]
			}
			if len(calls) == len(failures)+1 {
				close(recovered)
			}
			return nil, nil
		}}
		w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q"}, store, map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}, obs)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- w.Start(context.Background()) }()
		<-recovered
		synctest.Wait()
		if err := w.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("worker exited on transient storage error: %v", err)
		}
		for i, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second} {
			if got := calls[i+1].Sub(calls[i]); got != want {
				t.Fatalf("retry %d after %v, want %v", i+1, got, want)
			}
		}
		logs := strings.Join(obs.Logger.(*testLog).events, "\n")
		if strings.Count(logs, "WARN eventqueue.storage.retrying") != len(failures) || strings.Count(logs, "INFO eventqueue.storage.recovered") != 1 || strings.Contains(logs, "queue.storage.failed") {
			t.Fatalf("storage retry logs: %s", logs)
		}
		families, err := obs.Metrics.PrometheusGatherer().Gather()
		if err != nil {
			t.Fatal(err)
		}
		var runtimeFailures float64
		for _, family := range families {
			if family.GetName() == "queue_consumer_runtime_failures_total" {
				for _, metric := range family.GetMetric() {
					runtimeFailures += metric.GetCounter().GetValue()
				}
			}
		}
		if runtimeFailures != float64(len(failures)) {
			t.Fatalf("runtime failures = %v, want %d", runtimeFailures, len(failures))
		}
	})
}

func TestWorkerWritebackFailureLogsOperationAndTaskTrace(t *testing.T) {
	for _, tc := range []struct {
		operation  string
		handlerErr error
	}{
		{operation: "ack"},
		{operation: "release", handlerErr: errors.New("retry task")},
		{operation: "fail", handlerErr: Permanent(errors.New("reject task"))},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			obs, _ := testObservability(t)
			logger, path := newQueueTraceLogger(t)
			obs.Logger = logger
			synctest.Test(t, func(t *testing.T) {
				parent, startup := obs.Tracing.Tracer("test").Start(t.Context(), "worker.start")
				defer startup.End()
				ctx, cancel := context.WithCancel(parent)
				defer cancel()
				const taskID = "011db826-d143-7890-9123-0123456789ab"
				const dispatch = "11223344556677889900aabbccddeeff"
				reserves, writes := 0, 0
				var taskSpan trace.SpanContext
				write := func(ctx context.Context, operation string) error {
					writes++
					if operation != tc.operation {
						t.Errorf("writeback operation = %s, want %s", operation, tc.operation)
					}
					taskSpan = trace.SpanContextFromContext(ctx)
					return errors.New("test store unavailable")
				}
				store := &storeStub{
					reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
						reserves++
						if reserves > 1 {
							cancel()
							return nil, context.Canceled
						}
						return &Reservation{Task: &Task{ID: taskID, MessageVersion: "v1", Headers: map[string]string{"traceparent": "00-" + dispatch + "-1122334455667788-01"}}, Token: "lease", Attempts: 1}, nil
					},
					ack:     func(ctx context.Context, _ *Reservation) error { return write(ctx, "ack") },
					release: func(ctx context.Context, _ *Reservation, _ time.Time) error { return write(ctx, "release") },
					fail:    func(ctx context.Context, _ *Reservation, _ string, _ time.Time) error { return write(ctx, "fail") },
				}
				worker, err := newWorker[*Task](
					workerConfig{Name: "w", Queue: "mail"},
					store,
					map[string]taskHandler{"v1": func(context.Context, *Task) error { return tc.handlerErr }},
					obs,
				)
				if err != nil {
					t.Fatal(err)
				}
				if err = worker.Start(ctx); err != nil || writes != 1 || reserves != 2 || !taskSpan.IsValid() {
					t.Fatalf("worker result = %v, writes=%d reserves=%d span=%v", err, writes, reserves, taskSpan)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				found := 0
				for line := range strings.SplitSeq(string(data), "\n") {
					if !strings.Contains(line, "event=queue.storage.retrying ") {
						continue
					}
					found++
					for _, field := range []string{
						"task.id=" + taskID,
						"operation=" + tc.operation,
						"dispatch.trace.id=" + dispatch,
						"trace.id=" + taskSpan.TraceID().String(),
						"span.id=" + taskSpan.SpanID().String(),
					} {
						if !strings.Contains(line, field) {
							t.Errorf("retry log missing %s: %s", field, line)
						}
					}
				}
				if found != 1 {
					t.Fatalf("retry logs = %d, want one: %s", found, data)
				}
			})
		})
	}
}

func TestWorkerDoesNotUseStartupSpanAsProducer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"missing", nil},
		{"invalid", map[string]string{"traceparent": "invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs, exporter := testObservability(t)
			logger, path := newQueueTraceLogger(t)
			obs.Logger = logger
			parent, startup := obs.Tracing.Tracer("test").Start(t.Context(), "worker.start")
			defer startup.End()
			ctx, cancel := context.WithCancel(parent)
			defer cancel()
			store := &storeStub{
				reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
					return &Reservation{Task: &Task{ID: "one", MessageVersion: "v1", Headers: tc.headers}, Token: "lease", Attempts: 1}, nil
				},
				ack: func(context.Context, *Reservation) error {
					cancel()
					return errors.New("store unavailable")
				},
			}
			worker, err := newWorker[*Task](workerConfig{Name: "w", Queue: "mail"}, store, map[string]taskHandler{
				"v1": func(ctx context.Context, _ *Task) error {
					logger.WithContext(ctx).Info("business log")
					return nil
				},
			}, obs)
			if err != nil {
				t.Fatal(err)
			}
			if err = worker.Start(ctx); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			logs := string(data)
			if !strings.Contains(logs, "business log") || !strings.Contains(logs, "event=queue.storage.failed") || strings.Contains(logs, "dispatch.trace.id=") {
				t.Errorf("unexpected dispatch correlation: %s", logs)
			}
			spans := exporter.GetSpans()
			if len(spans) != 1 || spans[0].Name != "queue.execute" || len(spans[0].Links) != 0 || spans[0].SpanContext.TraceID() == startup.SpanContext().TraceID() {
				t.Fatalf("unexpected worker spans: %v", spans)
			}
		})
	}
}

// Store 返回不满足契约的领取结果属于实现缺陷，Worker 退出而不是重试。
func TestWorkerStopsOnInvalidReservation(t *testing.T) {
	obs, _ := testObservability(t)
	store := &storeStub{reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) { return &Reservation{}, nil }}
	w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q"}, store, map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if err = w.Start(context.Background()); !errors.Is(err, errInvalidReservation) {
		t.Fatalf("invalid reservation error = %v", err)
	}
}

func TestWorkerLeaseConflictAndStoredOutcome(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(fmt.Sprint(joined), func(t *testing.T) {
			obs, _ := testObservability(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			count := 0
			failure := errors.New("offline")
			store := &storeStub{reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
				count++
				if count > 1 {
					cancel()
					return nil, context.Canceled
				}
				return &Reservation{Task: &Task{MessageVersion: "x"}, Token: "t", Attempts: 1}, nil
			}, ack: func(context.Context, *Reservation) error {
				if joined {
					return errors.Join(ErrLeaseLost, failure)
				}
				return ErrLeaseLost
			}}
			w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q"}, store, map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}, obs)
			if err != nil {
				t.Fatal(err)
			}
			// 合并了存储故障的租约冲突按存储故障退避重试，纯租约冲突立即继续；两者都不退出。
			synctest.Test(t, func(t *testing.T) {
				if err := w.Start(ctx); err != nil || count != 2 {
					t.Fatalf("did not recover %d %v", count, err)
				}
			})
		})
	}
}

// Stop 停止领取但等待在途任务执行完并确认；排空在截止时间前 StorageTimeout 超时后取消 Handler 并立即释放任务。
func TestWorkerStopDrainsInFlightTasks(t *testing.T) {
	// drainWorker 启动一个只领取一次就执行 handler 的 Worker，返回领取次数、确认与释放记录。
	type record struct {
		reserves   int
		acked      bool
		releasedAt time.Time
	}
	drainWorker := func(t *testing.T, handler taskHandler) (*Worker[*Task], *record, <-chan error, *testLog) {
		t.Helper()
		obs, _ := testObservability(t)
		got := &record{}
		store := &storeStub{
			reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
				got.reserves++
				return &Reservation{Task: &Task{MessageVersion: "x"}, Token: "t", Attempts: 1}, nil
			},
			ack: func(ctx context.Context, _ *Reservation) error {
				got.acked = ctx.Err() == nil
				return nil
			},
			release: func(_ context.Context, _ *Reservation, at time.Time) error {
				got.releasedAt = at
				return nil
			},
		}
		w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q", Timeout: time.Minute, StorageTimeout: time.Second}, store, map[string]taskHandler{"x": handler}, obs)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- w.Start(context.Background()) }()
		return w, got, done, obs.Logger.(*testLog)
	}

	t.Run("completes in-flight task", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered, unblock := make(chan struct{}), make(chan struct{})
			var handlerErr error
			w, got, done, logs := drainWorker(t, func(ctx context.Context, _ *Task) error {
				close(entered)
				<-unblock
				handlerErr = ctx.Err()
				return nil
			})
			<-entered
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- w.Stop(ctx) }()
			synctest.Wait()
			close(unblock)
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if handlerErr != nil || !got.acked || !got.releasedAt.IsZero() || got.reserves != 1 {
				t.Fatalf("drain did not complete task: handler=%v record=%+v", handlerErr, got)
			}
			if strings.Contains(strings.Join(logs.events, "\n"), "queue.worker.drain_aborted") {
				t.Fatal("drain reported abort")
			}
		})
	})

	t.Run("aborts and releases before deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{})
			w, got, done, logs := drainWorker(t, func(ctx context.Context, _ *Task) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			})
			<-entered
			began := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := w.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			// 中止发生在截止时间前一个 StorageTimeout，任务不等租约到期、不按失败退避，立即可被重新领取。
			if got.acked || got.reserves != 1 || !got.releasedAt.Equal(began.Add(9*time.Second).UTC()) {
				t.Fatalf("aborted task record=%+v began=%v", got, began)
			}
			if !strings.Contains(strings.Join(logs.events, "\n"), "WARN eventqueue.worker.drain_aborted") {
				t.Fatalf("missing abort log: %v", logs.events)
			}
		})
	})

	t.Run("handler ignoring cancellation exceeds budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			entered, unblock := make(chan struct{}), make(chan struct{})
			w, got, done, _ := drainWorker(t, func(context.Context, *Task) error {
				close(entered)
				<-unblock
				return nil
			})
			<-entered
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := w.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("stop %v", err)
			}
			close(unblock)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			// Handler 迟于中止返回成功也按中止处理，交由重新领取，避免确认已被取消的执行。
			if got.acked || got.releasedAt.IsZero() {
				t.Fatalf("late task record=%+v", got)
			}
		})
	})
}

func TestWorkerLogsWritebackFailureDuringShutdown(t *testing.T) {
	obs, _ := testObservability(t)
	logger, path := newQueueTraceLogger(t)
	obs.Logger = logger
	const taskID = "011db826-d143-7890-9123-0123456789ab"
	const storageFailure = "release failed in test store"

	var taskSpan trace.SpanContext
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		store := &storeStub{
			reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
				return &Reservation{Task: &Task{ID: taskID, MessageVersion: "v1"}, Token: "lease", Attempts: 1}, nil
			},
			release: func(ctx context.Context, _ *Reservation, _ time.Time) error {
				taskSpan = trace.SpanContextFromContext(ctx)
				return errors.New(storageFailure)
			},
		}
		worker, err := newWorker[*Task](
			workerConfig{Name: "w", Queue: "mail", Timeout: time.Minute, StorageTimeout: time.Second},
			store,
			map[string]taskHandler{"v1": func(ctx context.Context, _ *Task) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}},
			obs,
		)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- worker.Start(t.Context()) }()
		<-entered
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := worker.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	if !taskSpan.IsValid() {
		t.Fatal("shutdown did not attempt to release the task under its span")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	logs := string(data)
	if strings.Contains(logs, "event=queue.storage.retrying ") || strings.Count(logs, storageFailure) != 1 ||
		!strings.Contains(logs, "result=storage_error ") {
		t.Fatalf("shutdown logs = %s", logs)
	}
	for line := range strings.SplitSeq(logs, "\n") {
		if !strings.Contains(line, "event=queue.storage.failed ") {
			continue
		}
		for _, want := range []string{
			"WARN ", storageFailure, "task.id=" + taskID, "operation=release",
			"trace.id=" + taskSpan.TraceID().String(), "span.id=" + taskSpan.SpanID().String(),
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("storage log missing %q: %s", want, line)
			}
		}
		return
	}
	t.Fatalf("missing storage failure log: %s", logs)
}

func TestWorkerConfiguration(t *testing.T) {
	obs, _ := testObservability(t)
	for _, tc := range []struct {
		name   string
		config workerConfig
	}{
		{"empty", workerConfig{}}, {"concurrency", workerConfig{Name: "w", Queue: "q", Concurrency: -1}}, {"window", workerConfig{Name: "w", Queue: "q", Lease: time.Second}}, {"retry", workerConfig{Name: "w", Queue: "q", Retry: &RetryPolicy{MaxAttempts: -1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newWorker[*Task](tc.config, nil, map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}, obs); err == nil {
				t.Fatal("accepted invalid config")
			}
		})
	}
}

// renewingStore 记录续租调用；lostAfter 次后返回 ErrLeaseLost。
type renewingStore struct {
	*storeStub
	canRenew  bool
	lostAfter int
	renewals  []time.Time
}

func (s *renewingStore) CanRenewLease() bool { return s.canRenew }
func (s *renewingStore) RenewLease(context.Context, *Reservation, time.Time) error {
	s.renewals = append(s.renewals, time.Now())
	if s.lostAfter > 0 && len(s.renewals) >= s.lostAfter {
		return ErrLeaseLost
	}
	return nil
}

// 开启 RenewLease 后，执行时长可超过租约：每 Lease/3 续租一次，任务正常确认。
func TestWorkerRenewsLeaseDuringLongHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, _ := testObservability(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reserved := false
		acked := make(chan struct{})
		store := &renewingStore{canRenew: true, storeStub: &storeStub{
			reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
				if reserved {
					return nil, nil
				}
				reserved = true
				return &Reservation{Task: &Task{ID: "long", MessageVersion: "x"}, Token: "t", Attempts: 1}, nil
			},
			ack: func(context.Context, *Reservation) error { close(acked); return nil },
		}}
		w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q", RenewLease: true, Lease: 3 * time.Second, StorageTimeout: 500 * time.Millisecond, Timeout: time.Minute}, store,
			map[string]taskHandler{"x": func(ctx context.Context, _ *Task) error { time.Sleep(10 * time.Second); return ctx.Err() }}, obs)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- w.Start(ctx) }()
		<-acked
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(store.renewals) != 10 {
			t.Fatalf("renewals = %d, want 10 (every 1s over 10s)", len(store.renewals))
		}
	})
}

// 续租发现租约已被他人取得时取消 Handler，不再确认任务。
func TestWorkerCancelsHandlerWhenRenewalLosesLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs, exporter := testObservability(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reserved := false
		canceled := make(chan time.Duration, 1)
		store := &renewingStore{canRenew: true, lostAfter: 2, storeStub: &storeStub{
			reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) {
				if reserved {
					return nil, nil
				}
				reserved = true
				return &Reservation{Task: &Task{ID: "long", MessageVersion: "x"}, Token: "t", Attempts: 1}, nil
			},
			release: func(context.Context, *Reservation, time.Time) error { return ErrLeaseLost },
		}}
		w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q", RenewLease: true, Lease: 3 * time.Second, StorageTimeout: 500 * time.Millisecond, Timeout: time.Minute}, store,
			map[string]taskHandler{"x": func(ctx context.Context, _ *Task) error {
				started := time.Now()
				<-ctx.Done()
				canceled <- time.Since(started)
				return ctx.Err()
			}}, obs)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- w.Start(ctx) }()
		if after := <-canceled; after != 2*time.Second {
			t.Fatalf("handler canceled after %v, want 2s", after)
		}
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if logs := strings.Join(obs.Logger.(*testLog).events, "\n"); strings.Count(logs, "WARN eventqueue.lease.lost") != 2 || strings.Contains(logs, "queue.task.handler_failed") {
			t.Fatalf("lease lost logs: %s", logs)
		}
		assertAttemptException(t, exporter, "canceled")
	})
}

func TestWorkerRenewLeaseValidation(t *testing.T) {
	obs, _ := testObservability(t)
	handlers := map[string]taskHandler{"x": func(context.Context, *Task) error { return nil }}
	for _, tc := range []struct {
		store  Store
		config workerConfig
	}{
		{&storeStub{}, workerConfig{Name: "w", Queue: "q", RenewLease: true}},
		{&renewingStore{storeStub: &storeStub{}}, workerConfig{Name: "w", Queue: "q", RenewLease: true}},
		{&renewingStore{canRenew: true, storeStub: &storeStub{}}, workerConfig{Name: "w", Queue: "q", RenewLease: true, Lease: 15 * time.Second}},
	} {
		if _, err := newWorker[*Task](tc.config, tc.store, handlers, obs); err == nil {
			t.Fatalf("accepted %+v", tc.config)
		}
	}
	// 续租时 Timeout 不受 Lease 限制，默认租约为 max(30s, 3×StorageTimeout+1s)。
	w, err := newWorker[*Task](workerConfig{Name: "w", Queue: "q", RenewLease: true, Timeout: time.Hour}, &renewingStore{canRenew: true, storeStub: &storeStub{}}, handlers, obs)
	if err != nil || w.config.Lease != 30*time.Second {
		t.Fatalf("lease=%v err=%v", w.config.Lease, err)
	}
}

// 时长约束违反时错误说明具体约束与实际值。
func TestWorkerConfigErrorsNameTheConstraint(t *testing.T) {
	for config, want := range map[workerConfig]string{
		{Name: "w", Queue: "q", Concurrency: 2000}:                                                          "concurrency 2000 must be between 1 and 1024",
		{Name: "w", Queue: "q", Timeout: time.Minute, Lease: 30 * time.Second}:                              "lease 30s must exceed timeout 1m0s + storage timeout 5s (or enable RenewLease)",
		{Name: "w", Queue: "q", RenewLease: true, Lease: 10 * time.Second, StorageTimeout: 5 * time.Second}: "lease 10s must exceed 3 x storage timeout 5s",
	} {
		if _, err := config.resolve(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: err = %v, want %q", config, err, want)
		}
	}
}

// statsStore 是支持积压统计的 Store；calls 记录被采集的次数，deadline 记录最近一次采集的截止时间余量。
type statsStore struct {
	*storeStub
	// calls 为 Stats 被调用的次数。
	calls atomic.Int64
	// budget 为最近一次采集 Context 的剩余时间。
	budget atomic.Int64
}

func (s *statsStore) Stats(ctx context.Context, now time.Time) (Stats, error) {
	s.calls.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		s.budget.Store(int64(deadline.Sub(now)))
	}
	return Stats{Ready: 3, OldestReadyKnown: true, OldestReadyAt: now}, nil
}

// capableStatsStore 用 StatsCapability 声明能否真正提供统计。
type capableStatsStore struct {
	*statsStore
	// can 为 CanReportStats 的返回值。
	can bool
}

func (s capableStatsStore) CanReportStats() bool { return s.can }

// Worker 在 Start 期间为 Definition.Queue 自动注册积压统计，Start 返回后注销；
// Store 不支持统计、声明不能提供统计或配置关闭时不注册；负的采集超时在构造时拒绝。
func TestWorkerRegistersQueueStats(t *testing.T) {
	idle := func() *storeStub {
		return &storeStub{reserve: func(context.Context, time.Time, time.Duration) (*Reservation, error) { return nil, nil }}
	}
	hasBacklog := func(t *testing.T, obs Observability) bool {
		t.Helper()
		families, err := obs.Metrics.PrometheusGatherer().Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != "queue_tasks" {
				continue
			}
			for _, sample := range family.Metric {
				for _, label := range sample.Label {
					if label.GetName() == "queue_destination" && label.GetValue() == "mail" {
						return true
					}
				}
			}
		}
		return false
	}
	run := func(t *testing.T, store Store, config WorkerConfig, check func(Observability)) {
		t.Helper()
		obs, _ := testObservability(t)
		producer, err := NewQueue(Definition[string]{Queue: "mail", Version: 1}, store, obs)
		if err != nil {
			t.Fatal(err)
		}
		config.PollInterval = 10 * time.Millisecond
		w, err := producer.Worker(func(context.Context, string) error { return nil }, config)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- w.Start(context.Background()) }()
		check(obs)
		if err := w.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if hasBacklog(t, obs) {
			t.Fatal("stats still registered after worker stopped")
		}
	}
	waitRegistered := func(t *testing.T, obs Observability) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !hasBacklog(t, obs) {
			if time.Now().After(deadline) {
				t.Fatal("worker did not register queue stats")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	t.Run("registers with default timeout", func(t *testing.T) {
		store := &statsStore{storeStub: idle()}
		run(t, store, WorkerConfig{}, func(obs Observability) {
			waitRegistered(t, obs)
			if budget := time.Duration(store.budget.Load()); budget <= 0 || budget > defaultStatsTimeout {
				t.Fatalf("stats budget %s, want within %s", budget, defaultStatsTimeout)
			}
		})
	})
	t.Run("custom timeout and processing disabled", func(t *testing.T) {
		store := &statsStore{storeStub: idle()}
		run(t, store, WorkerConfig{DisableProcessing: true, StatsTimeout: 300 * time.Millisecond}, func(obs Observability) {
			waitRegistered(t, obs)
			if budget := time.Duration(store.budget.Load()); budget <= 0 || budget > 300*time.Millisecond {
				t.Fatalf("stats budget %s, want within 300ms", budget)
			}
		})
	})
	skipped := []struct {
		name   string
		store  func() (Store, *statsStore)
		config WorkerConfig
	}{
		{"disabled by config", func() (Store, *statsStore) { s := &statsStore{storeStub: idle()}; return s, s }, WorkerConfig{DisableStats: true}},
		{"store cannot report", func() (Store, *statsStore) {
			s := &statsStore{storeStub: idle()}
			return capableStatsStore{statsStore: s}, s
		}, WorkerConfig{}},
		{"store without stats", func() (Store, *statsStore) { return idle(), &statsStore{} }, WorkerConfig{}},
	}
	for _, tc := range skipped {
		t.Run(tc.name, func(t *testing.T) {
			store, counter := tc.store()
			run(t, store, tc.config, func(obs Observability) {
				time.Sleep(30 * time.Millisecond)
				if hasBacklog(t, obs) || counter.calls.Load() != 0 {
					t.Fatal("stats registered unexpectedly")
				}
			})
		})
	}
	t.Run("capable store registers", func(t *testing.T) {
		store := capableStatsStore{statsStore: &statsStore{storeStub: idle()}, can: true}
		run(t, store, WorkerConfig{}, func(obs Observability) { waitRegistered(t, obs) })
	})
	t.Run("negative timeout rejected", func(t *testing.T) {
		obs, _ := testObservability(t)
		producer, err := NewQueue(Definition[string]{Queue: "mail", Version: 1}, idle(), obs)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := producer.Worker(func(context.Context, string) error { return nil }, WorkerConfig{StatsTimeout: -time.Second}); err == nil {
			t.Fatal("negative stats timeout accepted")
		}
	})
}
