package controller

import (
	"fmt"
	"math"

	storage "distort/api/v1alpha1"
	"distort/internal/capacity"
	"distort/internal/placementauth"
)

// deviceUsage accounts for the union of reservations and pre-upgrade assignments.
// A contradictory inventory blocks admission without hiding existing usage.
type deviceUsage struct {
	used    int64
	backend string
	blocked bool
	seed    []storage.DeviceReservation
}

func (u *deviceUsage) add(bytes int64, backend string) error {
	if bytes <= 0 || bytes%capacity.AllocationUnitBytes != 0 || bytes > math.MaxInt64-u.used {
		return fmt.Errorf("invalid or overflowing device reservation of %d bytes", bytes)
	}
	u.used += bytes
	if u.backend == "" {
		u.backend = backend
	}
	if u.backend != backend {
		u.blocked = true
	}
	return nil
}

func inspectUsage(d *storage.NVMeDevice, parts []storage.NVMePartition) (deviceUsage, error) {
	u := deviceUsage{backend: d.Status.ActiveBackend}
	if d.Status.SPDKBindingFingerprint != "" {
		const boundBackend = "spdk"
		if u.backend != "" && u.backend != boundBackend {
			u.blocked = true
		}
		u.backend = boundBackend
	}
	byUID := make(map[string]storage.DeviceReservation, len(d.Status.Reservations))
	for _, entry := range d.Status.Reservations {
		if _, exists := byUID[entry.PartitionUID]; exists {
			return deviceUsage{}, fmt.Errorf("duplicate reservation for %s", entry.PartitionUID)
		}
		if err := u.add(entry.Bytes, entry.Backend); err != nil {
			return deviceUsage{}, err
		}
		byUID[entry.PartitionUID] = entry
	}
	for i := range parts {
		p := &parts[i]
		if p.Spec.ParentDeviceSerialNumber != d.Spec.SerialNumber {
			continue
		}
		entry, reserved := byUID[string(p.UID)]
		if !reserved {
			bytes, err := capacity.RoundUp(p.Spec.Size.Value())
			if err != nil {
				return deviceUsage{}, err
			}
			if err := u.add(bytes, placementauth.Backend(p)); err != nil {
				return deviceUsage{}, err
			}
		}
		u.checkAssignment(d, p, entry, reserved)
	}
	return u, nil
}

func (u *deviceUsage) checkAssignment(d *storage.NVMeDevice, p *storage.NVMePartition, entry storage.DeviceReservation, reserved bool) {
	want, err := placementauth.Reservation(p, d)
	if err != nil || p.Spec.NodeName != d.Spec.NodeName || p.Spec.ClaimRef == nil || *p.Spec.ClaimRef != *d.Status.ClaimRef {
		u.blocked = true
		return
	}
	if reserved {
		if entry != want {
			u.blocked = true
		}
		return
	}
	// Never recreate a lost post-upgrade reservation. Legacy recovery still
	// requires independent verification of the on-disk allocation by the agent.
	if p.Status.ReservationIntent != nil || (!placementauth.IsAuthorized(p) && p.Status.BackendVolumeID == "") {
		u.blocked = true
		return
	}
	u.seed = append(u.seed, want)
}

func (u deviceUsage) permits(d *storage.NVMeDevice, backend string, extra int64) bool {
	return !u.blocked && (u.backend == "" || u.backend == backend) &&
		u.used <= d.Spec.TotalCapacity.Value()-extra &&
		len(d.Status.Reservations)+len(u.seed) < storage.MaxDeviceReservations
}
