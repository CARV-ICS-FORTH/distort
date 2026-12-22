package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	storage "distort/api/v1alpha1"
	"distort/internal/rdmahealth"
)

func reportedNode(t *testing.T, r *Reporter) *storage.RDMAStorageNode {
	t.Helper()
	var node storage.RDMAStorageNode
	if err := r.Get(t.Context(), client.ObjectKey{Name: r.NodeName}, &node); err != nil {
		t.Fatal(err)
	}
	return &node
}

const (
	createFault  = "create"
	missingFault = "missing"
)

func publicationFault(fault string, key client.ObjectKey, fail func() error) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if k == key && fault == "read" {
				return fail()
			}
			return c.Get(ctx, k, o, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if o.GetName() == key.Name && fault == createFault {
				return fail()
			}
			return c.Create(ctx, o, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, o client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if o.GetName() == key.Name && fault == "spec" {
				return fail()
			}
			return c.Patch(ctx, o, patch, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if o.GetName() == key.Name && (fault == "initialize" || fault == "refresh" || fault == missingFault) {
				return fail()
			}
			return c.SubResource(sub).Patch(ctx, o, patch, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			_, devices := l.(*storage.NVMeDeviceList)
			_, partitions := l.(*storage.NVMePartitionList)
			if (devices && fault == "devices") || (partitions && fault == "partitions") {
				return fail()
			}
			return c.List(ctx, l, opts...)
		},
	}
}

func TestB22InventoryPublication(t *testing.T) {
	for _, fault := range []string{"read", createFault, "initialize", "spec", "refresh", missingFault, "devices", "partitions"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			r := newReporterTestClient(t)
			disk := HardwareNVMe{Name: "nvme1", PCIAddress: testPCI, SerialNumber: testSerial, TotalBytes: 1 << 30}
			key := client.ObjectKey{Name: reporterDeviceName(t, testSerial)}
			create := fault == createFault || fault == "initialize"
			var scan []HardwareNVMe
			if !create {
				scan = []HardwareNVMe{disk}
			}
			r.discoverDevices = func() ([]HardwareNVMe, error) { return scan, nil }
			r.report(ctx)
			p := &PartitionManager{Client: r.Client, NodeName: r.NodeName}
			part := &storage.NVMePartition{}
			if _, err := p.rdmaEndpoint(ctx, part); err != nil {
				t.Fatal(err)
			}
			if !create {
				var d storage.NVMeDevice
				if err := r.Get(ctx, key, &d); err != nil {
					t.Fatal(err)
				}
				d.Status.State = storage.NVMeDeviceStateClaimed
				d.Status.ClaimRef = &storage.NVMeDeviceClaimReference{UID: "owner"}
				d.Status.FreeCapacity.Set(0)
				if err := r.Status().Update(ctx, &d); err != nil {
					t.Fatal(err)
				}
				r.report(ctx)
			}
			disk.Model = "updated"
			scan = []HardwareNVMe{disk}
			if fault == missingFault {
				scan = nil
			}
			base := r.Client.(client.WithWatch)
			hits := 0
			fail := func() error {
				hits++
				return errors.New("injected failure")
			}
			r.Client = interceptor.NewClient(base, publicationFault(fault, key, fail))
			r.report(ctx)
			r.Client = base
			node := reportedNode(t, r)
			conditions := node.Status.Conditions
			aggregate := meta.FindStatusCondition(conditions, storage.NVMeInventoryReadyCondition)
			if hits != 1 || aggregate == nil || aggregate.Status != metav1.ConditionFalse || aggregate.Reason != publicationFailedReason ||
				!strings.Contains(aggregate.Message, "injected failure") || aggregate.ObservedGeneration != node.Generation {
				t.Fatalf("failed %s left invalid inventory status (hits=%d): %+v", fault, hits, aggregate)
			}
			for _, name := range []string{rdmahealth.ReadyCondition, kernelDiscoveryReadyCondition, spdkDiscoveryReadyCondition} {
				if !meta.IsStatusConditionTrue(conditions, name) {
					t.Fatalf("publication changed %s: %+v", name, conditions)
				}
			}
			if _, err := p.rdmaEndpoint(ctx, part); err == nil {
				t.Fatal("agent accepted a partial publication")
			}
			if !create && node.Status.TotalCapacity.Value() != disk.TotalBytes {
				t.Fatal("lost the last complete capacity observation")
			}
			r.report(ctx)
			if err := rdmahealth.ValidateProvider(reportedNode(t, r), r.NodeName, time.Now()); err != nil {
				t.Fatalf("healthy retry did not recover: %v", err)
			}
			var d storage.NVMeDevice
			if err := r.Get(ctx, key, &d); err != nil {
				t.Fatal(err)
			}
			if create {
				if d.Status.State != storage.NVMeDeviceStateAvailable || d.Status.FreeCapacity.Value() != disk.TotalBytes {
					t.Fatalf("unfinished device initialization: %+v", d.Status)
				}
			} else if d.Status.ClaimRef == nil || d.Status.ClaimRef.UID != "owner" || !d.Status.FreeCapacity.IsZero() ||
				(d.Status.State == storage.NVMeDeviceStateUnavailable) != (fault == missingFault) {
				t.Fatalf("lost ownership or changed capacity: %+v", d.Status)
			}
		})
	}
}

