package csi

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"

	"distort/internal/volumeidentity"
)

type publishFixture struct {
	req                                   *csipb.NodePublishVolumeRequest
	server                                *NodeServer
	stage, bind, other                    string
	clones, attaches, closed, disconnects int
	readOnly                              bool
	unmounts                              []string
	onClone, onReadOnly, onAttach         func()
}

func (f *publishFixture) row(id int, device, root, target, fs, mode string) string {
	return fmt.Sprintf("%d 1 %s %s %s %s - %s /dev/nvme2n1 rw\n", id, device, root, target, mode, fs)
}

func newPublishFixture(t *testing.T) *publishFixture {
	t.Helper()
	f := &publishFixture{req: f35PublishRequest(t)}
	f.stage = f.row(41, "259:7", "/", f.req.StagingTargetPath, "ext4", "rw")
	installMountInfoTestState(t, "")
	sameMountFile = func(os.FileInfo, os.FileInfo) bool { return true }
	readMountInfo = func() ([]byte, error) {
		return []byte("1 0 8:1 / / rw - ext4 /dev/root rw\n" + f.stage + f.bind + f.other), nil
	}
	nqn := f.req.VolumeContext["nqn"]
	f.server = &NodeServer{
		getDeviceByNQN: func(_ context.Context, got string) (string, error) {
			if got != nqn {
				return "", fmt.Errorf("unexpected NQN %s", got)
			}
			return "/dev/nvme2n1", nil
		},
		getMountID: func(path string) (uint64, error) {
			r, err := mountAt(path)
			if err != nil {
				return 0, err
			}
			if r == nil {
				return 1, nil
			}
			return r.id, nil
		},
		cloneMount: func(stage *mountRecord) (bindTree, error) {
			if stage.target != f.req.StagingTargetPath || stage.id != 41 {
				return nil, fmt.Errorf("unexpected stage %+v", stage)
			}
			f.clones++
			if f.onClone != nil {
				f.onClone()
			}
			return f, nil
		},
		unstageMount: func(ctx context.Context, path string) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			f.unmounts = append(f.unmounts, path)
			switch path {
			case f.req.StagingTargetPath:
				f.stage = ""
			case f.req.TargetPath:
				f.bind = ""
			default:
				return fmt.Errorf("unmount of unexpected path %s", path)
			}
			return nil
		},
		disconnectRDMA: func(_ context.Context, got string) error {
			if got != nqn {
				return fmt.Errorf("disconnect of unexpected NQN %s", got)
			}
			f.disconnects++
			return nil
		},
	}
	return f
}
func (f *publishFixture) mountID() uint64 { return 42 }
func (f *publishFixture) rollback() error {
	if strings.HasPrefix(f.bind, "42 ") {
		f.unmounts = append(f.unmounts, f.req.TargetPath)
		f.bind = ""
	}
	return nil
}
func (f *publishFixture) close() { f.closed++ }
func (f *publishFixture) makeReadOnly() error {
	f.readOnly = true
	if f.onReadOnly != nil {
		f.onReadOnly()
	}
	return nil
}
func (f *publishFixture) attach(target string) error {
	if target != f.req.TargetPath || f.readOnly != f.req.Readonly {
		return fmt.Errorf("wrong target or access mode")
	}
	mode := "rw"
	if f.readOnly {
		mode = "ro"
	}
	f.attaches++
	f.bind = f.row(42, "259:7", "/", target, "ext4", mode)
	if f.onAttach != nil {
		f.onAttach()
	}
	return nil
}

