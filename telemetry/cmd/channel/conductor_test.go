package channel

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestReconcileWorkerLifecycle(t *testing.T) {
	var starts atomic.Int32
	run := func(ctx context.Context) error { starts.Add(1); <-ctx.Done(); return ctx.Err() }
	registry := map[string]*worker{}
	wake := make(chan struct{}, 1)
	reconcileNow := func(wanted map[string]workerSpec) {
		t.Helper()
		if err := reconcile(context.Background(), registry, wanted, wake); err != nil {
			t.Fatal(err)
		}
	}
	wanted := map[string]workerSpec{"odom": {"Odometry", run}}
	reconcileNow(wanted)
	first := registry["odom"]
	reconcileNow(wanted)
	if first != registry["odom"] {
		t.Fatal("replaced active worker")
	}
	wanted["odom"] = workerSpec{"String", run}
	reconcileNow(wanted)
	if first == registry["odom"] {
		t.Fatal("type change retained worker")
	}
	reconcileNow(nil)
	if starts.Load() != 2 || len(registry) != 0 {
		t.Fatal("unexpected worker count")
	}
}
func TestFailedWorkerBacksOff(t *testing.T) {
	workers := map[string]*worker{}
	wake := make(chan struct{}, 1)
	wanted := map[string]workerSpec{"tasks": {"String", func(context.Context) error { return context.DeadlineExceeded }}}
	if err := reconcile(context.Background(), workers, wanted, wake); err != nil {
		t.Fatal(err)
	}
	<-wake
	if err := reconcile(context.Background(), workers, wanted, wake); err != nil {
		t.Fatal(err)
	}
	if workers["tasks"].done != nil || !workers["tasks"].retry.After(time.Now()) {
		t.Fatal("missing retry delay")
	}
}
