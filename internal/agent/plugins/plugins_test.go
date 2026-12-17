package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"distort/internal/capacity"
	"distort/internal/volumeidentity"
)

func writeTestExecutable(t *testing.T, directory, name, body string) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\nset -eu\n"+body+"\n"), 0755); err != nil {
		t.Fatalf("writing test executable %s: %v", name, err)
	}
	return path
}

func TestBuiltInPluginsAreRegistered(t *testing.T) {
	for _, name := range []string{"spdk", "kernel"} {
		backend, err := GetTargetBackend(name)
		if err != nil || backend.Name() != name {
			t.Fatalf("backend %q is not registered correctly: backend=%v err=%v", name, backend, err)
		}
	}
	for _, name := range []string{"parted", "spdk-lvol"} {
		manager, err := GetVolumeManager(name)
		if err != nil || manager.Name() != name {
			t.Fatalf("volume manager %q is not registered correctly: manager=%v err=%v", name, manager, err)
		}
	}
	if _, err := GetTargetBackend("missing"); err == nil {
		t.Fatal("GetTargetBackend accepted an unregistered backend")
	}
	if _, err := GetVolumeManager("lvm"); err == nil {
		t.Fatal("GetVolumeManager accepted the unimplemented lvm manager")
	}
}

func TestKernelHostAccessRevokesOldHostBeforeAuthorizingReplacement(t *testing.T) {
	oldNVMetPath := nvmetPath
	nvmetPath = t.TempDir()
	t.Cleanup(func() { nvmetPath = oldNVMetPath })
	nqn := "nqn.test:kernel-fencing"
	subsystemPath := filepath.Join(nvmetPath, "subsystems", nqn)
	allowedHostsPath := filepath.Join(subsystemPath, "allowed_hosts")
	portSubsystemsPath := filepath.Join(nvmetPath, "ports", "1", "subsystems")
	for _, path := range []string{allowedHostsPath, portSubsystemsPath, filepath.Join(nvmetPath, "hosts")} {
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(subsystemPath, "attr_allow_any_host"), []byte("1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(subsystemPath, filepath.Join(portSubsystemsPath, nqn)); err != nil {
		t.Fatal(err)
	}

	backend := &KernelBackend{}
	firstHost := "nqn.2026-01.io.distort:host-11111111111111111111111111111111"
	secondHost := "nqn.2026-01.io.distort:host-22222222222222222222222222222222"
	for _, host := range []string{firstHost, secondHost, ""} {
		if err := backend.ReconcileHostAccess(context.Background(), nqn, host); err != nil {
			t.Fatalf("reconciling host %q: %v", host, err)
		}
		entries, err := os.ReadDir(allowedHostsPath)
		if err != nil {
			t.Fatal(err)
		}
		if host == "" && len(entries) != 0 {
			t.Fatalf("revocation retained allowed hosts: %#v", entries)
		}
		if host != "" && (len(entries) != 1 || entries[0].Name() != host) {
			t.Fatalf("allowed hosts after reconciling %q: %#v", host, entries)
		}
		if _, err := os.Lstat(filepath.Join(portSubsystemsPath, nqn)); err != nil {
			t.Fatalf("subsystem port link was not restored: %v", err)
		}
	}
	allowAny, err := os.ReadFile(filepath.Join(subsystemPath, "attr_allow_any_host"))
	if err != nil || strings.TrimSpace(string(allowAny)) != "0" {
		t.Fatalf("allow-any-host remains enabled: value=%q err=%v", allowAny, err)
	}
	linkPath := filepath.Join(portSubsystemsPath, nqn)
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := backend.ReconcileHostAccess(context.Background(), nqn, ""); err != nil {
		t.Fatalf("reconciling already exact access after link loss: %v", err)
	}
	if !kernelLinkMatches(linkPath, subsystemPath) {
		t.Fatal("exact host access reconciliation did not restore the missing port link")
	}
}

func TestKernelExportRepairsAndVerifiesCompleteConfigFSState(t *testing.T) {
	oldNVMetPath := nvmetPath
	nvmetPath = t.TempDir()
	t.Cleanup(func() { nvmetPath = oldNVMetPath })
	backend := &KernelBackend{}
	volumeName := "kernel-repair"
	blockPath := "/dev/nvme0n1p2"
	nqn, err := backend.ExportVolume(context.Background(), volumeName, blockPath, "192.0.2.10", 4420, nil)
	if err != nil {
		t.Fatalf("initial kernel export: %v", err)
	}
	if err := backend.CheckExport(context.Background(), nqn, blockPath, "192.0.2.10", 4420, nil); err != nil {
		t.Fatalf("healthy kernel export rejected: %v", err)
	}

	subsystemPath := filepath.Join(nvmetPath, "subsystems", nqn)
	portPath := filepath.Join(nvmetPath, "ports", kernelPortID)
	corruptions := []struct {
		name  string
		path  string
		value string
	}{
		{name: "namespace device", path: filepath.Join(subsystemPath, "namespaces", "1", "device_path"), value: "/dev/wrong"},
		{name: "namespace enable", path: filepath.Join(subsystemPath, "namespaces", "1", "enable"), value: "0"},
		{name: "address family", path: filepath.Join(portPath, "addr_adrfam"), value: "ipv6"},
		{name: "transport", path: filepath.Join(portPath, "addr_trtype"), value: "tcp"},
		{name: "service", path: filepath.Join(portPath, "addr_trsvcid"), value: "4421"},
		{name: "address", path: filepath.Join(portPath, "addr_traddr"), value: "192.0.2.11"},
	}
	for _, corruption := range corruptions {
		t.Run(corruption.name, func(t *testing.T) {
			if err := os.WriteFile(corruption.path, []byte(corruption.value), 0600); err != nil {
				t.Fatal(err)
			}
			if err := backend.CheckExport(context.Background(), nqn, blockPath, "192.0.2.10", 4420, nil); err == nil {
				t.Fatal("corrupted kernel export passed its health check")
			}
			if _, err := backend.ExportVolume(context.Background(), volumeName, blockPath, "192.0.2.10", 4420, nil); err != nil {
				t.Fatalf("repairing kernel export: %v", err)
			}
		})
	}

	linkPath := filepath.Join(portPath, "subsystems", nqn)
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := backend.CheckExport(context.Background(), nqn, blockPath, "192.0.2.10", 4420, nil); err == nil {
		t.Fatal("kernel export without a port link passed its health check")
	}
	if _, err := backend.ExportVolume(context.Background(), volumeName, blockPath, "192.0.2.10", 4420, nil); err != nil {
		t.Fatalf("repairing missing kernel port link: %v", err)
	}

	namespacePath := filepath.Join(subsystemPath, "namespaces", "1")
	for _, name := range []string{"device_path", "enable"} {
		if err := os.Remove(filepath.Join(namespacePath, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(namespacePath); err != nil {
		t.Fatal(err)
	}
	if err := backend.CheckExport(context.Background(), nqn, blockPath, "192.0.2.10", 4420, nil); err == nil {
		t.Fatal("kernel export without namespace 1 passed its health check")
	}
	if _, err := backend.ExportVolume(context.Background(), volumeName, blockPath, "192.0.2.10", 4420, nil); err != nil {
		t.Fatalf("repairing missing kernel namespace: %v", err)
	}

	if err := os.Remove(filepath.Join(portPath, "addr_traddr")); err != nil {
		t.Fatal(err)
	}
	if err := backend.CheckExport(context.Background(), nqn, blockPath, "192.0.2.10", 4420, nil); err == nil {
		t.Fatal("kernel export without listener address passed its health check")
	}
	if _, err := backend.ExportVolume(context.Background(), volumeName, blockPath, "192.0.2.10", 4420, nil); err != nil {
		t.Fatalf("repairing missing kernel listener address: %v", err)
	}

	extraNamespace := filepath.Join(subsystemPath, "namespaces", "2")
	if err := os.Mkdir(extraNamespace, 0755); err != nil {
		t.Fatal(err)
	}
	if err := backend.CheckExport(context.Background(), nqn, blockPath, "192.0.2.10", 4420, nil); err == nil {
		t.Fatal("kernel export with an extra namespace passed its health check")
	}
	if _, err := backend.ExportVolume(context.Background(), volumeName, blockPath, "192.0.2.10", 4420, nil); err != nil {
		t.Fatalf("removing stale kernel namespace: %v", err)
	}
}

func TestKernelExportUsesIPv6AddressFamily(t *testing.T) {
	oldNVMetPath := nvmetPath
	nvmetPath = t.TempDir()
	t.Cleanup(func() { nvmetPath = oldNVMetPath })
	backend := &KernelBackend{}
	nqn, err := backend.ExportVolume(context.Background(), "kernel-ipv6", "/dev/nvme0n1p3", "2001:db8::10", 4420, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.CheckExport(context.Background(), nqn, "/dev/nvme0n1p3", "2001:db8::10", 4420, nil); err != nil {
		t.Fatalf("IPv6 kernel export rejected: %v", err)
	}
	family, err := configValue(filepath.Join(nvmetPath, "ports", kernelPortID, "addr_adrfam"))
	if err != nil || family != "ipv6" {
		t.Fatalf("kernel address family = %q, err=%v; want ipv6", family, err)
	}
}

func TestKernelExportRetriesAfterPartialLinkFailure(t *testing.T) {
	oldNVMetPath := nvmetPath
	nvmetPath = t.TempDir()
	t.Cleanup(func() { nvmetPath = oldNVMetPath })
	volumeName := "kernel-partial"
	nqn := volumeidentity.NQN(volumeName)
	linkPath := filepath.Join(nvmetPath, "ports", kernelPortID, "subsystems", nqn)
	if err := os.MkdirAll(linkPath, 0755); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(linkPath, "not-a-symlink")
	if err := os.WriteFile(blocker, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	backend := &KernelBackend{}
	if _, err := backend.ExportVolume(context.Background(), volumeName, "/dev/nvme0n1p4", "192.0.2.10", 4420, nil); err == nil {
		t.Fatal("non-symlink port entry did not fail kernel export")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.ExportVolume(context.Background(), volumeName, "/dev/nvme0n1p4", "192.0.2.10", 4420, nil); err != nil {
		t.Fatalf("kernel export did not recover after partial link failure: %v", err)
	}
}

func TestPartedSetupStorageIsIdempotentWhenPartitionExists(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true
	disk.partitions = []partedPartition{{number: 2, start: 1024 * 1024, end: 2*1024*1024 - 1, name: "existing"}}
	if err := (&PartedVolumeManager{}).SetupStorage(context.Background(), disk.devicePath, "nvme0"); err != nil {
		t.Fatalf("SetupStorage returned error for existing partition: %v", err)
	}
	if disk.wipeCalls != 0 {
		t.Fatalf("SetupStorage wiped a device with an existing partition table")
	}
}

func TestPartedVolumesDoNotAliasPartitionOne(t *testing.T) {
	disk := installFakePartedDisk(t)
	manager := &PartedVolumeManager{}
	if err := manager.SetupStorage(context.Background(), disk.devicePath, "nvme0"); err != nil {
		t.Fatal(err)
	}
	first, err := manager.CreateVolume(context.Background(), disk.devicePath, "nvme0", "first", 128*1024*1024)
	if err != nil {
		t.Fatalf("creating first volume: %v", err)
	}
	second, err := manager.CreateVolume(context.Background(), disk.devicePath, "nvme0", "second", 128*1024*1024)
	if err != nil {
		t.Fatalf("creating second volume: %v", err)
	}
	if first.BackendVolumeID != disk.devicePath+"p1" || second.BackendVolumeID != disk.devicePath+"p2" {
		t.Fatalf("volume paths = %q and %q, want distinct p1 and p2", first, second)
	}

	// A fresh manager must recover the durable mapping from the GPT label.
	recovered, err := (&PartedVolumeManager{}).CreateVolume(context.Background(), disk.devicePath, "nvme0", "second", 128*1024*1024)
	if err != nil || recovered != second {
		t.Fatalf("recovering second volume after restart: path=%q err=%v", recovered, err)
	}

	if err := manager.DeleteVolume(context.Background(), disk.devicePath, "nvme0", "first", first); err != nil {
		t.Fatalf("deleting first volume: %v", err)
	}
	third, err := manager.CreateVolume(context.Background(), disk.devicePath, "nvme0", "third", 64*1024*1024)
	if err != nil {
		t.Fatalf("creating volume in reusable partition slot: %v", err)
	}
	if third.BackendVolumeID != disk.devicePath+"p1" {
		t.Fatalf("reusable partition path = %q, want %sp1", third, disk.devicePath)
	}
	if matches := partitionsNamed(disk.partitions, "second"); len(matches) != 1 || matches[0].number != 2 {
		t.Fatalf("deleting p1 damaged surviving volume: %#v", disk.partitions)
	}
	if err := manager.DeleteVolume(context.Background(), disk.devicePath, "nvme0", "first", third); err == nil {
		t.Fatal("deletion accepted a reused partition now owned by another volume")
	}
	if err := manager.DeleteVolume(context.Background(), disk.devicePath, "nvme0", "second", second); err != nil {
		t.Fatalf("deleting second volume: %v", err)
	}
	if matches := partitionsNamed(disk.partitions, "third"); len(matches) != 1 || matches[0].number != 1 {
		t.Fatalf("deleting p2 damaged surviving volume: %#v", disk.partitions)
	}
	fourth, err := manager.CreateVolume(context.Background(), disk.devicePath, "nvme0", "fourth", 64*1024*1024)
	if err != nil {
		t.Fatalf("reusing second partition slot: %v", err)
	}
	if fourth.BackendVolumeID != disk.devicePath+"p2" {
		t.Fatalf("second reusable partition path = %q, want %sp2", fourth, disk.devicePath)
	}
}

type fakePartedDisk struct {
	devicePath             string
	size                   int64
	initialized            bool
	partitions             []partedPartition
	wipeCalls              int
	mklabelCalls           int
	printErr               error
	printOutput            []byte
	wipeErr                error
	createdStartAdjustment int64
	mkpartErr              error
}

func installFakePartedDisk(t *testing.T) *fakePartedDisk {
	t.Helper()
	disk := &fakePartedDisk{devicePath: "/dev/nvme-testn1", size: 1024 * 1024 * 1024}
	oldGUID, oldExtent := probeGUID, checkKernelExtent
	probeGUID = func(_ context.Context, path, tag string) (string, error) { return tag + "-" + filepath.Base(path), nil }
	checkKernelExtent = func(string, int64, int64) error { return nil }
	t.Cleanup(func() { probeGUID, checkKernelExtent = oldGUID, oldExtent })
	oldParted := executeParted
	oldWipefs := executeWipefs
	oldStat := partitionPathStat
	oldPollPeriod := partitionPollPeriod
	oldPollCount := partitionPollCount
	executeParted = disk.runParted
	executeWipefs = func(context.Context, string) ([]byte, error) {
		disk.wipeCalls++
		return []byte("simulated wipefs output"), disk.wipeErr
	}
	partitionPathStat = func(string) (os.FileInfo, error) { return nil, nil }
	partitionPollCount = 1
	t.Cleanup(func() {
		executeParted = oldParted
		executeWipefs = oldWipefs
		partitionPathStat = oldStat
		partitionPollPeriod = oldPollPeriod
		partitionPollCount = oldPollCount
		partitionDeviceLocks.Delete(disk.devicePath)
	})
	return disk
}

func (d *fakePartedDisk) runParted(_ context.Context, args ...string) ([]byte, error) {
	for index, arg := range args {
		switch arg {
		case "print":
			if d.printErr != nil {
				return d.printOutput, d.printErr
			}
			if !d.initialized {
				return []byte("Error: unrecognised disk label"), &exec.ExitError{}
			}
			return []byte(d.table(index+1 < len(args) && args[index+1] == "free")), nil
		case "mklabel":
			d.mklabelCalls++
			d.initialized = true
			d.partitions = nil
			return nil, nil
		case "mkpart":
			if d.mkpartErr != nil {
				return []byte("simulated mkpart failure"), d.mkpartErr
			}
			name := args[index+1]
			start, err := parseByteField(args[index+2])
			if err != nil {
				return nil, err
			}
			end, err := parseByteField(args[index+3])
			if err != nil {
				return nil, err
			}
			start += d.createdStartAdjustment
			number := lowestAvailablePartitionNumber(d.partitions)
			d.partitions = append(d.partitions, partedPartition{number: number, start: start, end: end, name: name})
			return nil, nil
		case "rm":
			number, err := strconv.Atoi(args[index+1])
			if err != nil {
				return nil, err
			}
			for partitionIndex := range d.partitions {
				if d.partitions[partitionIndex].number == number {
					d.partitions = append(d.partitions[:partitionIndex], d.partitions[partitionIndex+1:]...)
					return nil, nil
				}
			}
			return nil, fmt.Errorf("partition %d does not exist", number)
		}
	}
	return nil, fmt.Errorf("unsupported parted arguments: %v", args)
}

func TestPartedSetupStorageFailsClosedOnInspectionAndWipeErrors(t *testing.T) {
	t.Run("inspection error", func(t *testing.T) {
		disk := installFakePartedDisk(t)
		disk.initialized = true
		disk.printErr = syscall.EIO
		disk.printOutput = []byte("input/output error")

		err := (&PartedVolumeManager{}).SetupStorage(context.Background(), disk.devicePath, "nvme0")
		if err == nil || !strings.Contains(err.Error(), "input/output error") {
			t.Fatalf("SetupStorage error = %v, want inspection failure", err)
		}
		if disk.wipeCalls != 0 || disk.mklabelCalls != 0 {
			t.Fatalf("inspection failure caused mutation: wipe=%d mklabel=%d", disk.wipeCalls, disk.mklabelCalls)
		}
	})

	t.Run("wipe error", func(t *testing.T) {
		disk := installFakePartedDisk(t)
		disk.wipeErr = syscall.EACCES

		err := (&PartedVolumeManager{}).SetupStorage(context.Background(), disk.devicePath, "nvme0")
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("SetupStorage error = %v, want wipe failure", err)
		}
		if disk.wipeCalls != 1 || disk.mklabelCalls != 0 {
			t.Fatalf("wipe failure caused unexpected mutation: wipe=%d mklabel=%d", disk.wipeCalls, disk.mklabelCalls)
		}
	})

	t.Run("unlabelled device", func(t *testing.T) {
		disk := installFakePartedDisk(t)
		if err := (&PartedVolumeManager{}).SetupStorage(context.Background(), disk.devicePath, "nvme0"); err != nil {
			t.Fatal(err)
		}
		if disk.wipeCalls != 1 || disk.mklabelCalls != 1 || !disk.initialized {
			t.Fatalf("initialization calls: wipe=%d mklabel=%d initialized=%t", disk.wipeCalls, disk.mklabelCalls, disk.initialized)
		}
	})
}

func (d *fakePartedDisk) table(includeFree bool) string {
	partitions := append([]partedPartition(nil), d.partitions...)
	sort.Slice(partitions, func(i, j int) bool { return partitions[i].start < partitions[j].start })
	var output strings.Builder
	fmt.Fprintf(&output, "BYT;\n%s:%dB:file:512:512:gpt::;\n", d.devicePath, d.size)
	cursor := int64(0)
	for _, partition := range partitions {
		if includeFree && cursor < partition.start {
			fmt.Fprintf(&output, "1:%dB:%dB:%dB:free;\n", cursor, partition.start-1, partition.start-cursor)
		}
		fmt.Fprintf(&output, "%d:%dB:%dB:%dB::%s:;\n", partition.number, partition.start, partition.end, partition.end-partition.start+1, partition.name)
		cursor = partition.end + 1
	}
	if includeFree && cursor < d.size {
		fmt.Fprintf(&output, "1:%dB:%dB:%dB:free;\n", cursor, d.size-1, d.size-cursor)
	}
	return output.String()
}

func TestPartedCreateReturnsCommandFailure(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true
	disk.mkpartErr = &exec.ExitError{}

	_, err := (&PartedVolumeManager{}).CreateVolume(context.Background(), disk.devicePath, "nvme0", "broken", 64*1024*1024)
	if err == nil || !strings.Contains(err.Error(), "simulated mkpart failure") {
		t.Fatalf("CreateVolume error = %v, want mkpart command failure", err)
	}
}

func TestPartedCreateReturnsMissingExecutableFailure(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true
	executeParted = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "distort-parted-does-not-exist", args...).CombinedOutput()
	}

	_, err := (&PartedVolumeManager{}).CreateVolume(context.Background(), disk.devicePath, "nvme0", "missing", 64*1024*1024)
	if err == nil || !strings.Contains(err.Error(), "executable file not found") {
		t.Fatalf("CreateVolume error = %v, want missing executable failure", err)
	}
}

func TestPartedCreateRejectsInsufficientCapacity(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true

	_, err := (&PartedVolumeManager{}).CreateVolume(context.Background(), disk.devicePath, "nvme0", "too-large", 2*disk.size)
	if err == nil || !strings.Contains(err.Error(), "no free extent") {
		t.Fatalf("CreateVolume error = %v, want insufficient capacity failure", err)
	}
}

func TestPartedCreateReturnsUdevTimeout(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true
	partitionPathStat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	partitionPollPeriod = time.Millisecond
	partitionPollCount = 2

	_, err := (&PartedVolumeManager{}).CreateVolume(context.Background(), disk.devicePath, "nvme0", "missing-node", 64*1024*1024)
	if err == nil || !strings.Contains(err.Error(), "did not appear") {
		t.Fatalf("CreateVolume error = %v, want udev timeout", err)
	}
}

func TestPartedCreateHonorsContextCancellationDuringUdevWait(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true
	partitionPathStat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	partitionPollPeriod = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := (&PartedVolumeManager{}).CreateVolume(ctx, disk.devicePath, "nvme0", "cancelled", 64*1024*1024)
	if err != context.Canceled {
		t.Fatalf("CreateVolume error = %v, want context.Canceled", err)
	}
}

func TestPartedCreateVerifiesCreatedBoundaries(t *testing.T) {
	disk := installFakePartedDisk(t)
	disk.initialized = true
	disk.createdStartAdjustment = partitionAlignmentBytes

	_, err := (&PartedVolumeManager{}).CreateVolume(context.Background(), disk.devicePath, "nvme0", "shifted", 64*1024*1024)
	if err == nil || !strings.Contains(err.Error(), "boundaries") {
		t.Fatalf("CreateVolume error = %v, want boundary verification failure", err)
	}
}

func TestPartedRoundsCapacityUp(t *testing.T) {
	disk := installFakePartedDisk(t)
	manager := &PartedVolumeManager{}
	if err := manager.SetupStorage(context.Background(), disk.devicePath, "nvme0"); err != nil {
		t.Fatal(err)
	}
	identity, err := manager.CreateVolume(context.Background(), disk.devicePath, "nvme0", "rounded", 1024*1024+1)
	if err != nil {
		t.Fatalf("CreateVolume returned error: %v", err)
	}
	if identity.CapacityBytes != capacity.AllocationUnitBytes {
		t.Fatalf("allocated capacity = %d, want %d", identity.CapacityBytes, capacity.AllocationUnitBytes)
	}
}

func TestSPDKCoreMaskCannotExecuteShellSyntax(t *testing.T) {
	fakeBin := t.TempDir()
	writeTestExecutable(t, fakeBin, "pidof", "exit 1")
	writeTestExecutable(t, fakeBin, "nvmf_tgt", "exit 0")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	proof := filepath.Join(t.TempDir(), "shell-injection-proof")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := EnsureSPDKRunning(ctx, "0x1; touch "+proof); err == nil {
		t.Fatal("malicious core mask was accepted")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(proof); err == nil {
			t.Fatalf("core mask was interpreted by a shell and created %s", proof)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSPDKStartupUsesExactExecutableAndArguments(t *testing.T) {
	fakeBin := t.TempDir()
	writeTestExecutable(t, fakeBin, "pidof", "exit 1")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SPDK_IOBUF_SMALL_POOL_COUNT", "")
	t.Setenv("SPDK_IOBUF_LARGE_POOL_COUNT", "")

	capture := filepath.Join(t.TempDir(), "nvmf-target-arguments")
	target := writeTestExecutable(t, fakeBin, "nvmf_tgt", fmt.Sprintf("printf '%%s\\n' \"$0\" \"$@\" > %q", capture))
	rpc := writeTestExecutable(t, fakeBin, "rpc.py", `
case "$1" in
  rpc_get_methods) printf '[]\n' ;;
  *) exit 0 ;;
esac`)

	oldTargetExecutable := spdkTargetExecutable
	oldRPCExecutable := spdkRPCExecutable
	oldPrepareSPDKProcess := prepareSPDKProcess
	spdkTargetExecutable = target
	spdkRPCExecutable = rpc
	prepareSPDKProcess = func() error { return nil }
	t.Cleanup(func() {
		spdkTargetExecutable = oldTargetExecutable
		spdkRPCExecutable = oldRPCExecutable
		prepareSPDKProcess = oldPrepareSPDKProcess
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := EnsureSPDKRunning(ctx, "0x3"); err != nil {
		t.Fatalf("EnsureSPDKRunning returned error: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for {
		arguments, err := os.ReadFile(capture)
		if err == nil {
			if got := strings.Fields(string(arguments)); len(got) != 3 || got[0] != target || got[1] != "-m" || got[2] != "0x3" {
				t.Fatalf("nvmf_tgt invocation = %q, want [%q -m 0x3]", got, target)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("nvmf_tgt did not capture its arguments: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSPDKCoreMaskMustMatchRunningNodeProcess(t *testing.T) {
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", `
case "$1" in
  rpc_get_methods) printf '[]\n' ;;
  *) exit 0 ;;
esac`)
	oldInspect := inspectSPDKProcess
	oldRPC := spdkRPCExecutable
	oldManagedExit := spdkManagedExit
	inspectSPDKProcess = func() (spdkProcessState, error) {
		return spdkProcessState{running: true, coreMask: "0x1"}, nil
	}
	spdkRPCExecutable = rpc
	spdkManagedExit = nil
	t.Cleanup(func() {
		inspectSPDKProcess = oldInspect
		spdkRPCExecutable = oldRPC
		spdkManagedExit = oldManagedExit
	})

	if err := EnsureSPDKRunning(context.Background(), "0x0001"); err != nil {
		t.Fatalf("equivalent running core mask was rejected: %v", err)
	}
	if err := EnsureSPDKRunning(context.Background(), "0x3"); err == nil || !strings.Contains(err.Error(), "running nvmf_tgt uses core mask") {
		t.Fatalf("conflicting node-global core mask error = %v", err)
	}
}

func TestSPDKInitializationFailuresTerminateAndPermitCleanRetry(t *testing.T) {
	for _, failedMethod := range []string{"iobuf_set_options", "framework_start_init", "framework_wait_init"} {
		t.Run(failedMethod, func(t *testing.T) {
			fakeBin := t.TempDir()
			writeTestExecutable(t, fakeBin, "pidof", "exit 1")
			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("SPDK_IOBUF_SMALL_POOL_COUNT", "4096")
			t.Setenv("SPDK_IOBUF_LARGE_POOL_COUNT", "256")
			t.Setenv("FAIL_METHOD", failedMethod)
			pidPath := filepath.Join(t.TempDir(), "nvmf-target-pid")
			t.Setenv("SPDK_TEST_PID", pidPath)
			target := writeTestExecutable(t, fakeBin, "nvmf_tgt", `printf '%s' "$$" > "$SPDK_TEST_PID"
exec sleep 30`)
			rpc := writeTestExecutable(t, fakeBin, "rpc.py", `
if [ "$1" = rpc_get_methods ]; then
  printf '[]\n'
elif [ "$1" = "${FAIL_METHOD:-}" ]; then
  printf 'injected failure for %s\n' "$1" >&2
  exit 9
else
  printf 'true\n'
fi`)

			oldTarget := spdkTargetExecutable
			oldRPC := spdkRPCExecutable
			oldPrepare := prepareSPDKProcess
			oldManagedExit := spdkManagedExit
			spdkTargetExecutable = target
			spdkRPCExecutable = rpc
			prepareSPDKProcess = func() error { return nil }
			spdkManagedExit = nil
			t.Cleanup(func() {
				spdkTargetExecutable = oldTarget
				spdkRPCExecutable = oldRPC
				prepareSPDKProcess = oldPrepare
				spdkManagedExit = oldManagedExit
			})

			if err := EnsureSPDKRunning(context.Background(), "0x1"); err == nil || !strings.Contains(err.Error(), failedMethod) {
				t.Fatalf("initialization failure = %v, want %s", err, failedMethod)
			}
			if spdkManagedExit != nil {
				t.Fatal("failed initialization retained managed process state")
			}
			pidBytes, err := os.ReadFile(pidPath)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(string(pidBytes))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("failed initialization left process %d alive: %v", pid, err)
			}

			t.Setenv("FAIL_METHOD", "")
			if err := EnsureSPDKRunning(context.Background(), "0x1"); err != nil {
				t.Fatalf("clean retry failed: %v", err)
			}
			pidBytes, err = os.ReadFile(pidPath)
			if err != nil {
				t.Fatal(err)
			}
			pid, err = strconv.Atoi(string(pidBytes))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			select {
			case <-spdkManagedExit:
				spdkManagedExit = nil
			case <-time.After(time.Second):
				t.Fatal("timed out reaping successful test nvmf_tgt process")
			}
		})
	}
}

func TestSPDKIobufPoolArgs(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		t.Setenv("SPDK_IOBUF_SMALL_POOL_COUNT", "")
		t.Setenv("SPDK_IOBUF_LARGE_POOL_COUNT", "")
		args, enabled, err := spdkIobufPoolArgs()
		if err != nil || enabled || args != nil {
			t.Fatalf("unexpected default options: args=%v enabled=%v err=%v", args, enabled, err)
		}
	})

	t.Run("returns configured pools", func(t *testing.T) {
		t.Setenv("SPDK_IOBUF_SMALL_POOL_COUNT", "4096")
		t.Setenv("SPDK_IOBUF_LARGE_POOL_COUNT", "256")
		args, enabled, err := spdkIobufPoolArgs()
		if err != nil || !enabled {
			t.Fatalf("configured options were rejected: enabled=%v err=%v", enabled, err)
		}
		if got := strings.Join(args, " "); got != "--small-pool-count 4096 --large-pool-count 256" {
			t.Fatalf("unexpected RPC arguments: %s", got)
		}
	})

	for _, tc := range []struct {
		name  string
		small string
		large string
	}{
		{name: "missing large pool", small: "4096"},
		{name: "zero small pool", small: "0", large: "256"},
		{name: "malformed large pool", small: "4096", large: "many"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SPDK_IOBUF_SMALL_POOL_COUNT", tc.small)
			t.Setenv("SPDK_IOBUF_LARGE_POOL_COUNT", tc.large)
			if _, _, err := spdkIobufPoolArgs(); err == nil {
				t.Fatal("invalid pool configuration was accepted")
			}
		})
	}
}

func TestSPDKNVMfTransportArgs(t *testing.T) {
	t.Run("uses SPDK SRQ default", func(t *testing.T) {
		t.Setenv("SPDK_NVMF_MAX_SRQ_DEPTH", "")
		args, err := spdkNVMfTransportArgs()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(args, " "); got != "-t RDMA -u 8192 -i 131072 -c 8192" {
			t.Fatalf("unexpected default transport arguments: %s", got)
		}
	})

	t.Run("sets bounded SRQ depth", func(t *testing.T) {
		t.Setenv("SPDK_NVMF_MAX_SRQ_DEPTH", "128")
		args, err := spdkNVMfTransportArgs()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(args, " "); got != "-t RDMA -u 8192 -i 131072 -c 8192 -s 128" {
			t.Fatalf("unexpected configured transport arguments: %s", got)
		}
	})

	for _, value := range []string{"0", "many"} {
		t.Run("rejects "+value, func(t *testing.T) {
			t.Setenv("SPDK_NVMF_MAX_SRQ_DEPTH", value)
			if _, err := spdkNVMfTransportArgs(); err == nil {
				t.Fatalf("invalid SRQ depth %q was accepted", value)
			}
		})
	}
}

func TestCallSPDKRPCParsesJSONAndNakedStrings(t *testing.T) {
	fakeBin := t.TempDir()
	rpc := writeTestExecutable(t, fakeBin, "rpc.py", `
case "$1" in
  list) printf '[{"name":"one"}]\n' ;;
  create) printf '550e8400-e29b-41d4-a716-446655440000\n' ;;
  *) printf 'unsupported\n' >&2; exit 7 ;;
esac`)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	var list []struct {
		Name string `json:"name"`
	}
	if err := CallSPDKRPC("list", &list); err != nil || len(list) != 1 || list[0].Name != "one" {
		t.Fatalf("JSON response was not parsed: list=%#v err=%v", list, err)
	}
	var uuid string
	if err := CallSPDKRPC("create", &uuid); err != nil || uuid != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("naked string response was not parsed: uuid=%q err=%v", uuid, err)
	}
	if err := CallSPDKRPC("failure", nil); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("RPC failure did not include stderr: %v", err)
	}
}

func TestCallSPDKRPCContextTerminatesHungCommand(t *testing.T) {
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", `sleep 10`)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := CallSPDKRPCContext(ctx, "hung", nil)
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("hung RPC error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("hung RPC took %s to terminate", elapsed)
	}
}

const (
	f28Bdev     = `{"name":"lvol-uuid","uuid":"lvol-uuid","aliases":["lvs_base/volume"],"block_size":4096,"num_blocks":16,"driver_specific":{"lvol":{"base_bdev":"base","lvol_store_uuid":"store-id"}}}`
	f28NS       = `{"nsid":1,"bdev_name":"lvol-uuid"}`
	f28Listener = `{"trtype":"RDMA","traddr":"192.0.2.10","trsvcid":"4420"}`
)

func f28Subsystem(namespaces, listeners string) string {
	return fmt.Sprintf(`[{"nqn":%q,"allow_any_host":false,"hosts":[],"namespaces":[%s],"listen_addresses":[%s]}]`, volumeidentity.NQN("volume"), namespaces, listeners)
}

func f28Target(t *testing.T) (*SPDKBackend, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	t.Setenv("LOG", log)
	t.Setenv("STATE", filepath.Join(dir, "state"))
	t.Setenv("BDEVS", "["+f28Bdev+"]")
	t.Setenv("SUBS", f28Subsystem(f28NS, f28Listener))
	t.Setenv("NO_LISTENER", f28Subsystem(f28NS, ""))
	t.Setenv("HEALTHY", f28Subsystem(f28NS, f28Listener))
	oldRPC, oldInspect := spdkRPCExecutable, inspectSPDKProcess
	t.Cleanup(func() { spdkRPCExecutable, inspectSPDKProcess = oldRPC, oldInspect })
	inspectSPDKProcess = func() (spdkProcessState, error) { return spdkProcessState{running: true, coreMask: "0x1"}, nil }
	spdkRPCExecutable = writeTestExecutable(t, dir, "rpc.py", `
case "$1" in
  rpc_get_methods) echo '[]'; exit ;;
  nvmf_get_transports) echo '[{"trtype":"RDMA"}]'; exit ;;
  nvmf_get_subsystems)
    if [ -f "$STATE" ]; then cat "$STATE"; else echo "$SUBS"; fi
    exit ;;
  bdev_get_bdevs)
    [ "$#" = 1 ] || exit 8
    if [ "$BDEVS" = timeout ]; then exec sleep 10; fi
    if [ "$BDEVS" = fail ]; then exit 9; fi
    echo "$BDEVS"; exit ;;
esac
echo "$*" >> "$LOG"
case "$1" in
  nvmf_create_subsystem) ;;
  nvmf_subsystem_add_ns)
    echo "$NO_LISTENER" > "$STATE"
    if [ "${LOSE_RESPONSE:-}" = yes ]; then exit 9; fi ;;
  nvmf_subsystem_add_listener|nvmf_subsystem_remove_host) echo "$HEALTHY" > "$STATE" ;;
  nvmf_subsystem_allow_any_host) ;;
  nvmf_subsystem_add_host) echo "$AUTHORIZED" > "$STATE" ;;
  *) exit 8 ;;
