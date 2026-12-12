package runner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

type fakeCoordinatorClient struct {
	systemtestpb.CoordinatorServiceClient

	takeLeaseFn func(ctx context.Context, req *systemtestpb.TakeLeaseRequest) (*systemtestpb.TakeLeaseResponse, error)
	statusFn    func(ctx context.Context, req *systemtestpb.StatusRequest) (*systemtestpb.StatusResponse, error)

	mu              sync.Mutex
	keepaliveIDs    []string
	releasedIDs     []string
	keepaliveNotify chan struct{}
}

func (f *fakeCoordinatorClient) TakeLease(ctx context.Context, req *systemtestpb.TakeLeaseRequest, _ ...grpc.CallOption) (*systemtestpb.TakeLeaseResponse, error) {
	return f.takeLeaseFn(ctx, req)
}

func (f *fakeCoordinatorClient) Status(ctx context.Context, req *systemtestpb.StatusRequest, _ ...grpc.CallOption) (*systemtestpb.StatusResponse, error) {
	return f.statusFn(ctx, req)
}

func (f *fakeCoordinatorClient) Keepalive(_ context.Context, req *systemtestpb.KeepaliveRequest, _ ...grpc.CallOption) (*systemtestpb.KeepaliveResponse, error) {
	f.mu.Lock()
	f.keepaliveIDs = append(f.keepaliveIDs, req.GetLeaseId())
	ch := f.keepaliveNotify
	f.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return &systemtestpb.KeepaliveResponse{}, nil
}

func (f *fakeCoordinatorClient) ReleaseLease(_ context.Context, req *systemtestpb.ReleaseRequest, _ ...grpc.CallOption) (*systemtestpb.ReleaseResponse, error) {
	f.mu.Lock()
	f.releasedIDs = append(f.releasedIDs, req.GetLeaseId())
	f.mu.Unlock()
	return &systemtestpb.ReleaseResponse{}, nil
}

func (f *fakeCoordinatorClient) keepaliveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keepaliveIDs)
}

func (f *fakeCoordinatorClient) released() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.releasedIDs))
	copy(out, f.releasedIDs)
	return out
}

func withFastLeaseTimers(t *testing.T) {
	t.Helper()
	origKeepalive := keepaliveInterval
	origPoll := statusPollInterval
	keepaliveInterval = 10 * time.Millisecond
	statusPollInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		keepaliveInterval = origKeepalive
		statusPollInterval = origPoll
	})
}

func TestAcquireLease_KeepaliveWhilePending(t *testing.T) {
	withFastLeaseTimers(t)

	client := &fakeCoordinatorClient{}
	client.takeLeaseFn = func(_ context.Context, _ *systemtestpb.TakeLeaseRequest) (*systemtestpb.TakeLeaseResponse, error) {
		return &systemtestpb.TakeLeaseResponse{
			Status:  systemtestpb.LeaseStatus_PENDING,
			LeaseId: "lease-pending",
		}, nil
	}
	client.statusFn = func(_ context.Context, req *systemtestpb.StatusRequest) (*systemtestpb.StatusResponse, error) {
		if req.GetLeaseId() != "lease-pending" {
			t.Errorf("Status called with lease_id %q, want %q", req.GetLeaseId(), "lease-pending")
		}
		if client.keepaliveCount() < 2 {
			return &systemtestpb.StatusResponse{Status: systemtestpb.LeaseStatus_PENDING}, nil
		}
		return &systemtestpb.StatusResponse{
			Status: systemtestpb.LeaseStatus_SUCCEEDED,
			Outputs: map[string]*systemtestpb.Value{
				"endpoint": {Value: &systemtestpb.Value_Str{Str: "http://127.0.0.1:8080"}},
			},
		}, nil
	}

	fx := &resolvedFixture{Name: "slow-fixture", Description: &systemtestpb.FixtureDescription{}}
	lease, err := acquireLease(context.Background(), client, fx, "client-1", 60, 2*time.Second)
	if err != nil {
		t.Fatalf("acquireLease returned unexpected error: %v", err)
	}
	if lease.ID != "lease-pending" {
		t.Fatalf("lease.ID = %q, want %q", lease.ID, "lease-pending")
	}
	if got := client.keepaliveCount(); got < 2 {
		t.Fatalf("expected >= 2 keepalives while PENDING, got %d", got)
	}
	if got := client.released(); len(got) != 0 {
		t.Fatalf("expected no ReleaseLease calls on success, got %v", got)
	}

	releaseLease(client, lease)
	countAfterRelease := client.keepaliveCount()
	time.Sleep(40 * time.Millisecond)
	if got := client.keepaliveCount(); got != countAfterRelease {
		t.Fatalf("keepalive continued after releaseLease: before=%d after=%d", countAfterRelease, got)
	}
	if got := client.released(); len(got) != 1 || got[0] != "lease-pending" {
		t.Fatalf("released IDs = %v, want [lease-pending]", got)
	}
}