func TestF35RejectsUnsafeStaging(t *testing.T) {
	for _, test := range []string{"wrong namespace", "wrong fs", "wrong root", "read-only", "missing flags", "stacked", "unreadable", "wrong NQN", "legacy", "stale device", "wrong target mode", "target subdirectory"} {
		t.Run(test, func(t *testing.T) {
			f := newPublishFixture(t)
			path := f.req.StagingTargetPath
			switch test {
			case "wrong namespace":
				f.stage = f.row(41, "259:8", "/", path, "ext4", "rw")
			case "wrong fs":
				f.stage = f.row(41, "259:7", "/", path, "xfs", "rw")
			case "wrong root":
				f.stage = f.row(41, "259:7", "/sub", path, "ext4", "rw")
			case "read-only":
				f.stage = f.row(41, "259:7", "/", path, "ext4", "ro")
			case "missing flags":
				f.stage = f.row(41, "259:7", "/", path, "ext4", "noexec")
			case "stacked":
				f.stage += f.row(45, "259:7", "/", path, "ext4", "rw")
			case "unreadable":
				readMountInfo = func() ([]byte, error) { return nil, os.ErrPermission }
			case "wrong NQN":
				f.req.VolumeContext["nqn"] = "nqn.other"
			case "legacy":
				f.req.VolumeId = "legacy"
			case "stale device":
				f.server.getDeviceByNQN = func(context.Context, string) (string, error) { return "", errNVMePending }
			case "wrong target mode":
				f.bind = f.row(42, "259:7", "/", f.req.TargetPath, "ext4", "ro")
			case "target subdirectory":
				f.bind = f.row(42, "259:7", "/sub", f.req.TargetPath, "ext4", "rw")
			}
			_, err := f.server.NodePublishVolume(t.Context(), f.req)
			requireCode(t, err, codes.FailedPrecondition)
			if f.clones != 0 || len(f.unmounts) > 0 || f.disconnects != 0 {
				t.Fatal("unsafe request reached mount operations")
			}
		})
	}
}

func TestF35PublishRollback(t *testing.T) {
	for _, test := range []string{"source lost before attach", "source replaced after attach", "source lost after attach", "live namespace changed", "target replaced", "cancel read-only", "cancel after attach", "mountinfo lost"} {
		t.Run(test, func(t *testing.T) {
			f := newPublishFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.req.Readonly = true
			code := codes.FailedPrecondition
			attaches, rollbacks := 1, 1
			switch test {
			case "source lost before attach":
				f.onClone = func() { f.stage = "" }
				attaches, rollbacks = 0, 0
			case "source replaced after attach":
				f.onAttach = func() { f.stage = f.row(45, "259:7", "/", f.req.StagingTargetPath, "ext4", "rw") }
			case "source lost after attach":
				f.onAttach = func() { f.stage = "" }
			case "live namespace changed":
				f.onAttach = func() { deviceNumber = func(string) (string, error) { return "259:8", nil } }
			case "target replaced":
				rollbacks = 0
				f.onAttach = func() { f.bind = f.row(46, "259:9", "/", f.req.TargetPath, "ext4", "rw") }
			case "cancel read-only":
				f.onReadOnly = cancel
				attaches, rollbacks, code = 0, 0, codes.Canceled
			case "cancel after attach":
				f.onAttach = cancel
				code = codes.Canceled
			case "mountinfo lost":
				f.onAttach = func() { readMountInfo = func() ([]byte, error) { return nil, os.ErrPermission } }
			}
			_, err := f.server.NodePublishVolume(ctx, f.req)
			requireCode(t, err, code)
			if f.clones != 1 || f.attaches != attaches || f.closed != 1 || len(f.unmounts) != rollbacks || f.disconnects != 0 {
				t.Fatalf("unexpected rollback: %+v", f)
			}
			if test == "target replaced" {
				if !strings.HasPrefix(f.bind, "46 ") {
					t.Fatal("removed replacement")
				}
			} else if f.bind != "" {
				t.Fatal("leaked new bind")
			}
		})
	}
}

