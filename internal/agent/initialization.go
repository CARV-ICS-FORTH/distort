package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"sigs.k8s.io/controller-runtime/pkg/log"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
)

var errInitialization = errors.New("volume initialization failed")

// The regular serial lock covers reconciles in one process. Keep a second
// lock on the host's shared /dev across the last API read, the write pass
// and its status acknowledgement, including during agent rollouts. Never
// unlink a lock file while another process could have the inode open.
func (p *PartitionManager) lockInitialization(serial string) (*os.File, error) {
	root := "/dev"
	if p.probe != nil {
		root = p.probe.usage.block
	}
	return lockHostSerial(root, "init", serial)
}

func lockHostSerial(root, operation, serial string) (*os.File, error) {
	name := fmt.Sprintf(".distort-%s-%x", operation, sha256.Sum256([]byte(serial)))
	f, err := os.OpenFile(filepath.Join(root, name), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s lock: %w", operation, err)
	}
	return f, nil
}

func validateInitialization(s storagev1alpha1.NVMePartitionStatus) error {
	if !s.InitializationRequired {
		if (s.AllocationPhase == "" || s.AllocationPhase == allocationPublishing) && s.InitializationDurationMillis == 0 {
			return nil
		}
		return fmt.Errorf("missing fresh initialization intent, operator review required")
	}
	if s.AllocationPhase == "" || (s.AllocationPhase != allocationPublishing && (s.NQN != "" || s.PortalIP != "" || s.PortalPort != 0 || s.State == storagev1alpha1.NVMePartitionStateExported)) {
		return fmt.Errorf("initialization conflicts with prior exposure")
	}
	done := s.AllocationPhase == allocationInitialized || s.AllocationPhase == allocationPublishing
	if done != (s.InitializationDurationMillis > 0) {
		return fmt.Errorf("initialization completion evidence disagrees with phase")
	}
	return nil
}

func (a allocation) initialize(ctx context.Context, id plugins.VolumeIdentity) error {
	lock, err := a.manager.lockInitialization(a.part.Spec.ParentDeviceSerialNumber)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if a.part.Status.AllocationPhase == allocationVerified {
		if err := a.advance(ctx, allocationInitializing, id); err != nil {
			return err
		}
	}
	if a.part.Status.AllocationPhase != allocationInitializing || !a.part.Status.InitializationRequired {
		return fmt.Errorf("no durable permission to initialize")
	}
	if err := validateInitialization(a.part.Status); err != nil {
		return err
	}
	if err := a.confirm(ctx); err != nil {
		return err
	}
	current, err := a.verified(ctx)
	if err != nil {
		return err
	}
	if current != id {
		return fmt.Errorf("storage changed before initialization")
	}
	start := time.Now()
	if err := a.clearWhileAuthorized(ctx, id); err != nil {
		return fmt.Errorf("%w: %w", errInitialization, err)
	}
	duration := max(int64(1), time.Since(start).Milliseconds())
	if err := a.confirm(ctx); err != nil {
		return err
	}
	current, err = a.verified(ctx)
	if err != nil {
		return err
	}
	if current != id {
		return fmt.Errorf("storage changed during initialization")
	}
	if err := a.manager.updatePartitionStatus(ctx, a.part, func(s *storagev1alpha1.NVMePartitionStatus) {
		s.AllocationPhase = allocationInitialized
		s.InitializationDurationMillis = duration
		storeIdentity(s, id)
	}); err != nil {
		return err
	}
	log.FromContext(ctx).Info("Verified zeroed NVMe allocation", "partition", a.part.Name, "bytes", id.CapacityBytes, "durationMillis", duration)
	return nil
}

// A large initialization can outlive a PVC or its claim. Cancellation
// signals the backend and we wait for it to return before releasing the lock.
func (a allocation) clearWhileAuthorized(ctx context.Context, id plugins.VolumeIdentity) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := a.manager.revalidateDevice(ctx, a.part, a.device, a.device.Status.ActiveBackend); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err := a.volume.InitializeVolume(ctx, a.path(), id)
	if err == nil {
		err = context.Cause(ctx)
	}
	cancel(nil)
	<-done
	return err
}
