package csi

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A bind of the same namespace can outlive the staging mount. Disconnecting
// while any such mount remains would disrupt an active consumer.
func otherMount(records []mountRecord, dev, except string) error {
	for i := range records {
		if records[i].majorMinor == dev && records[i].target != except {
			return fmt.Errorf("device %s is still mounted at %s", dev, records[i].target)
		}
	}
	return nil
}

func (ns *NodeServer) cleanupMount(ctx context.Context, volID, path string, unstage bool) error {
	nqn, err := volumeNQN(volID)
	if err != nil {
		return err
	}
	release, err := ns.ops.acquire(ctx, nqn, path)
	if err != nil {
		return err
	}
	defer release()
	table, err := mountTable()
	if err != nil {
		return mountPrecondition(ctx, err)
	}
	record, err := recordAt(table, path)
	if err != nil {
		return mountPrecondition(ctx, err)
	}
	if record == nil && !unstage {
		return nil
	}
	dev, err := ns.liveDeviceNumber(ctx, nqn)
	if err != nil {
		if record == nil && errors.Is(err, errNVMePending) {
			return nil
		}
		return mountPrecondition(ctx, err)
	}
	if unstage {
		if err := otherMount(table, dev, path); err != nil {
			return mountPrecondition(ctx, err)
		}
	}
	if record != nil {
		if _, supported := supportedFilesystems[record.filesystem]; record.majorMinor != dev || record.root != "/" || !supported {
			return status.Errorf(codes.FailedPrecondition, "Refusing to unmount a different volume at %s", path)
		}
		if err := ns.checkMountID(path, record.id); err != nil {
			return mountPrecondition(ctx, err)
		}
		if err := ns.unmount(ctx, path); err != nil {
			return nodeOperationError(ctx, "Failed to unmount volume", err)
		}
	}
	if !unstage {
		return nil
	}
	table, err = mountTable()
	if err != nil {
		return mountPrecondition(ctx, err)
	}
	if err := otherMount(table, dev, ""); err != nil {
		return mountPrecondition(ctx, err)
	}
	if err := ns.disconnect(ctx, nqn); err != nil {
		return nodeOperationError(ctx, "Failed to disconnect NVMe target", err)
	}
	return nil
}

// A failed stage may have reconnected a device used by another mount.
// Keep that connection and never remove a foreign or unverified mount.
func (ns *NodeServer) rollbackStage(ctx context.Context, stage validatedNodeStageRequest, device string, mounted, connected bool) error {
	if !mounted && !connected {
		return nil
	}
	table, err := mountTable()
	if err != nil {
		return err
	}
	record, err := recordAt(table, stage.stagingTargetPath)
	if err != nil {
		return err
	}
	if device != "" {
		dev, err := deviceNumber(device)
		if err != nil {
			return err
		}
		if mounted && record != nil {
			if record.majorMinor != dev || record.root != "/" || record.filesystem != stage.filesystem {
				return fmt.Errorf("staging mount changed during rollback")
			}
			if err := ns.checkMountID(record.target, record.id); err != nil {
				return err
			}
			if err := ns.unmount(ctx, record.target); err != nil {
				return err
			}
			table, err = mountTable()
			if err != nil {
				return err
			}
		}
		if err := otherMount(table, dev, ""); err != nil {
			return err
		}
	} else if record != nil {
		return fmt.Errorf("cannot verify existing staging mount without a device")
	}
	if connected {
		return ns.disconnect(ctx, stage.nqn)
	}
	return nil
}
