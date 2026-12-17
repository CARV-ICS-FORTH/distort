package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	storagev1alpha1 "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
)

const (
	testPCI    = "0000:01:00.0"
	testDisk   = "nvme0n1"
	testSerial = "EXACT-1"
	testMount  = "1 0 0:1 / / rw - tmpfs tmpfs rw\n"
)

func testControllerProbe(t *testing.T, serial string) *controllerProbe {
	t.Helper()
	t.Setenv("NVME_ALLOWED_DEVICES", "")
	t.Setenv("NVME_EXCLUDE_DEVICES", "")
	t.Setenv(unsafeMountInspectionEnv, "false")
	root := t.TempDir()
	h := hostUsage{proc: root + "/proc", controllers: root + "/nvme", block: root + "/block", subsystems: root + "/targets"}
	h.devNumber = func(path string) (string, error) {
		return readAttribute(filepath.Join(h.block, filepath.Base(path), "dev"))
	}
	writeDiscoveryFile(t, h.proc+"/1/mountinfo", testMount)
	writeDiscoveryFile(t, h.proc+"/self/mountinfo", testMount)
	writeDiscoveryFile(t, h.proc+"/swaps", "Filename Type Size Used Priority\n")
	writeDiscoveryFile(t, h.controllers+"/nvme0/serial", serial)
	for i, name := range map[int]string{0: testDisk, 2: "nvme0n2"} {
		dir := filepath.Join(h.block, name)
		writeDiscoveryFile(t, dir+"/dev", fmt.Sprintf("259:%d", i))
		if err := os.Mkdir(dir+"/holders", 0755); err != nil {
			t.Fatal(err)
		}
		writeDiscoveryFile(t, dir+"/nsid", strings.TrimPrefix(name, "nvme0n"))
		if err := os.Symlink(h.controllers+"/nvme0", dir+"/device"); err != nil {
			t.Fatal(err)
		}
	}
	return &controllerProbe{usage: h, driver: func(string) (string, error) { return "nvme", nil }, scan: func(discoveryPolicy) ([]HardwareNVMe, error) {
		return []HardwareNVMe{{Name: "nvme0", PCIAddress: testPCI, SerialNumber: serial, TotalBytes: 1 << 30}}, nil
	}}
}

func addChild(t *testing.T, h hostUsage) {
	t.Helper()
	root := filepath.Join(h.block, "nvme0n1p1")
	writeDiscoveryFile(t, root+"/dev", "259:1")
	writeDiscoveryFile(t, root+"/uevent", "PARTNAME=test-volume")
	if err := os.Mkdir(root+"/holders", 0755); err != nil {
		t.Fatal(err)
	}
}

func TestF42ControllerUsage(t *testing.T) {
	for _, test := range []struct{ name, path, value, want string }{
		{"host mount", "proc/1/mountinfo", "1 0 259:0 / /host rw - ext4 /dev/alias rw", "mounted"},
		{"anonymous mount", "proc/1/mountinfo", "1 0 0:44 / /host rw - btrfs /dev/nvme0n1 rw", "mounted"},
		{"child mount", "proc/1/mountinfo", "1 0 259:1 / /data rw - ext4 /dev/alias rw", "mounted"},
		{"secondary namespace", "proc/self/mountinfo", "1 0 259:2 / /other rw - ext4 /dev/alias rw", "mounted"},
		{"swap", "proc/swaps", "Filename Type Size Used Priority\n/dev/nvme0n1p1 partition 1024 0 -2", "active swap"},
		{"holder", "block/nvme0n2/holders/dm-0", "1", "holder"},
		{"missing mountinfo", "proc/1/mountinfo", "", "empty"},
		{"malformed swap", "proc/swaps", "unknown", "invalid swaps"},
		{"wrong primary NSID", "block/nvme0n1/nsid", "2", "NSID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := testControllerProbe(t, testSerial).usage
			if err := h.check("nvme0", nil); err != nil {
				t.Fatal(err)
			}
			if test.name == "child mount" || test.name == "swap" {
				addChild(t, h)
			}
			writeDiscoveryFile(t, filepath.Join(filepath.Dir(h.proc), test.path), test.value)
			if err := h.check("nvme0", nil); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q got %v", test.want, err)
			}
		})
	}
}

