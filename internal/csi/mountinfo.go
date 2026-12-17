package csi

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type mountRecord struct {
	id            uint64
	superReadOnly bool
	majorMinor    string
	root          string
	target        string
	filesystem    string
	source        string
	options       map[string]struct{}
}

var (
	readMountInfo = func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }
	statMountPath = os.Stat
	sameMountFile = os.SameFile
	deviceNumber  = func(path string) (string, error) {
		var stat unix.Stat_t
		if err := unix.Stat(path, &stat); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d:%d", unix.Major(stat.Rdev), unix.Minor(stat.Rdev)), nil
	}
)

func unescapeMountInfoField(value string) string {
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(value)
}

func parseMountInfo(data []byte) ([]mountRecord, error) {
	records := make([]mountRecord, 0)
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		separator := -1
		for index, field := range fields {
			if field == "-" {
				separator = index
				break
			}
		}
		if len(fields) < 10 || separator < 6 || separator+3 >= len(fields) {
			return nil, fmt.Errorf("invalid mountinfo row %q", line)
		}
		id, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("invalid mount ID %q", fields[0])
		}
		// The per-mount flags and the superblock flags can legitimately
		// differ for a read-only bind of a writable filesystem.
		options := make(map[string]struct{})
		for option := range strings.SplitSeq(fields[5], ",") {
			options[option] = struct{}{}
		}
		superReadOnly := strings.Contains(","+fields[separator+3]+",", ",ro,")
		records = append(records, mountRecord{
			id: id, superReadOnly: superReadOnly,
			majorMinor: fields[2],
			root:       filepath.Clean(unescapeMountInfoField(fields[3])),
			target:     filepath.Clean(unescapeMountInfoField(fields[4])),
			filesystem: fields[separator+1],
			source:     unescapeMountInfoField(fields[separator+2]),
			options:    options,
		})
	}
	return records, nil
}

func mountTable() ([]mountRecord, error) {
	data, err := readMountInfo()
	if err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	records, err := parseMountInfo(data)
	if err == nil && len(records) == 0 {
		return nil, fmt.Errorf("empty mountinfo")
	}
	return records, err
}

func recordAt(records []mountRecord, target string) (*mountRecord, error) {
	var found *mountRecord
	for i := range records {
		if records[i].target == target {
			if found != nil {
				return nil, fmt.Errorf("ambiguous stacked mounts at %s", target)
			}
			found = &records[i]
		}
	}
	return found, nil
}

func mountAt(target string) (*mountRecord, error) {
	records, err := mountTable()
	if err != nil {
		return nil, err
	}
	return recordAt(records, filepath.Clean(target))
}

func optionEnabled(record *mountRecord, option string) bool {
	_, enabled := record.options[option]
	return enabled
}

func verifyStagingMount(source, target, filesystem string) (bool, error) {
	record, err := mountAt(target)
	if err != nil || record == nil {
		return record != nil, err
	}
	expectedDevice, err := deviceNumber(source)
	if err != nil {
		return true, fmt.Errorf("inspect expected block device %s: %w", source, err)
	}
	return true, checkStage(record, expectedDevice, filesystem)
}

func checkStage(record *mountRecord, expectedDevice, filesystem string) error {
	if record == nil {
		return fmt.Errorf("staging path is not a mount point")
	}
	if record.majorMinor != expectedDevice || record.root != "/" {
		return fmt.Errorf("staging mount %s has device %s and root %s, expected %s at /", record.target, record.majorMinor, record.root, expectedDevice)
	}
	if record.filesystem != filesystem {
		return fmt.Errorf("target %s uses filesystem %s, expected %s", record.target, record.filesystem, filesystem)
	}
	if !optionEnabled(record, "rw") || optionEnabled(record, "ro") || record.superReadOnly {
		return fmt.Errorf("staging target %s is read-only or lacks rw", record.target)
	}
	return nil
}

func verifyPublishedMount(stage, record *mountRecord, readOnly bool) error {
	if record == nil || record.id == stage.id || record.majorMinor != stage.majorMinor || record.root != stage.root || record.filesystem != stage.filesystem {
		return fmt.Errorf("published mount does not match staging device, root and filesystem")
	}
	source, target := stage.target, record.target
	sourceInfo, err := statMountPath(source)
	if err != nil {
		return fmt.Errorf("inspect bind source %s: %w", source, err)
	}
	targetInfo, err := statMountPath(target)
	if err != nil {
		return fmt.Errorf("inspect bind target %s: %w", target, err)
	}
	if !sameMountFile(sourceInfo, targetInfo) {
		return fmt.Errorf("target %s is not a bind mount of %s (mount root %s, source %s)", target, source, record.root, record.source)
	}
	if readOnly != optionEnabled(record, "ro") || readOnly == optionEnabled(record, "rw") || (!readOnly && record.superReadOnly) {
		return fmt.Errorf("target %s read-only state does not match requested readOnly=%t", target, readOnly)
	}
	return nil
}
