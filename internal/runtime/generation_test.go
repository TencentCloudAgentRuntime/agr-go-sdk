package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/model"
)

func TestGenerationCloseSynchronouslyCancelsOperation(t *testing.T) {
	generation := NewGeneration(nil, 0)
	operation, finish := generation.operation(context.Background())
	defer finish()
	if err := generation.Close(); err != nil {
		t.Fatal(err)
	}
	var failure *model.Error
	if cause := context.Cause(operation); !errors.As(cause, &failure) || failure.Code != model.InstancePaused {
		t.Fatalf("operation cause after Close = %#v", cause)
	}
}

func TestOperationHonorsCallerCancellation(t *testing.T) {
	generation := NewGeneration(nil, 0)
	caller, cancel := context.WithCancel(context.Background())
	operation, finish := generation.operation(caller)
	defer finish()
	cancel()
	select {
	case <-operation.Done():
	case <-time.After(time.Second):
		t.Fatal("caller cancellation was not propagated")
	}
	if !errors.Is(context.Cause(operation), context.Canceled) {
		t.Fatalf("operation cause = %v", context.Cause(operation))
	}
}

func TestOwnerReplacementInvalidatesOldGeneration(t *testing.T) {
	old := NewGeneration(nil, 0)
	owner := NewOwner(old)
	next := NewGeneration(nil, 0)
	if err := owner.Replace(next); err != nil {
		t.Fatal(err)
	}
	old.mu.Lock()
	closed := old.closed
	old.mu.Unlock()
	if !closed {
		t.Fatal("old generation remained usable")
	}
	if got, err := owner.Generation("fixture"); err != nil || got != next {
		t.Fatalf("current generation = %p, %v", got, err)
	}
}

func TestDirectGenerationAndOwnerReportConnectionClosed(t *testing.T) {
	generation := NewDirectGeneration(DirectConfig{
		BaseURL:     "https://runtime.invalid",
		AccessToken: "direct-token",
	})
	owner := NewOwnerWithClosedReason(generation, "CONNECTION_CLOSED")
	operation, finish := generation.operation(context.Background())
	defer finish()

	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	var failure *model.Error
	if cause := context.Cause(operation); !errors.As(cause, &failure) || failure.Code != model.Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("operation cause after direct Close = %#v", cause)
	}
	if _, err := owner.Generation("Files.Stat"); !errors.As(err, &failure) || failure.Code != model.Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("owner.Generation after direct Close = %#v", err)
	}
}

func TestOperationPropagatesDeadlineAndHandlesNilContext(t *testing.T) {
	generation := NewGeneration(nil, 0)
	wantDeadline := time.Now().Add(5 * time.Second).Truncate(time.Millisecond)
	caller, cancel := context.WithDeadline(context.Background(), wantDeadline)
	defer cancel()

	opCtx, finish := generation.operation(caller)
	defer finish()
	gotDeadline, ok := opCtx.Deadline()
	if !ok || !gotDeadline.Equal(wantDeadline) {
		t.Fatalf("Deadline() = (%v, %v), want (%v, true)", gotDeadline, ok, wantDeadline)
	}

	// Nil context must not panic.
	//nolint:staticcheck // intentionally testing defensive nil handling
	nilOp, nilFinish := generation.operation(nil)
	defer nilFinish()
	if nilOp.Err() != nil {
		t.Fatalf("operation(nil).Err() = %v", nilOp.Err())
	}
}

func TestStartWatchAttributesRequestTimeout(t *testing.T) {
	generation := NewDirectGeneration(DirectConfig{
		BaseURL: "https://runtime.invalid",
		TokenProvider: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			// Return a non-context error after RequestTimeout expires; StartWatch
			// must still attribute the failure to DeadlineExceeded.
			return "", errors.New("provider failed after timeout")
		},
		RequestTimeout: 50 * time.Millisecond,
	})
	defer generation.Close()

	_, err := StartWatch(generation, context.Background(), "/workspace", model.WatchOptions{}, WatchMapper[model.FileEvent]{
		Event: func(e model.FileEvent) model.FileEvent { return e },
	})
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != model.DeadlineExceeded {
		t.Fatalf("StartWatch RequestTimeout error = %#v, want DeadlineExceeded", err)
	}
}
