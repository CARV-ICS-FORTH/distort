package plugins

import storage "distort/api/v1alpha1"

// RecordedVolume projects the durable allocation for comparison with read-only inventory.
func RecordedVolume(s storage.NVMePartitionStatus) VolumeIdentity {
	id := VolumeIdentity{
		BackendVolumeID: s.BackendVolumeID, CapacityBytes: s.AllocatedCapacity.Value(),
		BaseBdev: s.SPDKBaseBdev, VolumeStoreName: s.SPDKLvstoreName, VolumeStoreUUID: s.SPDKLvstoreUUID,
		VolumeName: s.SPDKLvolName, VolumeUUID: s.SPDKLvolUUID,
		DiskUUID: s.KernelDiskUUID, PartitionUUID: s.KernelPartitionUUID, StartBytes: s.KernelStartBytes, EndBytes: s.KernelEndBytes,
	}
	if id.DiskUUID != "" {
		id.VolumeName = s.ExternalID
	}
	return id
}
