//go:build linux && mounttest

package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
)

const privateTestDevice = "/dev/test"

// Run only via the private user/mount namespace command in local-testing.md.
// The storage boundary is tmpfs. The mount syscalls and mountinfo are real.
func TestF35PrivateMountNamespace(t *testing.T) {
	mapping, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(mapping))
	if len(fields) != 3 || fields[0] != "0" || fields[1] == "0" || fields[2] != "1" || os.Geteuid() != 0 {
		t.Fatal("expected one unprivileged user mapped to root in a private namespace")
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	target := t.TempDir()
	sentinel := filepath.Join(stage, "sentinel")
	if err := os.WriteFile(sentinel, []byte("host"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", stage, "tmpfs", 0, "size=1m"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Unmount(target, unix.MNT_DETACH); _ = unix.Unmount(stage, unix.MNT_DETACH) }()
	if err := os.WriteFile(sentinel, []byte("volume"), 0600); err != nil {
		t.Fatal(err)
	}
	staged, err := mountAt(stage)
	if err != nil || staged == nil {
		t.Fatalf("missing stage: %v", err)
	}
	original := deviceNumber
	defer func() { deviceNumber = original }()
	deviceNumber = func(string) (string, error) { return staged.majorMinor, nil }
	p := publication{source: stage, target: target, nqn: "test", filesystem: "tmpfs"}
	server := NodeServer{getDeviceByNQN: func(context.Context, string) (string, error) { return privateTestDevice, nil }}
	checkPrivateBindModes(t, &server, p, staged)
	p.readOnly = true
	checkPrivateRollback(t, p, staged)
	// Lose the source after open_tree, exposing the original host directory.
	server.cloneMount = func(record *mountRecord) (bindTree, error) {
		tree, err := cloneStage(record)
		if err != nil {
			return nil, err
		}
		if err := unix.Unmount(stage, 0); err != nil {
			tree.close()
			t.Fatal(err)
		}
		return tree, nil
	}
	requireCode(t, server.publish(t.Context(), p), codes.FailedPrecondition)
	if m, err := mountAt(stage); err != nil || m != nil {
		t.Fatalf("stage was not removed: %+v %v", m, err)
	}
	requireCode(t, server.publish(t.Context(), p), codes.FailedPrecondition)
	if m, err := mountAt(target); err != nil || m != nil {
		t.Fatalf("unexpected bind: %+v %v", m, err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "host" {
		t.Fatalf("host sentinel: %q %v", data, err)
	}
}

func checkPrivateBindModes(t *testing.T, server *NodeServer, p publication, staged *mountRecord) {
	t.Helper()
	target := p.target
	for _, ro := range []bool{false, true} {
		p.readOnly = ro
		for range 2 {
			if err := server.publish(t.Context(), p); err != nil {
				t.Fatalf("publish readOnly=%v: %v", ro, err)
			}
		}
		bound, err := mountAt(target)
		if err != nil || bound == nil {
			t.Fatalf("missing bind: %v", err)
		}
		t.Logf("stage mount %d, published mount %d, device %s, readOnly=%v", staged.id, bound.id, staged.majorMinor, ro)
		if data, err := os.ReadFile(filepath.Join(target, "sentinel")); err != nil || string(data) != "volume" {
			t.Fatalf("wrong source: %q, %v", data, err)
		}
		err = os.WriteFile(filepath.Join(target, fmt.Sprint(ro)), nil, 0600)
		if (ro && !errors.Is(err, unix.EROFS)) || (!ro && err != nil) {
			t.Fatalf("readOnly=%v write: %v", ro, err)
		}
		if err := unmount(t.Context(), target); err != nil {
			t.Fatal(err)
		}
	}
}

func checkPrivateRollback(t *testing.T, p publication, staged *mountRecord) {
	t.Helper()
	target := p.target
	var server NodeServer
	// Fail the live namespace lookup only after attachment. The rollback
	// must detach the exact clone and leave the staging mount intact.
	lookups := 0
	server.getDeviceByNQN = func(context.Context, string) (string, error) {
		lookups++
		if lookups == 2 {
			return "", errNVMePending
		}
		return privateTestDevice, nil
	}
	requireCode(t, server.publish(t.Context(), p), codes.FailedPrecondition)
	if m, err := mountAt(target); err != nil || m != nil || lookups != 2 {
		t.Fatalf("post-bind cleanup: %+v %v lookups=%d", m, err, lookups)
	}
	// Replace the just-attached bind with a separate filesystem before
	// post-validation. A path-based rollback would unmount the replacement.
	lookups = 0
	server.getDeviceByNQN = func(context.Context, string) (string, error) {
		lookups++
		if lookups == 2 {
			if err := unix.Unmount(target, unix.MNT_DETACH); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mount("tmpfs", target, "tmpfs", 0, "size=1m"); err != nil {
				t.Fatal(err)
			}
		}
		return privateTestDevice, nil
	}
	requireCode(t, server.publish(t.Context(), p), codes.FailedPrecondition)
	if m, err := mountAt(target); err != nil || m == nil || m.majorMinor == staged.majorMinor {
		t.Fatalf("lost replacement: %+v %v", m, err)
	}
	if err := unix.Unmount(target, 0); err != nil {
		t.Fatal(err)
	}
}
