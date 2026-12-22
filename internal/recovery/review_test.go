package recovery

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"distort/internal/attachment"
)

func inventory(t *testing.T) *Snapshot {
	t.Helper()
	data, err := os.ReadFile("testdata/kernel.json")
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestF50FrozenInventory(t *testing.T) {
	before, after := inventory(t), inventory(t)
	after.Partitions[0].ResourceVersion = "42"
	for range 2 {
		report := Compare(before, after)
		if report.Decision != "review" || len(report.Problems) != 0 {
			t.Fatalf("matching restore: %+v", report)
		}
	}
	if !reflect.DeepEqual(before, inventory(t)) || after.Partitions[0].ResourceVersion != "42" {
		t.Fatal("comparison mutated input")
	}
	after.Media[0].SHA256 = strings.Repeat("cd", 32)
	report := Compare(before, after)
	if report.Decision != quarantine || !slices.Equal(report.Problems, []string{"changed media " + before.Media[0].Allocation.VolumeName}) {
		t.Fatalf("checksum drift: %+v", report)
	}
}

func TestF50Quarantine(t *testing.T) {
	for name, damage := range map[string]func(*Snapshot){
		"incomplete":           func(s *Snapshot) { s.Complete = false },
		"missing collection":   func(s *Snapshot) { s.Unknown = nil },
		"unknown":              func(s *Snapshot) { s.Unknown = []string{"unreadable disk"} },
		"deleted after backup": func(s *Snapshot) { s.Media = []Medium{} },
		"created after backup": func(s *Snapshot) {
			m := s.Media[0]
			m.Allocation.VolumeName = "new"
			m.Allocation.PartitionUUID = "new-guid"
			m.Allocation.StartBytes += m.Allocation.CapacityBytes
			m.Allocation.EndBytes += m.Allocation.CapacityBytes
			m.FilesystemUUID = "new-fs"
			s.Media = append(s.Media, m)
		},
		"replacement":               func(s *Snapshot) { s.Partitions[0].UID = "replacement" },
		"stale claim":               func(s *Snapshot) { s.Claims[0].UID = "stale-claim" },
		"no claim":                  func(s *Snapshot) { s.Devices[0].Status.ClaimRef = nil },
		"unfinished initialization": func(s *Snapshot) { s.Partitions[0].Status.InitializationDurationMillis = 0 },
		"missing finalizer":         func(s *Snapshot) { s.Partitions[0].Finalizers = nil },
		"duplicate uid":             func(s *Snapshot) { s.PVs[0].UID = s.Devices[0].UID },
		"orphan store":              func(s *Snapshot) { s.StoreUUIDs = []string{"orphan"} },
		"duplicate reservation": func(s *Snapshot) {
			d := &s.Devices[0].Status
			d.Reservations = append(d.Reservations, d.Reservations[0])
		},
		"capacity":         func(s *Snapshot) { s.Devices[0].Status.FreeCapacity.Set(0) },
		"backend":          func(s *Snapshot) { s.Devices[0].Status.ActiveBackend = spdkBackend },
		"extent":           func(s *Snapshot) { s.Media[0].Allocation.EndBytes++ },
		"missing digest":   func(s *Snapshot) { s.Media[0].SHA256 = "" },
		"missing PV":       func(s *Snapshot) { s.PVs = s.PVs[:0] },
		"PV capacity":      func(s *Snapshot) { s.PVs[0].Spec.Capacity = nil },
		"wrong handle":     func(s *Snapshot) { s.PVs[0].Spec.CSI.VolumeHandle = "stale" },
		"stale grant":      func(s *Snapshot) { s.Attachments[0].Status.ObservedAttachmentID = "stale" },
		"stale generation": func(s *Snapshot) { s.Attachments[0].Generation++ },
		"force pending":    func(s *Snapshot) { s.Attachments[0].Annotations[attachment.ForceDetachAnnotation] = "consumer" },
	} {
		t.Run(name, func(t *testing.T) {
			after := inventory(t)
			damage(after)
			// Even identical snapshots are unsafe if internally inconsistent.
			for _, before := range []*Snapshot{inventory(t), after} {
				got := Compare(before, after)
				if got.Decision != quarantine || len(got.Problems) == 0 || !reflect.DeepEqual(got, Compare(before, after)) {
					t.Fatalf("expected repeatable quarantine: %+v", got)
				}
			}
		})
	}
}