esac
echo true`)
	id := VolumeIdentity{BackendVolumeID: "lvs_base/volume", VolumeName: "volume", VolumeUUID: "lvol-uuid", BaseBdev: "base", VolumeStoreName: "lvs_base", VolumeStoreUUID: "store-id", CapacityBytes: 65536}
	return (&SPDKBackend{}).ForAllocation(id, "192.0.2.10", 4420, ""), log
}

func TestF28SPDKExport(t *testing.T) {
	healthy := f28Subsystem(f28NS, f28Listener)
	second := strings.Replace(f28NS, "1", "2", 1)
	for _, tc := range []struct {
		name, sub, bdev string
		observation     bool
	}{
		{"missing NSID", f28Subsystem(`{"bdev_name":"lvol-uuid"}`, f28Listener), "", false},
		{"zero NSID", f28Subsystem(strings.Replace(f28NS, "1", "0", 1), f28Listener), "", false},
		{"NSID 2", f28Subsystem(second, f28Listener), "", false},
		{"wrong first", f28Subsystem(`{"nsid":1,"bdev_name":"other"},`+second, f28Listener), "", false},
		{"extra namespace", f28Subsystem(f28NS+","+second, f28Listener), "", false},
		{"conflicting name", strings.Replace(healthy, `"nsid"`, `"name":"other","nsid"`, 1), "", false},
		{"wrong address", strings.Replace(healthy, "192.0.2.10", "192.0.2.11", 1), "", false},
		{"wrong service", strings.Replace(healthy, "4420", "4421", 1), "", false},
		{"extra listener", f28Subsystem(f28NS, f28Listener+","+f28Listener), "", false},
		{"open access", strings.Replace(healthy, "false", "true", 1), "", false},
		{"unexpected host", strings.Replace(healthy, `"hosts":[]`, `"hosts":[{"nqn":"other"}]`, 1), "", false},
		{"duplicate NQN", healthy[:len(healthy)-1] + "," + healthy[1:], "", true},
		{"missing ACL", strings.Replace(healthy, `"hosts":[],`, "", 1), "", true},
		{"malformed", "{", "", true},
		{"incomplete inventory", "[]", "[null," + f28Bdev + "]", true},
		{"duplicate alias", healthy, "[" + f28Bdev + "," + strings.ReplaceAll(f28Bdev, "lvol-uuid", "other") + "]", false},
		{"wrong uuid", healthy, "[" + strings.Replace(f28Bdev, `"uuid":"lvol-uuid"`, `"uuid":"other"`, 1) + "]", false},
		{"wrong store", healthy, "[" + strings.Replace(f28Bdev, "store-id", "other", 1) + "]", false},
		{"absent target wrong allocation", "[]", "[]", false},
		{"RPC failure", healthy, "fail", true},
		{"timeout", healthy, "timeout", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, log := f28Target(t)
			t.Setenv("SUBS", tc.sub)
			if tc.bdev != "" {
				t.Setenv("BDEVS", tc.bdev)
			}
			ctx := t.Context()
			if tc.bdev == "timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 150*time.Millisecond)
				defer cancel()
			}
			_, err := target.ExportVolume(ctx, "volume", target.id.BackendVolumeID, target.portalIP, 4420, nil)
			if err == nil || IsExportObservationError(err) != tc.observation {
				t.Fatalf("unexpected export result: %v", err)
			}
			if tc.bdev == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline, got %v", err)
			}
			t.Setenv("BDEVS", "["+f28Bdev+"]")
			t.Setenv("SUBS", healthy)
			if _, err := target.ExportVolume(t.Context(), "volume", target.id.BackendVolumeID, target.portalIP, 4420, nil); err != nil {
				t.Fatalf("healthy retry: %v", err)
			}
			if calls, err := os.ReadFile(log); !os.IsNotExist(err) {
				t.Fatalf("unexpected mutations: %s (%v)", calls, err)
			}
		})
	}
}

func TestF28SPDKReconstruction(t *testing.T) {
	nqn := volumeidentity.NQN("volume")
	for _, tc := range []struct {
		name, initial string
		badReadback   bool
	}{
		{"absent", "[]", false}, {"missing listener", f28Subsystem(f28NS, ""), false}, {"incorrect postflight", "[]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, log := f28Target(t)
			t.Setenv("SUBS", tc.initial)
			if tc.badReadback {
				t.Setenv("HEALTHY", f28Subsystem(f28NS+","+f28NS, f28Listener))
			}
			if err := target.CheckExport(t.Context(), nqn, target.id.BackendVolumeID, target.portalIP, 4420, nil); err == nil {
				t.Fatal("incomplete export accepted")
			}
			got, err := target.ExportVolume(t.Context(), "volume", target.id.BackendVolumeID, target.portalIP, 4420, nil)
			if (err != nil) != tc.badReadback || (err == nil && got != nqn) {
				t.Fatalf("unexpected result %q: %v", got, err)
			}
			want := []string{"nvmf_create_subsystem " + nqn + " -s distort", "nvmf_subsystem_add_ns " + nqn + " lvol-uuid -n 1", "nvmf_subsystem_add_listener " + nqn + " -t RDMA -a 192.0.2.10 -s 4420"}
			if tc.initial != "[]" {
				want = want[2:]
			}
			calls, err := os.ReadFile(log)
			if err != nil || !slices.Equal(strings.Split(strings.TrimSpace(string(calls)), "\n"), want) {
				t.Fatalf("unexpected calls %s: %v", calls, err)
			}
		})
	}
}

func TestF28SPDKLostNamespaceResponse(t *testing.T) {
	target, log := f28Target(t)
	t.Setenv("SUBS", "[]")
	t.Setenv("LOSE_RESPONSE", "yes")
	export := func() error {
		_, err := target.ExportVolume(t.Context(), "volume", target.id.BackendVolumeID, target.portalIP, 4420, nil)
		return err
	}
	if err := export(); err == nil {
		t.Fatal("lost response reported success")
	}
	if err := export(); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	methods := make([]string, 0, 3)
	for line := range strings.Lines(string(calls)) {
		methods = append(methods, strings.Fields(line)[0])
	}
	if !slices.Equal(methods, []string{"nvmf_create_subsystem", "nvmf_subsystem_add_ns", "nvmf_subsystem_add_listener"}) {
		t.Fatalf("unsafe partial creation retry: %s", calls)
	}
}

func TestF28SPDKRefusesAccessOnNamespaceChange(t *testing.T) {
	target, log := f28Target(t)
	nqn := volumeidentity.NQN("volume")
	if err := target.CheckExport(t.Context(), nqn, target.id.BackendVolumeID, target.portalIP, 4420, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBS", f28Subsystem(f28NS+","+f28NS, f28Listener))
	if err := target.ReconcileHostAccess(t.Context(), nqn, "new"); err == nil {
		t.Fatal("accepted changed namespace")
	}
	if calls, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("mutated changed export: %s (%v)", calls, err)
	}
}

func TestF28SPDKHostAccess(t *testing.T) {
	nqn := volumeidentity.NQN("volume")
	target, log := f28Target(t)
	withHost := func(host string) string {
		return strings.Replace(f28Subsystem(f28NS, f28Listener), `"hosts":[]`, `"hosts":[{"nqn":"`+host+`"}]`, 1)
	}
	t.Setenv("SUBS", strings.Replace(withHost("old"), "false", "true", 1))
	t.Setenv("AUTHORIZED", withHost("new"))
	for range 2 {
		if err := target.ReconcileHostAccess(t.Context(), nqn, "new"); err != nil {
			t.Fatal(err)
		}
	}
	calls, err := os.ReadFile(log)
	want := []string{"nvmf_subsystem_allow_any_host " + nqn + " -d", "nvmf_subsystem_remove_host " + nqn + " old", "nvmf_subsystem_add_host " + nqn + " new"}
	if err != nil || !slices.Equal(strings.Split(strings.TrimSpace(string(calls)), "\n"), want) {
		t.Fatalf("unsafe transition %s: %v", calls, err)
	}
	bound := target.ForAllocation(target.id, target.portalIP, 4420, "new")
	if err := bound.CheckExport(t.Context(), nqn, target.id.BackendVolumeID, target.portalIP, 4420, nil); err != nil {
		t.Fatal(err)
	}
	if err := target.CheckExport(t.Context(), nqn, target.id.BackendVolumeID, target.portalIP, 4420, nil); !errors.Is(err, ErrHostPolicy) {
		t.Fatalf("unexpected host policy: %v", err)
	}
	t.Setenv("AUTHORIZED", withHost("other"))
	if err := target.ReconcileHostAccess(t.Context(), nqn, "replacement"); err == nil {
		t.Fatal("accepted wrong host after grant")
	}
}

func TestKernelSetupDeviceRequiresVerifiedBinding(t *testing.T) {
	b := &KernelBackend{}
	fail := func() error { return syscall.EIO }
	if err := b.SetupDevice(t.Context(), DeviceBinding{Recheck: fail}, nil); !errors.Is(err, syscall.EIO) {
		t.Fatalf("inspection failure ignored: %v", err)
	}
	if err := b.SetupDevice(t.Context(), DeviceBinding{Userspace: true, Recheck: func() error { return nil }}, nil); err == nil {
		t.Fatal("userspace controller accepted for kernel setup")
	}
}

func TestSPDKLvolPersistsAndDeletesExactCreatedIdentity(t *testing.T) {
	state := filepath.Join(t.TempDir(), "lvol-exists")
	deleted := filepath.Join(t.TempDir(), "deleted-uuid")
	rpcBody := fmt.Sprintf(`
