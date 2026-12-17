/*
Copyright 2026, FORTH-ICS.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

type NVMESubsystem struct {
	NQN   string `json:"NQN"`
	Paths []struct {
		Name      string `json:"Name"`
		Transport string `json:"Transport"`
		Address   string `json:"Address"`
		State     string `json:"State"`
	} `json:"Paths"`
}

type NVMEHostList []struct {
	Subsystems []NVMESubsystem `json:"Subsystems"`
}

// ConnectRDMA connects to an NVMe-oF RDMA target and reports whether this call
// created the connection. An already-connected target is left owned by the
// earlier staging operation and must not be disconnected during rollback.
func ConnectRDMA(ctx context.Context, nqn, portalIP, portalPort, hostNQN string) (bool, error) {
	klog.InfoS("Connecting NVMe target", "transport", "rdma", "portalIP", portalIP, "portalPort", portalPort, "nqn", nqn)

	// NodeStageVolume is idempotent. A rapid Pod recreation can stage the same
	// volume while its node-level NVMe controller is still live, and some
	// nvme-cli/kernel combinations report a duplicate connect as EINVAL instead
	// of the more recognizable "already connected" message. Observe the durable
	// kernel state before issuing another connect rather than relying on CLI
	// error text.
	if controller, err := liveController(ctx, nqn); err == nil {
		klog.InfoS("NVMe target is already connected", "nqn", nqn, "controller", controller)
		return false, nil
	} else if !errors.Is(err, errNVMePending) {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("inspect existing NVMe connection: %w", err)
	}

	cmd := exec.CommandContext(ctx, "nvme", "connect", "-t", "rdma", "-a", portalIP, "-s", portalPort, "-n", nqn, "--hostnqn", hostNQN)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			// The command may have reached the target before cancellation. Report an
			// uncertain new connection so the staging transaction revokes it.
			return true, fmt.Errorf("nvme connect interrupted: %w", ctx.Err())
		}
		if strings.Contains(string(out), "already connected") {
			klog.InfoS("NVMe target is already connected", "nqn", nqn)
			return false, nil
		}
		// A concurrent stage may have connected the controller after the
		// observation above. Prefer the resulting live kernel state over
		// version-specific nvme-cli error wording and leave that connection owned
		// by the successful staging operation.
		if controller, observationErr := liveController(ctx, nqn); observationErr == nil {
			klog.InfoS("NVMe target became connected concurrently", "nqn", nqn, "controller", controller)
			return false, nil
		}
		return true, fmt.Errorf("nvme connect failed: %v, output: %s", err, string(out))
	}
	return true, nil
}

// DisconnectRDMA disconnects from an NVMe-oF target by NQN.
func DisconnectRDMA(ctx context.Context, nqn string) error {
	klog.InfoS("Disconnecting NVMe target", "nqn", nqn)

	cmd := exec.CommandContext(ctx, "nvme", "disconnect", "-n", nqn)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("nvme disconnect interrupted: %w", ctx.Err())
		}
		if strings.Contains(string(out), "no controllers found") {
			klog.InfoS("NVMe target is already disconnected", "nqn", nqn)
			return nil
		}
		return fmt.Errorf("nvme disconnect failed: %v, output: %s", err, string(out))
	}
	return nil
}

func liveController(ctx context.Context, nqn string) (string, error) {
	cmd := exec.CommandContext(ctx, "nvme", "list-subsys", "-o", "json")
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("nvme list-subsys interrupted: %w", ctx.Err())
		}
		return "", fmt.Errorf("nvme list-subsys failed: %v, output: %s", err, string(out))
	}

	return controllerByNQN(out, nqn)
}

func controllerByNQN(data []byte, nqn string) (string, error) {
	var list NVMEHostList
	if err := json.Unmarshal(data, &list); err != nil {
		return "", fmt.Errorf("failed to parse nvme list-subsys JSON: %v", err)
	}

	var controller string
	for _, host := range list {
		for _, sys := range host.Subsystems {
			if sys.NQN != nqn {
				continue
			}
			for _, p := range sys.Paths {
				if p.State != "live" {
					continue
				}
				if controller != "" || !controllerName.MatchString(p.Name) || p.Transport != "rdma" {
					return "", fmt.Errorf("unexpected or ambiguous live NVMe path for %s", nqn)
				}
				controller = p.Name
			}
		}
	}
	if controller == "" {
		return "", fmt.Errorf("%w: controller for %s", errNVMePending, nqn)
	}
	return controller, nil
}

var (
	errNVMePending = errors.New("NVMe device not found")
	controllerName = regexp.MustCompile(`^nvme[0-9]+$`)
	namespaceName  = regexp.MustCompile(`^nvme[0-9]+n[0-9]+$`)
)

// namespaceByController accepts a direct namespace or a native multipath
// head linked to the live controller. Linux instance numbers are not NSIDs.
func namespaceByController(class, controller, nqn string) (string, error) {
	ctrl := filepath.Join(class, "nvme", controller)
	ctrlInfo, err := os.Stat(ctrl)
	if err != nil {
		return "", err
	}
	if err := checkSysfs(ctrl, "subsysnqn", nqn); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(filepath.Join(class, "block"))
	if err != nil {
		return "", err
	}
	var name string
	for _, entry := range entries {
		if !namespaceName.MatchString(entry.Name()) {
			continue
		}
		block := filepath.Join(class, "block", entry.Name())
		parent := filepath.Join(block, "device")
		info, err := os.Stat(parent)
		if err != nil {
			return "", err
		}
		if !os.SameFile(info, ctrlInfo) {
			link, err := os.Stat(filepath.Join(parent, controller))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return "", err
			}
			if !os.SameFile(link, ctrlInfo) {
				continue
			}
		}
		if err := checkSysfs(parent, "subsysnqn", nqn); err != nil {
			return "", err
		}
		if err := checkSysfs(block, "nsid", "1"); err != nil {
			return "", err
		}
		if name != "" {
			return "", fmt.Errorf("multiple block devices for %s", nqn)
		}
		name = entry.Name()
	}
	if name == "" {
		return "", errNVMePending
	}
	return name, nil
}

func checkSysfs(dir, attribute, want string) error {
	data, err := os.ReadFile(filepath.Join(dir, attribute))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != want {
		return fmt.Errorf("unexpected %s for %s", attribute, dir)
	}
	return nil
}

// GetDeviceByNQN also checks the udev node against the observed sysfs
// device number, so a stale /dev entry cannot be probed or formatted.
func GetDeviceByNQN(ctx context.Context, nqn string) (string, error) {
	controller, err := liveController(ctx, nqn)
	if err != nil {
		return "", err
	}
	name, err := namespaceByController("/sys/class", controller, nqn)
	if err != nil {
		return "", err
	}
	path := filepath.Join("/dev", name)
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return "", err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFBLK {
		return "", fmt.Errorf("%s is not a block device", path)
	}
	dev := stat.Rdev
	if err := checkSysfs(filepath.Join("/sys/class/block", name), "dev", fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev))); err != nil {
		return "", err
	}
	return path, nil
}