func TestF35RestartAndRetry(t *testing.T) {
	for _, ro := range []bool{false, true} {
		t.Run(fmt.Sprint(ro), func(t *testing.T) {
			f := newPublishFixture(t)
			f.req.Readonly = ro
			f.req.VolumeContext = nil // reconstructed entirely from the handle
			if _, err := f.server.NodePublishVolume(t.Context(), f.req); err != nil {
				t.Fatal(err)
			}
			previous := f.server
			f.server = &NodeServer{getDeviceByNQN: previous.getDeviceByNQN, getMountID: previous.getMountID, cloneMount: previous.cloneMount}
			if _, err := f.server.NodePublishVolume(t.Context(), f.req); err != nil {
				t.Fatal(err)
			}
			f.req.Readonly = !ro
			_, err := f.server.NodePublishVolume(t.Context(), f.req)
			requireCode(t, err, codes.FailedPrecondition)
			if f.clones != 1 || f.attaches != 1 || f.closed != 1 || f.bind == "" {
				t.Fatal("retry replaced a live bind")
			}
		})
	}
}

func TestF35UnstagePreservesPublishedAndForeignMounts(t *testing.T) {
	for _, test := range []string{"sibling", "missing stage with sibling", "foreign stage", "foreign target"} {
		t.Run(test, func(t *testing.T) {
			f := newPublishFixture(t)
			f.other = f.row(46, "259:7", "/sub", "/other", "ext4", "rw")
			switch test {
			case "missing stage with sibling":
				f.stage = ""
			case "foreign stage":
				f.other = ""
				f.stage = f.row(41, "259:8", "/", f.req.StagingTargetPath, "ext4", "rw")
			case "foreign target":
				f.other = ""
				f.bind = f.row(42, "259:8", "/", f.req.TargetPath, "ext4", "rw")
			}
			var err error
			if test == "foreign target" {
				_, err = f.server.NodeUnpublishVolume(t.Context(), &csipb.NodeUnpublishVolumeRequest{VolumeId: f.req.VolumeId, TargetPath: f.req.TargetPath})
			} else {
				_, err = f.server.NodeUnstageVolume(t.Context(), &csipb.NodeUnstageVolumeRequest{VolumeId: f.req.VolumeId, StagingTargetPath: f.req.StagingTargetPath})
			}
			requireCode(t, err, codes.FailedPrecondition)
			if len(f.unmounts) != 0 || f.disconnects != 0 {
				t.Fatal("disrupted a sibling or foreign volume")
			}
		})
	}
}

func TestF35PublishSerializesConflictingOperations(t *testing.T) {
	f := newPublishFixture(t)
	attached := make(chan struct{})
	resume := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.onAttach = func() {
		close(attached)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	done := make(chan error, 1)
	go func() { _, err := f.server.NodePublishVolume(ctx, f.req); done <- err }()
	select {
	case <-attached:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Contending calls must wait without holding a subset of the keys.
	other, err := volumeidentity.New("default", "other", "uid-b")
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := f.server.NodeUnstageVolume(ctx, &csipb.NodeUnstageVolumeRequest{VolumeId: f.req.VolumeId, StagingTargetPath: f.req.StagingTargetPath})
			return err
		},
		func(ctx context.Context) error {
			_, err := f.server.NodeUnpublishVolume(ctx, &csipb.NodeUnpublishVolumeRequest{VolumeId: other.VolumeHandle, TargetPath: f.req.TargetPath})
			return err
		},
		func(ctx context.Context) error {
			r := validNodeStageRequest(t, "node-a")
			f.server.nodeID = "node-a"
			_, err := f.server.NodeStageVolume(ctx, r)
			return err
		},
	} {
		wait, stop := context.WithTimeout(ctx, 25*time.Millisecond)
		err := call(wait)
		stop()
		requireCode(t, err, codes.DeadlineExceeded)
	}
	unlock, err := f.server.ops.acquire(ctx, volumeidentity.NQN(other.ExternalID), "/other-path")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, err = f.server.NodeUnstageVolume(ctx, &csipb.NodeUnstageVolumeRequest{VolumeId: f.req.VolumeId, StagingTargetPath: f.req.StagingTargetPath})
	requireCode(t, err, codes.FailedPrecondition)
	if f.disconnects != 0 || len(f.unmounts) != 0 || f.bind == "" {
		t.Fatal("unstage disrupted publication")
	}
}
