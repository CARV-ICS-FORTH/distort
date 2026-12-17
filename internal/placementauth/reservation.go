package placementauth

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	storage "distort/api/v1alpha1"
	"distort/internal/capacity"
)

// Backend also covers partitions created before the API default was installed.
func Backend(p *storage.NVMePartition) string {
	if p.Spec.TargetBackend == "" {
		return "spdk"
	}
	return p.Spec.TargetBackend
}

// Reservation derives the commitment without writing placement fields to the
// partition. The same calculation is used by the manager and provider.
func Reservation(p *storage.NVMePartition, d *storage.NVMeDevice) (storage.DeviceReservation, error) {
	var zero storage.DeviceReservation
	placement := Fingerprint(p.UID, d.Spec.NodeName, d.Spec.SerialNumber, d.Status.ClaimRef)
	if placement == "" || d.UID == "" || d.Spec.PCIAddress == "" {
		return zero, fmt.Errorf("incomplete reservation identity for device %s", d.Name)
	}
	size, err := capacity.RoundUp(p.Spec.Size.Value())
	if err != nil {
		return zero, err
	}
	h := sha256.New()
	for _, field := range []string{placement, d.Name, string(d.UID), d.Spec.PCIAddress} {
		writeComponent(h, field)
	}
	return storage.DeviceReservation{
		PartitionUID: string(p.UID), Backend: Backend(p), Bytes: size, Identity: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// VerifyReservation rejects a different incarnation or any competing backend,
// even when the agent has not yet recorded activeBackend.
func VerifyReservation(p *storage.NVMePartition, d *storage.NVMeDevice) error {
	want, err := Reservation(p, d)
	if err != nil {
		return err
	}
	if p.Spec.NodeName != d.Spec.NodeName || p.Spec.ParentDeviceSerialNumber != d.Spec.SerialNumber ||
		p.Spec.ClaimRef == nil || *p.Spec.ClaimRef != *d.Status.ClaimRef {
		return fmt.Errorf("reservation ownership changed on device %s", d.Name)
	}
	if pin := p.Status.ReservationIntent; pin != nil && (pin.Cancelling || pin.DeviceName != d.Name || pin.DeviceUID != string(d.UID)) {
		return fmt.Errorf("reservation device identity changed on %s", d.Name)
	}
	if (d.Status.ActiveBackend != "" && d.Status.ActiveBackend != want.Backend) ||
		(d.Status.SPDKBindingFingerprint != "" && want.Backend != "spdk") {
		return fmt.Errorf("device %s backend changed after reservation", d.Name)
	}
	left := d.Spec.TotalCapacity.Value()
	matches := 0
	for _, entry := range d.Status.Reservations {
		if entry.Backend != want.Backend || entry.Bytes <= 0 || entry.Bytes%capacity.AllocationUnitBytes != 0 || entry.Bytes > left {
			return fmt.Errorf("incompatible backend or capacity reservation on %s", d.Name)
		}
		left -= entry.Bytes
		if entry.PartitionUID == want.PartitionUID {
			if entry != want {
				return fmt.Errorf("reservation identity changed on %s", d.Name)
			}
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf("expected exactly one reservation for partition %s on %s", p.Name, d.Name)
	}
	return nil
}