func TestF42OnlyRecordedKernelExportsArePermitted(t *testing.T) {
	h := testControllerProbe(t, testSerial).usage
	addChild(t, h)
	if err := h.check("nvme0", nil); err == nil || !strings.Contains(err.Error(), "unrecognized partition") {
		t.Fatalf("unowned partition: %v", err)
	}
	dir := h.subsystems + "/nqn.example/namespaces/1"
	writeDiscoveryFile(t, dir+"/enable", "1")
	writeDiscoveryFile(t, dir+"/device_path", "/dev/nvme0n1p1")
	if err := h.check("nvme0", nil); err == nil {
		t.Fatal("unowned export accepted")
	}
	if err := h.check("nvme0", &controllerOwners{exports: map[string]string{"/dev/nvme0n1p1": "nqn.example"}, labels: map[string]bool{"test-volume": true}}); err != nil {
		t.Fatal(err)
	}
}

func guardFixture(t *testing.T) (*PartitionManager, *storagev1alpha1.NVMePartition, *countingBackend, *countingVolumeManager) {
	t.Helper()
	backend := &countingBackend{}
	manager := &countingVolumeManager{}
	plugins.RegisterTargetBackend(backend)
	plugins.RegisterVolumeManager(manager)
	claim := &storagev1alpha1.NVMeDeviceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid"},
		Spec:       storagev1alpha1.NVMeDeviceClaimSpec{SerialNumber: testSerial},
		Status:     storagev1alpha1.NVMeDeviceClaimStatus{Active: true, MatchedDevice: "disk", NodeName: "node-a"},
	}
	ref := &storagev1alpha1.NVMeDeviceClaimReference{Namespace: claim.Namespace, Name: claim.Name, UID: claim.UID}
	device := &storagev1alpha1.NVMeDevice{
		ObjectMeta: metav1.ObjectMeta{Name: "disk", UID: "disk-uid"},
		Spec:       storagev1alpha1.NVMeDeviceSpec{NodeName: "node-a", PCIAddress: testPCI, SerialNumber: testSerial, TotalCapacity: resource.MustParse("1Gi")},
		Status:     storagev1alpha1.NVMeDeviceStatus{State: storagev1alpha1.NVMeDeviceStateClaimed, ClaimRef: ref},
	}
	part := &storagev1alpha1.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "guard", Namespace: "default", Generation: 1},
		Spec:       storagev1alpha1.NVMePartitionSpec{NodeName: "node-a", ParentDeviceSerialNumber: testSerial, ClaimRef: ref, Size: resource.MustParse("100Mi"), VolumeManager: manager.Name(), TargetBackend: backend.Name()},
	}
	authorizeTestPlacement(part)
	return &PartitionManager{Client: newPartitionManagerClient(t, claim, device, part), NodeName: "node-a", probe: testControllerProbe(t, testSerial)}, part, backend, manager
}

func TestF29RefuseUnsafeSetup(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		after        bool
	}{
		{"wrong slot", "mismatched", false}, {"wrong serial", "mismatched", false}, {"duplicate", "ambiguous", false},
		{"missing inventory", "incomplete", false}, {"excluded", "excluded", false}, {"missing NSID", "NSID", false},
		{"unsafe override", "incomplete", false}, {"changed driver", "binding", false}, {"postflight mismatch", "mismatched", true},
		{"changed backend", "backend changed", false}, {"changed claim", "UID", false}, {"changed generation", "changed", false}, {"new device UID", "identity", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			scan := p.probe.scan
			p.probe.scan = func(policy discoveryPolicy) ([]HardwareNVMe, error) {
				devices, err := scan(policy)
				switch test.name {
				case "wrong slot":
					devices[0].PCIAddress = "0000:02:00.0"
				case "wrong serial":
					devices[0].SerialNumber = "exact-1"
				case "duplicate":
					devices = append(devices, devices[0])
				case "missing inventory":
					return nil, errors.New("scan unavailable")
				case "unsafe override":
					if !policy.unsafeMountInspection {
						return nil, errors.New("lsblk failed")
					}
				case "postflight mismatch":
					if b.setupCalls.Load() > 0 {
						devices[0].PCIAddress = updatedTestPCI
					}
				case "changed backend", "changed claim", "changed generation", "new device UID":
					replaceAuthorization(t, p, part, test.name)
				}
				return devices, err
			}
			switch test.name {
			case "excluded":
				t.Setenv("NVME_EXCLUDE_DEVICES", testPCI)
			case "unsafe override":
				t.Setenv(unsafeMountInspectionEnv, "true")
			case "missing NSID":
				writeDiscoveryFile(t, p.probe.usage.block+"/nvme0n1/nsid", "2")
			case "changed driver":
				p.probe.driver = func(string) (string, error) { return vfioDriver, nil }
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			_, err := p.Reconcile(t.Context(), req)
			var got storagev1alpha1.NVMePartition
			if getErr := p.Get(t.Context(), req.NamespacedName, &got); getErr != nil {
				t.Fatal(getErr)
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, partitionProvisioningCondition)
			if (cond == nil || !strings.Contains(cond.Message, test.reason)) && (err == nil || !strings.Contains(err.Error(), test.reason)) {
				t.Fatalf("missing failure %q, got %+v %v", test.reason, cond, err)
			}
			if test.after {
				if b.setupCalls.Load() != 1 || !partitionHasTerminalFailure(&got) {
					t.Fatal("postflight mismatch was not quarantined")
				}
			} else if b.setupCalls.Load() != 0 {
				t.Fatal("setup ran despite failed preflight")
			}
			if m.setupCalls.Load() != 0 || m.createCalls.Load() != 0 || b.exportCalls.Load() != 0 || got.Status.NQN != "" {
				t.Fatal("unsafe storage setup or export")
			}
		})
	}
}