case "$1" in
  bdev_wait_for_examine) exit 0 ;;
  bdev_lvol_get_lvstores) printf '[{"uuid":"store-uuid","name":"lvs_base-n1","base_bdev":"base-n1"}]\n' ;;
  bdev_get_bdevs)
    if [ -f %q ]; then
      printf '[{"name":"base-n1","claimed":true},{"name":"lvol-uuid","uuid":"lvol-uuid","claimed":%%s,"aliases":["lvs_base-n1/volume-id"],"block_size":4096,"num_blocks":16384,"driver_specific":{"lvol":{"lvol_store_uuid":"store-uuid"}}}]\n' "${F26_CLAIMED:-false}"
    else
      printf '[{"name":"base-n1","claimed":true}]\n'
    fi ;;
  bdev_lvol_create) touch %q; printf 'lvol-uuid\n' ;;
  bdev_lvol_delete) printf '%%s' "$2" > %q; rm -f %q; printf 'true\n' ;;
  *) printf 'unexpected method %%s\n' "$1" >&2; exit 8 ;;
esac`, state, state, deleted, state)
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", rpcBody)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	manager := &SPDKLvolManager{}
	identity, err := manager.CreateVolume(context.Background(), "base-n1", "base-n1", "volume-id", 64*1024*1024)
	if err != nil {
		t.Fatalf("CreateVolume returned error: %v", err)
	}
	want := (VolumeIdentity{
		BackendVolumeID: "lvs_base-n1/volume-id",
		CapacityBytes:   64 * 1024 * 1024,
		BaseBdev:        "base-n1",
		VolumeStoreName: "lvs_base-n1",
		VolumeStoreUUID: "store-uuid",
		VolumeName:      "volume-id",
		VolumeUUID:      "lvol-uuid",
	})
	if identity != want {
		t.Fatalf("created identity = %#v, want %#v", identity, want)
	}
	for _, claimed := range []string{"true", "null"} {
		t.Setenv("F26_CLAIMED", claimed)
		if err := manager.DeleteVolume(t.Context(), "base-n1", "base-n1", "volume-id", identity); err == nil {
			t.Fatal("allowed deletion before initialization released its claim")
		}
		if _, err := os.Stat(deleted); !os.IsNotExist(err) {
			t.Fatal("issued delete during initialization")
		}
	}
	t.Setenv("F26_CLAIMED", "false")
	if err := manager.DeleteVolume(context.Background(), "wrong-guessed-controller", "wrong-guessed-controller", "volume-id", identity); err != nil {
		t.Fatalf("DeleteVolume returned error: %v", err)
	}
	deletedUUID, err := os.ReadFile(deleted)
	if err != nil {
		t.Fatal(err)
	}
	if string(deletedUUID) != "lvol-uuid" {
		t.Fatalf("deleted bdev = %q, want exact lvol UUID", deletedUUID)
	}
	if err := manager.DeleteVolume(context.Background(), "wrong-guessed-controller", "wrong-guessed-controller", "volume-id", identity); err != nil {
		t.Fatalf("idempotent DeleteVolume returned error: %v", err)
	}
}

func TestSPDKLvolLegacyIdentityRecoversExactBdevAfterPartialDelete(t *testing.T) {
	state := filepath.Join(t.TempDir(), "lvol-exists")
	if err := os.WriteFile(state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rpcBody := fmt.Sprintf(`
