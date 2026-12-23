package events_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	usersv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/users/v1"
	"github.com/STECH-Super-App/go-common/pkg/events"
)

// go-common#112: the consume span of a delivery that ends in failure must carry
// status ERROR — RecordError alone leaves it UNSET, which Tempo's status=error
// search and error-ratio views do not see. The description is the fixed failure
// name, never the error text. A delivery that recovers on a later in-place
// retry, or simply succeeds, stays UNSET.
func TestDispatcher_ConsumeSpanStatus(t *testing.T) {
	errTransient := errors.New("upstream 503")

	// The dispatcher setups the cases run against: no legacy retry tier;
	// WithRetry with budget left (the message is handed off); WithRetry with
	// WithMaxRetries(0) (the tier's last hop dead-letters it).
	const (
		noTier = iota
		tierBudgetLeft
		tierLastHop
	)
	cases := []struct {
		name     string
		handler  func(calls int32) error
		wantCode codes.Code
		wantDesc string
		tier     int
	}{
		{"success leaves the status unset", func(int32) error { return nil }, codes.Unset, "", noTier},
		{"a recovered retry leaves the status unset", func(calls int32) error {
			if calls == 1 {
				return errTransient
			}
			return nil
		}, codes.Unset, "", noTier},
		{"poison pill is an error", func(int32) error { return events.ErrPoisonPill }, codes.Error, "poison_pill", noTier},
		{"panic is an error", func(int32) error { panic("boom") }, codes.Error, "handler_panic", noTier},
		{"exhausted retries are an error", func(int32) error { return errTransient }, codes.Error, "max_retries", noTier},
		{"a hand-off to the legacy retry tier leaves the status unset", func(int32) error { return errTransient }, codes.Unset, "", tierBudgetLeft},
		{"the retry tier's last hop is a max_retries dead letter", func(int32) error { return errTransient }, codes.Error, "max_retries", tierLastHop},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(provider)
			t.Cleanup(func() { otel.SetTracerProvider(prev) })

			reader := &fakeReader{msgs: []kafka.Message{userRegisteredMessage(t, "user.events", "span-"+tc.name)}}
			dlq, retry := &fakeWriter{}, &fakeWriter{}
			var opts []events.DispatcherOption
			switch tc.tier {
			case tierBudgetLeft:
				opts = append(opts, events.WithRetry(retry))
			case tierLastHop:
				opts = append(opts, events.WithRetry(retry), events.WithMaxRetries(0))
			}
			disp := newDisp(reader, dlq, opts...)
			var calls atomic.Int32
			events.Handle(disp, func(_ context.Context, _ *usersv1.UserRegistered) error {
				return tc.handler(calls.Add(1))
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = disp.Run(ctx); close(done) }()
			require.Eventually(t, func() bool { return len(recorder.Ended()) > 0 }, 2*time.Second, 5*time.Millisecond,
				"the consume span never ended")
			cancel()
			<-done

			spans := recorder.Ended()
			require.Len(t, spans, 1)
			assert.Equal(t, "consume user.events", spans[0].Name())
			assert.Equal(t, tc.wantCode, spans[0].Status().Code)
			assert.Equal(t, tc.wantDesc, spans[0].Status().Description)

			// The status must describe what actually happened to the message:
			// ERROR exactly when it was dead-lettered, and a hand-off (status
			// UNSET) is recorded as an event and lands on the retry tier.
			handedOff := tc.tier == tierBudgetLeft
			wantDeadLetters, wantHandOffs := 0, 0
			if tc.wantCode == codes.Error {
				wantDeadLetters = 1
			}
			if handedOff {
				wantHandOffs = 1
			}
			assert.Len(t, dlq.captured(), wantDeadLetters, "dead letters")
			assert.Len(t, retry.captured(), wantHandOffs, "retry-tier hand-offs")
			var names []string
			for _, ev := range spans[0].Events() {
				names = append(names, ev.Name)
			}
			if handedOff {
				assert.Contains(t, names, "handed to the retry tier")
			} else {
				assert.NotContains(t, names, "handed to the retry tier")
			}
		})
	}
}

// A stop during an in-place retry is not a fault: the message stays uncommitted
// and is redelivered, so the span keeps status UNSET (like ErrLeaveUncommitted)
// and only an event marks the stop (go-common#112).
func TestDispatcher_ShutdownDuringInPlaceRetryLeavesTheSpanUnset(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	reader := &greedyReader{msgs: []kafka.Message{userRegisteredMsg(t, "span-stop")}}
	entered := make(chan struct{}, 1)
	disp := newDisp(reader, &fakeWriter{}, events.WithRetryWindow(3*time.Hour), events.WithRetryBackoff(time.Hour, time.Hour))
	events.Handle(disp, func(context.Context, *usersv1.UserRegistered) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		return errors.New("db down")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- disp.Run(ctx) }()
	<-entered
	cancel()
	require.ErrorIs(t, awaitRun(t, done), events.ErrLeaveUncommitted)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, codes.Unset, spans[0].Status().Code, "a stop must not set an error status")
	var names []string
	for _, ev := range spans[0].Events() {
		names = append(names, ev.Name)
	}
	assert.Contains(t, names, "shutdown during in-place retry")
}

// A hand-off whose retry-tier write fails stops the consumer and leaves the
// message for redelivery, so the span must not claim a hand-off happened.
func TestDispatcher_FailedRetryTierWriteRecordsNoHandOff(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	reader := &greedyReader{msgs: []kafka.Message{userRegisteredMsg(t, "span-retry-write")}}
	dlq := &fakeWriter{}
	disp := newDisp(reader, dlq, events.WithRetry(failingWriter{}))
	events.Handle(disp, func(context.Context, *usersv1.UserRegistered) error {
		return errors.New("upstream 503")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- disp.Run(ctx) }()
	require.ErrorIs(t, awaitRun(t, done), events.ErrDeadLetterWriteFailed)

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	assert.Empty(t, dlq.captured(), "a failed hand-off is not a dead letter")
	for _, ev := range spans[0].Events() {
		assert.NotEqual(t, "handed to the retry tier", ev.Name, "no hand-off happened")
	}
}
