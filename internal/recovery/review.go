// Package recovery compares frozen inventories without Kubernetes or device access.
package recovery

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	storage "distort/api/v1alpha1"
	"distort/internal/agent/plugins"
	"distort/internal/attachment"
	"distort/internal/capacity"
	"distort/internal/placementauth"
	"distort/internal/rdmahealth"
	"distort/internal/volumeidentity"
)

const quarantine = "quarantine"
const spdkBackend = "spdk"

// The operator supplies independent observations, never synthesized from status.
type Medium struct {
	Node, Serial, PCIAddress string
	Allocation               plugins.VolumeIdentity
	FilesystemUUID, SHA256   string
}

type Snapshot struct {
	Complete    bool
	Devices     []storage.NVMeDevice
	Claims      []storage.NVMeDeviceClaim
	Partitions  []storage.NVMePartition
	PVs         []core.PersistentVolume
	Attachments []storage.NVMeVolumeAttachment
	Media       []Medium
	StoreUUIDs  []string
	Unknown     []string
}

type Report struct {
	Decision string
	Problems []string
}

type review struct {
	label    string
	problems []string
	objects  map[string]string
	uids     map[types.UID]bool
	devices  map[string]*storage.NVMeDevice
	claims   map[types.UID]*storage.NVMeDeviceClaim
	parts    map[types.UID]*storage.NVMePartition
	media    map[string]Medium
}

func (r *review) issue(format string, args ...any) {
	r.problems = append(r.problems, r.label+" "+fmt.Sprintf(format, args...))
}

// Compare is deliberately conservative. A match permits manual review only.
func Compare(before, after *Snapshot) Report {
	old, current := inspect("backup", before), inspect("restored", after)
	problems := slices.Concat(old.problems, current.problems)
	for key, expected := range old.objects {
		if actual, ok := current.objects[key]; !ok {
			problems = append(problems, "missing "+key)
		} else if actual != expected {
			problems = append(problems, "changed "+key)
		}
	}
	for key := range current.objects {
		if _, ok := old.objects[key]; !ok {
			problems = append(problems, "unexpected "+key)
		}
	}
	slices.Sort(problems)
	decision := "review"
	if len(problems) > 0 {
		decision = quarantine
	}
	return Report{Decision: decision, Problems: problems}
}

func (r *review) record(key string, value any) {
	if _, ok := r.objects[key]; ok {
		r.issue("duplicate %s", key)
	}
	data, err := json.Marshal(value)
	if err != nil {
		r.issue("invalid %s", key)
	}
	r.objects[key] = string(data)
}

func (r *review) object(kind string, obj metav1.Object) {
	key := kind + " " + obj.GetNamespace() + "/" + obj.GetName()
	if obj.GetName() == "" || obj.GetUID() == "" || r.uids[obj.GetUID()] || obj.GetDeletionTimestamp() != nil {
		r.issue("missing, duplicate or terminating identity for %s", key)
	}
	r.uids[obj.GetUID()] = true
	// Called only on private copies. Preserve UIDs, finalizers and ownership.
	obj.SetResourceVersion("")
	obj.SetManagedFields(nil)
	r.record(key, obj)
}

func inspect(label string, s *Snapshot) *review {
	r := &review{
		label: label, objects: map[string]string{}, uids: map[types.UID]bool{},
		devices: map[string]*storage.NVMeDevice{}, claims: map[types.UID]*storage.NVMeDeviceClaim{},
		parts: map[types.UID]*storage.NVMePartition{}, media: map[string]Medium{},
	}
	if s == nil || !s.Complete || len(s.Partitions) == 0 || s.Devices == nil || s.Media == nil || s.Claims == nil || s.Attachments == nil || s.PVs == nil || s.StoreUUIDs == nil || s.Unknown == nil {
		r.issue("incomplete or empty inventory")
		if s == nil {
			return r
		}
	}
	for _, unknown := range s.Unknown {
		r.issue("unclassified item %q", unknown)
	}
	for i := range s.Claims {
		c := s.Claims[i].DeepCopy()
		r.object("claim", c)
		r.claims[c.UID] = c
	}
	for i := range s.Devices {
		d := s.Devices[i].DeepCopy()
		r.object("device", d)
		if r.devices[d.Spec.SerialNumber] != nil || d.Spec.SerialNumber == "" {
			r.issue("ambiguous device serial on %s", d.Name)
		}
		r.devices[d.Spec.SerialNumber] = d
	}
	for i := range s.Partitions {
		p := s.Partitions[i].DeepCopy()
		r.object("partition", p)
		r.parts[p.UID] = p
	}
	r.physical(s)
	for _, p := range r.parts {
		r.partition(p)
	}
	for name := range r.media {
		r.issue("orphan allocation %s", name)
	}
	r.accounting()
	r.bindings(s)
	r.attachments(s)
	return r
}