case "$1" in
  bdev_lvol_get_lvstores) printf '[{"uuid":"store-uuid","name":"actual-store","base_bdev":"actual-controller-n1"}]\n' ;;
  bdev_get_bdevs)
    if [ -f %q ]; then
      printf '[{"name":"legacy-uuid","aliases":["actual-store/legacy-volume"]},{"name":"other-uuid","aliases":["other-store/legacy-volume"]}]\n'
    else
      printf '[{"name":"other-uuid","aliases":["other-store/legacy-volume"]}]\n'
    fi ;;
  bdev_lvol_delete) rm -f %q; printf 'response lost\n' >&2; exit 9 ;;
  *) printf 'unexpected method %%s\n' "$1" >&2; exit 8 ;;
esac`, state, state)
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", rpcBody)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	legacy := VolumeIdentity{BackendVolumeID: "actual-store/legacy-volume"}
	if err := (&SPDKLvolManager{}).DeleteVolume(context.Background(), "guessed-controller", "guessed-controller", "legacy-volume", legacy); err != nil {
		t.Fatalf("legacy cleanup did not verify partial deletion success: %v", err)
	}
}

func TestSPDKLvolRefusesAliasReusedByDifferentUUID(t *testing.T) {
	rpcBody := `
case "$1" in
  bdev_lvol_get_lvstores) printf '[{"uuid":"store-uuid","name":"store","base_bdev":"base-n1"}]\n' ;;
  bdev_get_bdevs) printf '[{"name":"replacement-uuid","aliases":["store/volume-id"]}]\n' ;;
  bdev_lvol_delete) printf 'unsafe delete called\n' >&2; exit 99 ;;
  *) printf 'unexpected method %s\n' "$1" >&2; exit 8 ;;