func TestAcquireLease_StopsKeepaliveAndReleasesOnFailure(t *testing.T) {
	withFastLeaseTimers(t)

	client := &fakeCoordinatorClient{}
	client.takeLeaseFn = func(_ context.Context, _ *systemtestpb.TakeLeaseRequest) (*systemtestpb.TakeLeaseResponse, error) {
		return &systemtestpb.TakeLeaseResponse{
			Status:  systemtestpb.LeaseStatus_PENDING,
			LeaseId: "lease-fail",
		}, nil
	}
	client.statusFn = func(_ context.Context, _ *systemtestpb.StatusRequest) (*systemtestpb.StatusResponse, error) {
		if client.keepaliveCount() < 1 {
			return &systemtestpb.StatusResponse{Status: systemtestpb.LeaseStatus_PENDING}, nil
		}
		return &systemtestpb.StatusResponse{
			Status:   systemtestpb.LeaseStatus_FAILED,
			Messages: []string{"startup crashed"},
		}, nil
	}

	fx := &resolvedFixture{Name: "failing-fixture", Description: &systemtestpb.FixtureDescription{}}
	_, err := acquireLease(context.Background(), client, fx, "client-1", 60, 2*time.Second)
	var failedErr *fixtureFailedError
	if !errors.As(err, &failedErr) {
		t.Fatalf("expected *fixtureFailedError, got %v", err)
	}
	if got := client.keepaliveCount(); got < 1 {
		t.Fatalf("expected >= 1 keepalive while PENDING, got %d", got)
	}
	if got := client.released(); len(got) != 1 || got[0] != "lease-fail" {
		t.Fatalf("released IDs = %v, want [lease-fail]", got)
	}

	countAfterFailure := client.keepaliveCount()
	time.Sleep(40 * time.Millisecond)
	if got := client.keepaliveCount(); got != countAfterFailure {
		t.Fatalf("keepalive continued after failure: before=%d after=%d", countAfterFailure, got)
	}
}

func TestAcquireLease_StopsKeepaliveAndReleasesOnCancel(t *testing.T) {
	withFastLeaseTimers(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := &fakeCoordinatorClient{
		keepaliveNotify: make(chan struct{}, 1),
	}
	client.takeLeaseFn = func(_ context.Context, _ *systemtestpb.TakeLeaseRequest) (*systemtestpb.TakeLeaseResponse, error) {
		return &systemtestpb.TakeLeaseResponse{
			Status:  systemtestpb.LeaseStatus_PENDING,
			LeaseId: "lease-cancel",
		}, nil
	}
	client.statusFn = func(_ context.Context, _ *systemtestpb.StatusRequest) (*systemtestpb.StatusResponse, error) {
		return &systemtestpb.StatusResponse{Status: systemtestpb.LeaseStatus_PENDING}, nil
	}

	go func() {
		<-client.keepaliveNotify
		cancel()
	}()

	fx := &resolvedFixture{Name: "cancelled-fixture", Description: &systemtestpb.FixtureDescription{}}
	_, err := acquireLease(ctx, client, fx, "client-1", 60, 2*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if got := client.keepaliveCount(); got < 1 {
		t.Fatalf("expected >= 1 keepalive while PENDING, got %d", got)
	}
	if got := client.released(); len(got) != 1 || got[0] != "lease-cancel" {
		t.Fatalf("released IDs = %v, want [lease-cancel]", got)
	}

	countAfterCancel := client.keepaliveCount()
	time.Sleep(40 * time.Millisecond)
	if got := client.keepaliveCount(); got != countAfterCancel {
		t.Fatalf("keepalive continued after cancel: before=%d after=%d", countAfterCancel, got)
	}
}