func (r *review) physical(s *Snapshot) {
	stores := map[string]bool{}
	for _, uuid := range s.StoreUUIDs {
		r.record("store "+uuid, uuid)
		stores[uuid] = false
	}
	seen := map[string]bool{}
	parents := map[string]string{}
	disks := map[string]string{}
	var extents []plugins.VolumeIdentity
	for _, m := range s.Media {
		id := m.Allocation
		r.record("media "+id.VolumeName, m)
		r.media[id.VolumeName] = m
		digest, err := hex.DecodeString(m.SHA256)
		if err != nil || len(digest) != 32 || m.FilesystemUUID == "" || seen["fs/"+m.FilesystemUUID] {
			r.issue("invalid checksum or ambiguous filesystem on %s", id.VolumeName)
		}
		seen["fs/"+m.FilesystemUUID] = true
		child, parent := id.PartitionUUID, id.DiskUUID
		if id.DiskUUID != "" {
			r.checkExtent(id, extents, r.devices[m.Serial])
			extents = append(extents, id)
		}
		if id.VolumeStoreUUID != "" {
			child, parent = id.VolumeUUID, id.VolumeStoreUUID
			if _, ok := stores[parent]; !ok {
				r.issue("missing store %s", parent)
			}
			stores[parent] = true
		}
		if child == "" || seen["child/"+child] || parent == "" || parents[parent] != "" && parents[parent] != m.Serial {
			r.issue("ambiguous physical identity on %s", id.VolumeName)
		}
		if prior := disks[m.Serial]; prior != "" && prior != parent {
			r.issue("conflicting parents on %s", m.Serial)
		}
		disks[m.Serial] = parent
		parents[parent] = m.Serial
		seen["child/"+child] = true
	}
	for uuid, used := range stores {
		if !used {
			r.issue("orphan store %s", uuid)
		}
	}
}

func verified(conditions []metav1.Condition, name string, generation int64) bool {
	c := meta.FindStatusCondition(conditions, name)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == generation
}

func (r *review) partition(p *storage.NVMePartition) {
	s := p.Status
	id, err := volumeidentity.New(p.Namespace, p.Name, p.UID)
	_, ipErr := rdmahealth.ParseUsableIP(s.PortalIP)
	if err != nil || id.VolumeHandle != s.VolumeID || id.ExternalID != s.ExternalID || s.NQN != volumeidentity.NQN(id.ExternalID) ||
		ipErr != nil || s.PortalPort != 4420 || s.State != storage.NVMePartitionStateExported || s.AllocationPhase != "Publishing" ||
		!slices.Contains(p.Finalizers, "storage.distort.io/partition-cleanup") || !placementauth.IsAuthorized(p) ||
		!verified(s.Conditions, "ClaimAuthorized", p.Generation) || s.InitializationRequired != (s.InitializationDurationMillis > 0) ||
		meta.IsStatusConditionTrue(s.Conditions, "CleanupBlocked") || !verified(s.Conditions, "ProvisioningReady", p.Generation) {
		r.issue("unverified partition %s/%s", p.Namespace, p.Name)
	}
	d := r.devices[p.Spec.ParentDeviceSerialNumber]
	if d == nil || placementauth.VerifyReservation(p, d) != nil || d.Status.ActiveBackend != placementauth.Backend(p) {
		r.issue("device or reservation conflict for %s", p.UID)
	}
	m, ok := r.media[id.ExternalID]
	delete(r.media, id.ExternalID)
	size, sizeErr := capacity.RoundUp(p.Spec.Size.Value())
	recorded := plugins.RecordedVolume(s)
	backend := placementauth.Backend(p)
	if !ok || d == nil || m.Node != p.Spec.NodeName || m.Serial != d.Spec.SerialNumber || m.PCIAddress != d.Spec.PCIAddress ||
		sizeErr != nil || (backend != spdkBackend && backend != "kernel") || recorded.ValidateAllocation(backend == spdkBackend, id.ExternalID, size) != nil ||
		recorded != m.Allocation {
		r.issue("missing or changed backing storage for %s", p.UID)
	}
}

