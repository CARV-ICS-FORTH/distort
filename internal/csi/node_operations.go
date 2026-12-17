package csi

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"distort/internal/volumeidentity"
)

// Claim the volume and every participating path in one critical section.
// Waiters never hold a partial set. Unrelated requests can run concurrently.
type nodeOperations struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

func (ops *nodeOperations) acquire(ctx context.Context, nqn string, paths ...string) (func(), error) {
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	keys := append([]string{nqn}, paths...) // NQNs cannot collide with absolute paths.
	for {
		if err := wait.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		ops.mu.Lock()
		if ops.held == nil {
			ops.held = make(map[string]chan struct{})
		}
		var busy chan struct{}
		for _, key := range keys {
			if busy = ops.held[key]; busy != nil {
				break
			}
		}
		if busy == nil {
			done := make(chan struct{})
			for _, key := range keys {
				ops.held[key] = done
			}
			ops.mu.Unlock()
			return func() {
				ops.mu.Lock()
				defer ops.mu.Unlock()
				for _, key := range keys {
					delete(ops.held, key)
				}
				close(done)
			}, nil
		}
		ops.mu.Unlock()
		select {
		case <-busy:
		case <-wait.Done():
			return nil, status.FromContextError(wait.Err()).Err()
		}
	}
}

// Reconstruct the expected subsystem after a node-plugin restart. A name-only
// legacy handle cannot identify a partition lifetime across namespaces.
func volumeNQN(handle string) (string, error) {
	ref, err := volumeidentity.ParseVolumeHandle(handle)
	if err != nil {
		return "", status.Error(codes.FailedPrecondition, "Cannot verify a legacy or invalid volume handle on the node")
	}
	id, err := volumeidentity.New(ref.Namespace, ref.Name, ref.UID)
	if err != nil || id.VolumeHandle != handle {
		return "", status.Error(codes.FailedPrecondition, "Volume handle is not canonical")
	}
	return volumeidentity.NQN(id.ExternalID), nil
}