esac`
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", rpcBody)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	identity := VolumeIdentity{
		BackendVolumeID: "store/volume-id",
		VolumeStoreName: "store",
		VolumeStoreUUID: "store-uuid",
		VolumeName:      "volume-id",
		VolumeUUID:      "deleted-original-uuid",
	}
	err := (&SPDKLvolManager{}).DeleteVolume(context.Background(), "base-n1", "base-n1", "volume-id", identity)
	if err == nil || !strings.Contains(err.Error(), "only some persisted SPDK identifiers resolve") {
		t.Fatalf("reused alias was not rejected safely: %v", err)
	}
}

func TestSPDKLvolRetryRequiresExactBackendCapacity(t *testing.T) {
	rpcBody := `
case "$1" in
  bdev_lvol_get_lvstores) printf '[{"uuid":"store-uuid","name":"store","base_bdev":"base-n1"}]\n' ;;
  bdev_get_bdevs) printf '[{"name":"lvol-uuid","uuid":"lvol-uuid","aliases":["store/volume-id"],"block_size":4096,"num_blocks":16384,"driver_specific":{"lvol":{"lvol_store_uuid":"store-uuid"}}}]\n' ;;
  bdev_lvol_create) printf 'unsafe create called\n' >&2; exit 99 ;;
  *) printf 'unexpected method %s\n' "$1" >&2; exit 8 ;;
