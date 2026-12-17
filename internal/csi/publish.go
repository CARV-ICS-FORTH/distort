package csi

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Configure the detached clone before it becomes visible at the Pod path.
// Closing an unattached tree discards it, including on cancellation.
type bindTree interface {
	mountID() uint64
	makeReadOnly() error
	attach(string) error
	rollback() error
	close()
}

type publication struct {
	nqn, source, target, filesystem string
	readOnly                        bool
}

func (ns *NodeServer) mountID(path string) (uint64, error) {
	if ns.getMountID != nil {
		return ns.getMountID(path)
	}
	return pathMountID(path)
}

func (ns *NodeServer) liveDeviceNumber(ctx context.Context, nqn string) (string, error) {
	path, err := ns.findDevice(ctx, nqn)
	if err != nil {
		return "", err
	}
	return deviceNumber(path)
}

func (ns *NodeServer) observePublication(ctx context.Context, p publication) (*mountRecord, *mountRecord, error) {
	dev, err := ns.liveDeviceNumber(ctx, p.nqn)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve live NVMe namespace: %w", err)
	}
	table, err := mountTable()
	if err != nil {
		return nil, nil, err
	}
	stage, err := recordAt(table, p.source)
	if err != nil {
		return nil, nil, err
	}
	if err := checkStage(stage, dev, p.filesystem); err != nil {
		return nil, nil, err
	}
	target, err := recordAt(table, p.target)
	if err != nil {
		return nil, nil, err
	}
	if target != nil {
		if err := verifyPublishedMount(stage, target, p.readOnly); err != nil {
			return nil, nil, err
		}
	}
	for _, record := range []*mountRecord{stage, target} {
		if record == nil {
			continue
		}
		if err := ns.checkMountID(record.target, record.id); err != nil {
			return nil, nil, err
		}
	}
	return stage, target, nil
}

func (ns *NodeServer) checkMountID(path string, want uint64) error {
	id, err := ns.mountID(path)
	if err != nil {
		return fmt.Errorf("resolve mount ID at %s: %w", path, err)
	}
	if id != want {
		return fmt.Errorf("mount changed at %s (got %d, expected %d)", path, id, want)
	}
	return nil
}

func mountPrecondition(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	return status.Error(codes.FailedPrecondition, err.Error())
}

func (ns *NodeServer) publish(ctx context.Context, p publication) error {
	stage, target, err := ns.observePublication(ctx, p)
	if err != nil {
		return mountPrecondition(ctx, err)
	}
	if target != nil {
		return nil
	}
	clone := ns.cloneMount
	if clone == nil {
		clone = cloneStage
	}
	tree, err := clone(stage)
	if err != nil {
		return mountPrecondition(ctx, err)
	}
	defer tree.close()
	id := tree.mountID()
	if err := ns.attachBind(ctx, p, stage, tree); err != nil {
		return err
	}

	current, bound, err := ns.observePublication(ctx, p)
	if err == nil && (current.id != stage.id || current.majorMinor != stage.majorMinor || bound == nil || bound.id != id) {
		err = fmt.Errorf("staging or published mount changed during bind")
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		return nil
	}
	// The still-open descriptor identifies our mount even if the target
	// was overmounted, removed or replaced while verifying it.
	if cleanupErr := tree.rollback(); cleanupErr != nil {
		return status.Errorf(codes.Internal, "%v; bind cleanup failed: %v", err, cleanupErr)
	}
	return mountPrecondition(ctx, err)
}

func (ns *NodeServer) attachBind(ctx context.Context, p publication, stage *mountRecord, tree bindTree) error {
	if p.readOnly {
		if err := tree.makeReadOnly(); err != nil {
			return nodeOperationError(ctx, "Failed to make detached bind read-only", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if err := ns.createDirectory(p.target, 0750); err != nil {
		return nodeOperationError(ctx, "Failed to create publish target", err)
	}
	if err := ns.checkMountID(p.source, stage.id); err != nil {
		return mountPrecondition(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if err := tree.attach(p.target); err != nil {
		var mismatch *mountMismatchError
		if errors.As(err, &mismatch) {
			return mountPrecondition(ctx, err)
		}
		return nodeOperationError(ctx, "Failed to attach bind mount", err)
	}
	return nil
}