func (r *review) accounting() {
	for _, c := range r.claims {
		d := r.devices[c.Spec.SerialNumber]
		if !slices.Contains(c.Finalizers, "storage.distort.io/claim-cleanup") || !c.Status.Active || d == nil ||
			d.Status.State != storage.NVMeDeviceStateClaimed || c.Status.MatchedDevice != d.Name || c.Status.NodeName != d.Spec.NodeName ||
			d.Status.ClaimRef == nil || d.Status.ClaimRef.UID != c.UID || d.Status.ClaimRef.Name != c.Name || d.Status.ClaimRef.Namespace != c.Namespace {
			r.issue("unverified claim %s/%s", c.Namespace, c.Name)
		}
	}
	for _, d := range r.devices {
		ref := d.Status.ClaimRef
		if (ref != nil && (r.claims[ref.UID] == nil || r.claims[ref.UID].Status.MatchedDevice != d.Name)) || (ref == nil && (len(d.Status.Reservations) > 0 || d.Status.State != storage.NVMeDeviceStateAvailable)) {
			r.issue("missing claim on %s", d.Name)
		}
		left := d.Spec.TotalCapacity.Value()
		for _, entry := range d.Status.Reservations {
			p := r.parts[types.UID(entry.PartitionUID)]
			if p == nil || p.Spec.ParentDeviceSerialNumber != d.Spec.SerialNumber || entry.Bytes <= 0 || entry.Bytes > left {
				r.issue("orphan or invalid reservation %s on %s", entry.PartitionUID, d.Name)
				continue
			}
			left -= entry.Bytes
		}
		if left != d.Status.FreeCapacity.Value() {
			r.issue("capacity disagreement on %s, expected %d free bytes", d.Name, left)
		}
	}
}

func (r *review) bindings(s *Snapshot) {
	bound := map[types.UID]bool{}
	for i := range s.PVs {
		pv := s.PVs[i].DeepCopy()
		r.object("PV", pv)
		source := pv.Spec.CSI
		if source == nil || source.Driver != "storage.distort.io" {
			r.issue("unknown PV %s", pv.Name)
			continue
		}
		ref, err := volumeidentity.ParseVolumeHandle(source.VolumeHandle)
		p := r.parts[ref.UID]
		claim := pv.Spec.ClaimRef
		size := pv.Spec.Capacity[core.ResourceStorage]
		if err != nil || p == nil || bound[ref.UID] || p.Status.VolumeID != source.VolumeHandle || size.Cmp(p.Status.AllocatedCapacity) != 0 ||
			claim == nil || claim.UID == "" || claim.Namespace != p.Namespace || claim.Name == "" || pv.Status.Phase != core.VolumeBound ||
			source.VolumeAttributes["nqn"] != p.Status.NQN || source.VolumeAttributes["portalIP"] != p.Status.PortalIP ||
			source.VolumeAttributes["portalPort"] != strconv.Itoa(p.Status.PortalPort) || source.VolumeAttributes["fsType"] != p.Spec.Filesystem {
			r.issue("PV binding conflict on %s", pv.Name)
		}
		bound[ref.UID] = true
	}
	for _, p := range r.parts {
		if p.Spec.RequestFingerprint != "" && !bound[p.UID] {
			r.issue("missing PV for %s", p.UID)
		}
	}
}

func (r *review) attachments(s *Snapshot) {
	for i := range s.Attachments {
		a := s.Attachments[i].DeepCopy()
		r.object("attachment", a)
		p := r.parts[types.UID(a.Spec.VolumeRef.UID)]
		owner := metav1.GetControllerOf(a)
		if p == nil || owner == nil || owner.UID != p.UID || owner.Name != p.Name || owner.Kind != "NVMePartition" || owner.APIVersion != storage.GroupVersion.String() ||
			a.Annotations[attachment.FingerprintAnnotation] != p.Spec.RequestFingerprint || a.Namespace != p.Namespace || a.Spec.VolumeRef.Name != p.Name || a.Name != attachment.Name(p.UID) ||
			a.Spec.NodeID == "" || a.Spec.HostNQN != attachment.HostNQN(a.Spec.NodeID) || a.Spec.AttachmentID == "" ||
			a.Status.ObservedAttachmentID != a.Spec.AttachmentID || !verified(a.Status.Conditions, attachment.AccessReadyCondition, a.Generation) ||
			a.Annotations[attachment.ForceDetachAnnotation] != "" || !slices.Contains(a.Finalizers, attachment.Finalizer) || p.Annotations[attachment.GrantAnnotation] != string(a.UID) {
			r.issue("unverified attachment %s", a.Name)
		}
	}
}

func (r *review) checkExtent(id plugins.VolumeIdentity, prior []plugins.VolumeIdentity, d *storage.NVMeDevice) {
	if d == nil || id.EndBytes >= d.Spec.TotalCapacity.Value() || id.VolumeStoreUUID != "" {
		r.issue("invalid extent on %s", id.VolumeName)
	}
	for _, previous := range prior {
		if previous.DiskUUID == id.DiskUUID && previous.StartBytes <= id.EndBytes && id.StartBytes <= previous.EndBytes {
			r.issue("overlapping GPT extents on %s", id.DiskUUID)
		}
	}
}