esac`
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", rpcBody)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	manager := &SPDKLvolManager{}
	identity, err := manager.CreateVolume(context.Background(), "base-n1", "base-n1", "volume-id", 64*1024*1024)
	if err != nil || identity.CapacityBytes != 64*1024*1024 {
		t.Fatalf("exact retry returned identity=%#v err=%v", identity, err)
	}
	if _, err := manager.CreateVolume(context.Background(), "base-n1", "base-n1", "volume-id", 128*1024*1024); err == nil || !strings.Contains(err.Error(), "has capacity") {
		t.Fatalf("mismatched retry error = %v, want exact-capacity rejection", err)
	}
}

func TestSPDKLvolOperationsHonorCanceledContext(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "rpc-calls")
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", `printf '%s\n' "$*" >> "$RPC_LOG"; printf '[]\n'`)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Setenv("RPC_LOG", logPath)
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	manager := &SPDKLvolManager{}

	tests := []struct {
		name string
		run  func() error
	}{
		{name: "setup", run: func() error { return manager.SetupStorage(ctx, "base-n1", "base-n1") }},
		{name: "create", run: func() error {
			_, err := manager.CreateVolume(ctx, "base-n1", "base-n1", "volume-id", 64*1024*1024)
			return err
		}},
		{name: "delete", run: func() error {
			return manager.DeleteVolume(ctx, "base-n1", "base-n1", "volume-id", VolumeIdentity{BackendVolumeID: "store/volume-id"})
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.run(); !errors.Is(err, context.Canceled) {
				t.Fatalf("operation error = %v, want context.Canceled", err)
			}
		})
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("canceled operations executed SPDK RPC; stat error=%v", err)
	}
}

func TestSPDKUnexportVerifiesSubsystemAbsentAfterLostDeleteResponse(t *testing.T) {
	state := filepath.Join(t.TempDir(), "subsystem-exists")
	if err := os.WriteFile(state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rpcBody := fmt.Sprintf(`
