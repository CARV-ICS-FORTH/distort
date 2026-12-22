package agent

import (
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"distort/internal/agent/plugins"
	"distort/internal/volumeidentity"
)

func TestB13KernelPortPeers(t *testing.T) {
	ctx := t.Context()
	p, part, _, _ := guardFixture(t)
	part.Spec.TargetBackend = kernelTargetBackend
	part.Finalizers = []string{partitionFinalizer}
	if err := p.Update(ctx, part); err != nil {
		t.Fatal(err)
	}
	part.Status.ExternalID, part.Status.VolumeID = identitiesForPartition(part)
	part.Status.NQN = volumeidentity.NQN(part.Status.ExternalID)
	part.Status.PortalIP, part.Status.PortalPort = testRDMAIPv4, 4420
	part.Status.AllocationPhase = allocationPublishing
	storeIdentity(&part.Status, plugins.VolumeIdentity{
		BackendVolumeID: "/dev/nvme0n1p1", DiskUUID: "disk", PartitionUUID: "part",
		StartBytes: 1 << 20, EndBytes: (1 << 20) + part.Spec.Size.Value() - 1, CapacityBytes: part.Spec.Size.Value(),
	})
	if err := p.Status().Update(ctx, part); err != nil {
		t.Fatal(err)
	}
	target, err := p.exportBackend(ctx, &plugins.KernelBackend{}, part, testRDMAIPv4, 4420)
	if err != nil {
		t.Fatal(err)
	}
	list := target.(*plugins.KernelBackend).ListPortPeers
	peers, err := list(ctx)
	if err != nil || len(peers) != 1 || peers[part.Status.NQN] != part.Status.BackendVolumeID {
		t.Fatalf("missing authorized peer: %v, %v", peers, err)
	}
	// Reuse the same backend across a same-name replacement. An earlier
	// observation of this node's NQN must not authorize it on a later pass.
	replacement := part.DeepCopy()
	replacement.UID = "replacement"
	authorizeTestPlacement(replacement)
	p.APIReader = newPartitionManagerClient(t, replacement)
	peers, err = list(ctx)
	if err != nil || len(peers) != 0 {
		t.Fatalf("accepted stale NQN after replacement: %v, %v", peers, err)
	}
	p.APIReader = p.Client
	if err := p.Get(ctx, client.ObjectKeyFromObject(part), part); err != nil {
		t.Fatal(err)
	}
	part.Status.PortalIP = "192.0.2.11"
	if err := p.Status().Update(ctx, part); err != nil {
		t.Fatal(err)
	}
	peers, err = list(ctx)
	if err != nil || len(peers) != 0 {
		t.Fatalf("accepted peer at a different endpoint: %v, %v", peers, err)
	}
}