func TestB23ProcessInspection(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		healthy      bool
	}{
		{"stopped", "exit 1", true},
		{"inspection failed", "exit 2", false},
		{"executable missing", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if tc.script != "" {
				if err := os.WriteFile(filepath.Join(bin, "pidof"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			r := newReporterTestClient(t)
			r.discoverDevices = func() ([]HardwareNVMe, error) {
				devices, err := discoverSPDKNVMeWithPolicy(t.Context(), discoveryPolicy{})
				if err != nil {
					return devices, &NVMeDiscoveryError{SPDK: err}
				}
				return devices, nil
			}
			r.report(t.Context())
			conditions := reportedNode(t, r).Status.Conditions
			if !meta.IsStatusConditionTrue(conditions, kernelDiscoveryReadyCondition) {
				t.Fatal("kernel scan should remain healthy")
			}
			for _, kind := range []string{storage.NVMeInventoryReadyCondition, spdkDiscoveryReadyCondition} {
				if meta.IsStatusConditionTrue(conditions, kind) != tc.healthy ||
					meta.IsStatusConditionFalse(conditions, kind) == tc.healthy {
					t.Fatalf("unexpected %s after %s: %+v", kind, tc.name, conditions)
				}
			}
		})
	}
}

func TestB22MixedFailures(t *testing.T) {
	r := newReporterTestClient(t)
	node := &storage.RDMAStorageNode{}
	r.setInventoryConditions(node, inventoryReport{
		publicationErr: errors.New("device patch failed"),
		discoveryErr:   &NVMeDiscoveryError{Kernel: errors.New("kernel scan failed " + strings.Repeat("界", 1800))},
	})
	conditions := node.Status.Conditions
	c := meta.FindStatusCondition(conditions, storage.NVMeInventoryReadyCondition)
	if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "device patch failed") ||
		!strings.Contains(c.Message, "kernel scan failed") || !meta.IsStatusConditionFalse(conditions, kernelDiscoveryReadyCondition) ||
		!meta.IsStatusConditionTrue(conditions, spdkDiscoveryReadyCondition) {
		t.Fatalf("wrong combined health: %+v", conditions)
	}
	for _, condition := range conditions {
		if len(condition.Message) > 4096 || !utf8.ValidString(condition.Message) {
			t.Fatalf("invalid message on %s", condition.Type)
		}
	}
}

func TestB22NodeStatusFailure(t *testing.T) {
	ctx := t.Context()
	r := newReporterTestClient(t)
	r.reportNode(ctx, inventoryReport{})
	last := reportedNode(t, r)
	base := r.Client.(client.WithWatch)
	blocked := false
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			blocked = sub == "status" && obj.GetName() == r.NodeName
			return errors.New("node write failed")
		},
	})
	r.reportNode(ctx, inventoryReport{publicationErr: errors.New("device write failed")})
	r.Client = base
	node := reportedNode(t, r)
	expiry := last.Status.LastHeartbeatTime.Add(rdmahealth.FreshnessWindow)
	if !blocked || node.ResourceVersion != last.ResourceVersion ||
		rdmahealth.ValidateProvider(node, r.NodeName, expiry) != nil ||
		rdmahealth.ValidateProvider(node, r.NodeName, expiry.Add(time.Second)) == nil {
		t.Fatal("failed report did not leave the original heartbeat to expire")
	}
	r.reportNode(ctx, inventoryReport{})
	node = reportedNode(t, r)
	if node.ResourceVersion == last.ResourceVersion || rdmahealth.ValidateProvider(node, r.NodeName, time.Now()) != nil {
		t.Fatal("next complete report did not restore fresh status")
	}
}

func TestB22PartitionListRetainsLastCount(t *testing.T) {
	ctx := t.Context()
	r := newReporterTestClient(t)
	part := &storage.NVMePartition{
		ObjectMeta: metav1.ObjectMeta{Name: "reported", Namespace: "default"},
		Spec:       storage.NVMePartitionSpec{NodeName: r.NodeName},
		Status:     storage.NVMePartitionStatus{State: storage.NVMePartitionStateExported},
	}
	if err := r.Create(ctx, part); err != nil {
		t.Fatal(err)
	}
	r.reportNode(ctx, inventoryReport{})
	if err := r.Delete(ctx, part); err != nil {
		t.Fatal(err)
	}
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("partition list failed")
		},
	})
	r.reportNode(ctx, inventoryReport{})
	if reportedNode(t, r).Status.ActiveExports != 1 {
		t.Fatal("failed list replaced the last observed export count")
	}
	r.APIReader = nil
	r.reportNode(ctx, inventoryReport{})
	if reportedNode(t, r).Status.ActiveExports != 0 {
		t.Fatal("successful list did not refresh the export count")
	}
}