case "$1" in
  nvmf_get_subsystems)
    if [ -f %q ]; then
      printf '[{"nqn":"nqn.test:volume"}]\n'
    else
      printf '[]\n'
    fi ;;
  nvmf_delete_subsystem) rm -f %q; printf 'response lost\n' >&2; exit 9 ;;
  *) printf 'unexpected method %%s\n' "$1" >&2; exit 8 ;;
esac`, state, state)
	rpc := writeTestExecutable(t, t.TempDir(), "rpc.py", rpcBody)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	backend := &SPDKBackend{}
	if err := backend.UnexportVolume(context.Background(), "nqn.test:volume"); err != nil {
		t.Fatalf("UnexportVolume did not accept verified partial success: %v", err)
	}
	if err := backend.UnexportVolume(context.Background(), "nqn.test:volume"); err != nil {
		t.Fatalf("idempotent UnexportVolume returned error: %v", err)
	}
}

func TestSPDKLvolRoundsCapacityUp(t *testing.T) {
	fakeBin := t.TempDir()
	capture := filepath.Join(t.TempDir(), "lvol-create-arguments")
	rpcBody := fmt.Sprintf(`
case "$1" in
  bdev_lvol_get_lvstores) printf '[{"uuid":"store-uuid","name":"lvs_device","base_bdev":"device"}]\n' ;;
  bdev_get_bdevs)
    if [ -f %q ]; then
      printf '[{"name":"uuid-1","uuid":"uuid-1","aliases":["lvs_device/volume"],"block_size":4096,"num_blocks":1024,"driver_specific":{"lvol":{"lvol_store_uuid":"store-uuid"}}}]\n'
    else
      printf '[]\n'
    fi ;;
  bdev_lvol_create) printf '%%s\n' "$@" > %q; printf 'uuid-1\n' ;;
  *) printf 'unexpected method %%s\n' "$1" >&2; exit 8 ;;