func TestF29VerifiedKernelProvisioning(t *testing.T) {
	p, part, b, m := guardFixture(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	if _, err := p.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	var got storagev1alpha1.NVMePartition
	if err := p.Get(t.Context(), req.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if b.setupCalls.Load() != 1 || m.setupCalls.Load() != 1 || got.Status.State != storagev1alpha1.NVMePartitionStateExported {
		t.Fatalf("valid setup failed: %+v", got.Status)
	}
}

func replaceAuthorization(t *testing.T, p *PartitionManager, part *storagev1alpha1.NVMePartition, change string) {
	t.Helper()
	// Provide stale client state and a changed authoritative API view.
	var claim storagev1alpha1.NVMeDeviceClaim
	var device storagev1alpha1.NVMeDevice
	var current storagev1alpha1.NVMePartition
	for _, obj := range []client.Object{&claim, &device, &current} {
		key := client.ObjectKeyFromObject(part)
		if obj == &claim {
			key.Name = "claim"
		}
		if obj == &device {
			key = client.ObjectKey{Name: "disk"}
		}
		if err := p.Get(t.Context(), key, obj); err != nil {
			t.Fatal(err)
		}
	}
	if change == "changed backend" {
		device.Status.ActiveBackend = "foreign"
	}
	if change == "changed claim" {
		claim.UID = "new-claim"
	}
	if change == "changed generation" {
		current.Generation++
	}
	if change == "new device UID" {
		device.UID = "new-disk"
	}
	p.APIReader = newPartitionManagerClient(t, &claim, &current, &device)
}

func TestF29UncertainTransitionIsQuarantined(t *testing.T) {
	p, part, b, m := guardFixture(t)
	b.setupError = plugins.ErrBindingUncertain
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
	for range 2 {
		if _, err := p.Reconcile(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	if b.setupCalls.Load() != 1 || m.setupCalls.Load() != 0 || m.createCalls.Load() != 0 || b.exportCalls.Load() != 0 {
		t.Fatal("uncertain transition was retried or reached storage")
	}
}

func TestF29SPDKRequiresLivePostflightInventory(t *testing.T) {
	p, part, _, _ := guardFixture(t)
	device, err := p.verifyProvisioningAuthorization(t.Context(), part)
	if err != nil {
		t.Fatal(err)
	}
	probe := p.probe
	probe.verified = &sync.Map{}
	link := probe.usage.block + "/nvme0n1/device"
	probe.driverLink = func(string) (os.FileInfo, error) { return os.Lstat(link) }
	probe.driver = func(string) (string, error) { return vfioDriver, nil }
	var inventory []HardwareNVMe
	probe.scan = func(discoveryPolicy) ([]HardwareNVMe, error) { return inventory, nil }
	check := func(post, wantOK bool) {
		t.Helper()
		_, err := probe.inspect(device, part, spdkTargetBackend, nil, post)
		if (err == nil) != wantOK {
			t.Fatalf("post=%v wantOK=%v got %v", post, wantOK, err)
		}
	}
	check(false, false)
	device.Status.ActiveBackend = spdkTargetBackend
	part.Status.BackendVolumeID = "lvs_diskn1/volume"
	part.Status.SPDKBaseBdev = "diskn1"
	check(false, false)
	check(true, false)
	inventory = []HardwareNVMe{{SPDK: true, Name: "diskn1", PCIAddress: testPCI, SerialNumber: testSerial, TotalBytes: 1 << 30}}
	check(true, true)
	verified := inventory
	inventory = nil
	check(false, true)
	check(true, false)
	link = probe.usage.block + "/nvme0n2/device"
	check(false, false)
	inventory = verified
	inventory[0].Name = "foreignn1"
	check(true, false)
	inventory[0].Name = "diskn1"
	inventory[0].SerialNumber = "wrong"
	check(true, false)
}

func TestF42SPDKNamespaceUsers(t *testing.T) {
	store := "lvs_diskn1"
	lookup := func(context.Context, string) (string, error) { return store, nil }
	primary := spdkNamespaceBdev("diskn1", 1, testNamespaceBlocks)
	secondary := spdkNamespaceBdev("diskn2", 2, testNamespaceBlocks)
	if err := inspectSPDKUsers(t.Context(), []SpdkBdev{primary}, testPCI, lookup); err == nil {
		t.Fatal("missing claim state accepted")
	}
	claimed := true
	primary.Claimed = &claimed
	if err := inspectSPDKUsers(t.Context(), []SpdkBdev{primary}, testPCI, lookup); err != nil {
		t.Fatal(err)
	}
	secondary.Claimed = &claimed
	if err := inspectSPDKUsers(t.Context(), []SpdkBdev{primary, secondary}, testPCI, lookup); err == nil {
		t.Fatal("busy secondary accepted")
	}
	store = "foreign"
	if err := inspectSPDKUsers(t.Context(), []SpdkBdev{primary}, testPCI, lookup); err == nil {
		t.Fatal("foreign store accepted")
	}
}

func TestF29StopsAtEachStorageBoundary(t *testing.T) {
	for _, stage := range []string{"before create", "before export"} {
		t.Run(stage, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			scan := p.probe.scan
			p.probe.scan = func(policy discoveryPolicy) ([]HardwareNVMe, error) {
				if (stage == "before create" && m.setupCalls.Load() != 0) || m.createCalls.Load() != 0 {
					return nil, errors.New("inventory lost during storage setup")
				}
				return scan(policy)
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)}
			if _, err := p.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			var got storagev1alpha1.NVMePartition
			if err := p.Get(t.Context(), req.NamespacedName, &got); err != nil {
				t.Fatal(err)
			}
			if !controllerQuarantined(&got) || m.setupCalls.Load() != 1 || (m.createCalls.Load() == 1) != (stage == "before export") || b.exportCalls.Load() != 0 {
				t.Fatalf("failed to protect boundary %s: %+v", stage, got.Status)
			}
		})
	}
}

func TestF34F37VerifyReservationBeforeSetup(t *testing.T) {
	for _, test := range []string{"missing", "replaced", "wrong bytes", "mixed backend", "overcommitted", "lost during preflight"} {
		t.Run(test, func(t *testing.T) {
			p, part, b, m := guardFixture(t)
			ctx := t.Context()
			breakReservation := func() {
				var d storagev1alpha1.NVMeDevice
				if err := p.Get(ctx, client.ObjectKey{Name: "disk"}, &d); err != nil {
					t.Fatal(err)
				}
				entry := d.Status.Reservations[0]
				switch test {
				case "replaced":
					d.Status.Reservations[0].PartitionUID = "other"
				case "wrong bytes":
					d.Status.Reservations[0].Bytes += 4 << 20
				case "mixed backend", "overcommitted":
					entry.PartitionUID = "another"
					if test == "mixed backend" {
						entry.Backend = "spdk"
					} else {
						entry.Bytes = 1 << 30
					}
					d.Status.Reservations = append(d.Status.Reservations, entry)
				default:
					d.Status.Reservations = nil
				}
				if err := p.Status().Update(ctx, &d); err != nil {
					t.Fatal(err)
				}
			}
			if test == "lost during preflight" {
				scan := p.probe.scan
				p.probe.scan = func(policy discoveryPolicy) ([]HardwareNVMe, error) { breakReservation(); return scan(policy) }
			} else {
				breakReservation()
			}
			_, _ = p.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(part)})
			if b.setupCalls.Load() != 0 || b.exportCalls.Load() != 0 || m.createCalls.Load() != 0 {
				t.Fatal("invalid reservation reached the provider")
			}
			if _, err := p.verifyProvisioningAuthorization(ctx, part); err == nil {
				t.Fatal("invalid reservation accepted")
			}
		})
	}
}