esac`, capture, capture)
	rpc := writeTestExecutable(t, fakeBin, "rpc.py", rpcBody)
	oldExecutable := spdkRPCExecutable
	spdkRPCExecutable = rpc
	t.Cleanup(func() { spdkRPCExecutable = oldExecutable })

	identity, err := (&SPDKLvolManager{}).CreateVolume(context.Background(), "device", "device", "volume", 1024*1024+1)
	if err != nil {
		t.Fatalf("CreateVolume returned error: %v", err)
	}
	arguments, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(arguments))
	if len(lines) == 0 || lines[len(lines)-1] != "4" {
		t.Fatalf("SPDK lvol size was not rounded upward to 4 MiB:\n%s", arguments)
	}
	if identity.CapacityBytes != capacity.AllocationUnitBytes {
		t.Fatalf("allocated capacity = %d, want %d", identity.CapacityBytes, capacity.AllocationUnitBytes)
	}
}

func TestF29SPDKDriverBoundary(t *testing.T) {
	dir := t.TempDir()
	trace := filepath.Join(dir, "calls")
	t.Setenv("TRACE", trace)
	t.Setenv("FORCE", "1")
	oldSetup, oldRPC, oldInspect := spdkSetupExecutable, spdkRPCExecutable, inspectSPDKProcess
	t.Cleanup(func() {
		spdkSetupExecutable, spdkRPCExecutable, inspectSPDKProcess = oldSetup, oldRPC, oldInspect
	})
	inspectSPDKProcess = func() (spdkProcessState, error) {
		return spdkProcessState{running: true, coreMask: "0x1"}, nil
	}
	spdkSetupExecutable = writeTestExecutable(t, dir, "setup.sh", `
echo "setup $PCI_ALLOWED ${FORCE:-off} $#" >> "$TRACE"
exit "${SETUP_RC:-0}"`)
	spdkRPCExecutable = writeTestExecutable(t, dir, "rpc.py", `
case "$1" in
  rpc_get_methods) echo '[]' ;;
  bdev_nvme_get_controllers) echo '[]' ;;
  bdev_nvme_attach_controller) echo "attach" >> "$TRACE"; exit "${ATTACH_RC:-0}" ;;
  *) exit 2 ;;
esac`)
	for _, tc := range []struct {
		name, trace string
		userspace   bool
		want        error
	}{
		{"stale", "", false, syscall.EIO},
		{"bind failed", "setup 0000:01:00.0 off 0\n", false, ErrBindingUncertain},
		{"attach failed", "setup 0000:01:00.0 off 0\nattach\n", false, ErrBindingUncertain},
		{"valid", "setup 0000:01:00.0 off 0\nattach\n", false, nil},
		{"reattach", "attach\n", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(trace, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name == "bind failed" {
				t.Setenv("SETUP_RC", "1")
			}
			if tc.name == "attach failed" {
				t.Setenv("ATTACH_RC", "1")
			}
			binding := DeviceBinding{Name: "disk", PCIAddress: "0000:01:00.0", Userspace: tc.userspace, Recheck: func() error {
				if tc.name == "stale" {
					return syscall.EIO
				}
				return nil
			}}
			err := (&SPDKBackend{}).SetupDevice(t.Context(), binding, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if calls, err := os.ReadFile(trace); err != nil || string(calls) != tc.trace {
				t.Fatalf("unexpected setup or RPC calls %q (%v), want %q", calls, err, tc.trace)
			}
		})
	}
}
