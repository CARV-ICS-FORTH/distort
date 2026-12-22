package plugins

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"k8s.io/klog/v2"

	"distort/internal/volumeidentity"

	"distort/internal/rdmahealth"
	"distort/internal/storageoptions"
)

type KernelBackend struct {
	id             VolumeIdentity
	portalIP       string
	portalPort     int
	authorizedHost string
}

func (k *KernelBackend) ForAllocation(id VolumeIdentity, ip string, port int, host string) *KernelBackend {
	return &KernelBackend{id: id, portalIP: ip, portalPort: port, authorizedHost: host}
}

// Configfs removes the virtual attributes along with the group.
var removeKernelGroup = os.Remove

func init() {
	RegisterTargetBackend(&KernelBackend{})
}

func (k *KernelBackend) Name() string {
	return "kernel"
}

func (k *KernelBackend) SetupDevice(_ context.Context, binding DeviceBinding, options map[string]string) error {
	if err := storageoptions.Validate(k.Name(), options); err != nil {
		return err
	}
	// A kernel allocation already has a verified nvme driver. Never reset
	// a userspace controller to discover its serial or change backends.
	if binding.Userspace || binding.Recheck == nil {
		return fmt.Errorf("kernel setup requires a verified kernel NVMe controller")
	}
	return binding.Recheck()
}

var nvmetPath = "/sys/kernel/config/nvmet"

func isMountPoint(target string) bool {
	target = filepath.Clean(target)
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		data, err = os.ReadFile("/proc/mounts")
		if err != nil {
			return false
		}
	}
	lines := strings.SplitSeq(string(data), "\n")
	for line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 5 {
			if filepath.Clean(fields[4]) == target {
				return true
			}
		}
	}
	return false
}

const kernelPortID = "1"

func kernelAddressFamily(portalIP string) (string, error) {
	ip, err := rdmahealth.ParseUsableIP(portalIP)
	if err != nil {
		return "", fmt.Errorf("invalid kernel NVMe-oF portal IP: %w", err)
	}
	if ip.To4() != nil {
		return "ipv4", nil
	}
	return "ipv6", nil
}

func configValue(path string) (string, error) {
	value, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(value)), nil
}

func configValueMatches(path, expected string) bool {
	actual, err := configValue(path)
	return err == nil && actual == expected
}

func kernelLinkMatches(linkPath, subsystemPath string) bool {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(linkPath), target)
	}
	return filepath.Clean(target) == filepath.Clean(subsystemPath)
}

func ensureKernelSubsystemLink(linkPath, subsystemPath string) error {
	if kernelLinkMatches(linkPath, subsystemPath) {
		return nil
	}
	if info, err := os.Lstat(linkPath); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("kernel target link %s exists but is not a symlink", linkPath)
		}
		if err := os.Remove(linkPath); err != nil {
			return fmt.Errorf("remove incorrect kernel target link %s: %w", linkPath, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect kernel target link %s: %w", linkPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0755); err != nil {
		return fmt.Errorf("create kernel target link directory: %w", err)
	}
	if err := os.Symlink(subsystemPath, linkPath); err != nil {
		return fmt.Errorf("link subsystem to kernel target port: %w", err)
	}
	return nil
}

type kernelPortLink struct {
	path   string
	target string
}

func restoreKernelPortLinks(links []kernelPortLink) error {
	for _, link := range links {
		if err := os.Symlink(link.target, link.path); err != nil && !os.IsExist(err) {
			return fmt.Errorf("restore kernel target link %s: %w", link.path, err)
		}
	}
	return nil
}

func ensureKernelPort(portalIP string, portalPort int) (retErr error) {
	addressFamily, err := kernelAddressFamily(portalIP)
	if err != nil {
		return err
	}
	portPath := filepath.Join(nvmetPath, "ports", kernelPortID)
	linksPath := filepath.Join(portPath, "subsystems")
	if err := os.MkdirAll(linksPath, 0755); err != nil {
		return fmt.Errorf("create kernel target port: %w", err)
	}
	desired := map[string]string{
		"addr_adrfam":  addressFamily,
		"addr_trtype":  "rdma",
		"addr_trsvcid": strconv.Itoa(portalPort),
		"addr_traddr":  portalIP,
	}
	configured := true
	for name, value := range desired {
		if !configValueMatches(filepath.Join(portPath, name), value) {
			configured = false
			break
		}
	}
	if configured {
		return nil
	}

	entries, err := os.ReadDir(linksPath)
	if err != nil {
		return fmt.Errorf("list kernel target port links: %w", err)
	}
	links := make([]kernelPortLink, 0, len(entries))
	for _, entry := range entries {
		path := filepath.Join(linksPath, entry.Name())
		target, err := os.Readlink(path)
		if err != nil {
			return fmt.Errorf("read kernel target port link %s: %w", path, err)
		}
		links = append(links, kernelPortLink{path: path, target: target})
	}
	for _, link := range links {
		if err := os.Remove(link.path); err != nil {
			return fmt.Errorf("disconnect kernel target port link %s: %w", link.path, err)
		}
	}
	defer func() {
		if err := restoreKernelPortLinks(links); retErr == nil && err != nil {
			retErr = err
		}
	}()
	for _, name := range []string{"addr_adrfam", "addr_trtype", "addr_trsvcid", "addr_traddr"} {
		if err := os.WriteFile(filepath.Join(portPath, name), []byte(desired[name]), 0644); err != nil {
			return fmt.Errorf("configure kernel target port %s: %w", name, err)
		}
	}
	return nil
}

func ensureKernelNamespace(subsystemPath, linkPath, blockPath string) error {
	namespacesPath := filepath.Join(subsystemPath, "namespaces")
	if err := os.MkdirAll(namespacesPath, 0755); err != nil {
		return fmt.Errorf("create kernel target namespaces directory: %w", err)
	}
	entries, err := os.ReadDir(namespacesPath)
	if err != nil {
		return fmt.Errorf("list kernel target namespaces: %w", err)
	}
	namespacePath := filepath.Join(namespacesPath, "1")
	devicePath := filepath.Join(namespacePath, "device_path")
	enablePath := filepath.Join(namespacePath, "enable")
	exact := len(entries) == 1 && entries[0].Name() == "1" &&
		configValueMatches(devicePath, blockPath) && configValueMatches(enablePath, "1")
	if exact {
		return nil
	}
	if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("disconnect kernel target namespace before repair: %w", err)
	}
	for _, entry := range entries {
		if entry.Name() == "1" {
			continue
		}
		stalePath := filepath.Join(namespacesPath, entry.Name())
		enablePath := filepath.Join(stalePath, "enable")
		if _, err := os.Stat(enablePath); err == nil {
			if err := os.WriteFile(enablePath, []byte("0"), 0644); err != nil {
				return fmt.Errorf("disable stale kernel target namespace %s: %w", entry.Name(), err)
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect stale kernel target namespace %s: %w", entry.Name(), err)
		}
		if err := os.Remove(stalePath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale kernel target namespace %s: %w", entry.Name(), err)
		}
	}
	if err := os.MkdirAll(namespacePath, 0755); err != nil {
		return fmt.Errorf("create kernel target namespace: %w", err)
	}
	if err := os.WriteFile(enablePath, []byte("0"), 0644); err != nil {
		return fmt.Errorf("disable kernel target namespace before repair: %w", err)
	}
	if err := os.WriteFile(devicePath, []byte(blockPath), 0644); err != nil {
		return fmt.Errorf("set kernel target namespace device path: %w", err)
	}
	if err := os.WriteFile(enablePath, []byte("1"), 0644); err != nil {
		return fmt.Errorf("enable kernel target namespace: %w", err)
	}
	return nil
}

func ensureKernelConfigFS(ctx context.Context) error {
	if _, err := os.Stat(nvmetPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect kernel NVMe target configfs: %w", err)
	}
	klog.InfoS("Loading kernel NVMe target modules")
	for _, module := range []string{"nvmet", "nvmet-rdma"} {
		if err := exec.CommandContext(ctx, "modprobe", module).Run(); err != nil {
			return fmt.Errorf("load kernel module %s: %w", module, err)
		}
	}
	if !isMountPoint("/sys/kernel/config") {
		klog.InfoS("Mounting configfs", "path", "/sys/kernel/config")
		if err := exec.CommandContext(ctx, "mount", "-t", "configfs", "none", "/sys/kernel/config").Run(); err != nil {
			return fmt.Errorf("mount configfs: %w", err)
		}
	}
	if _, err := os.Stat(nvmetPath); err != nil {
		return fmt.Errorf("kernel NVMe target configfs is unavailable after setup: %w", err)
	}
	return nil
}

func (k *KernelBackend) CheckExport(
	ctx context.Context,
	nqn, blockPath, portalIP string,
	portalPort int,
	options map[string]string,
) error {
	return k.checkExport(ctx, nqn, blockPath, portalIP, portalPort, options, false)
}

func (k *KernelBackend) checkExport(ctx context.Context, nqn, blockPath, portalIP string, portalPort int, options map[string]string, allowDisconnected bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := storageoptions.Validate(k.Name(), options); err != nil {
		return err
	}
	addressFamily, err := kernelAddressFamily(portalIP)
	if err != nil {
		return err
	}
	subsystemPath := filepath.Join(nvmetPath, "subsystems", nqn)
	namespacePath := filepath.Join(subsystemPath, "namespaces", "1")
	portPath := filepath.Join(nvmetPath, "ports", kernelPortID)
	requiredValues := map[string]string{
		filepath.Join(subsystemPath, "attr_allow_any_host"): "0",
		filepath.Join(portPath, "addr_adrfam"):              addressFamily,
		filepath.Join(portPath, "addr_trtype"):              "rdma",
		filepath.Join(portPath, "addr_trsvcid"):             strconv.Itoa(portalPort),
		filepath.Join(portPath, "addr_traddr"):              portalIP,
	}
	for path, expected := range requiredValues {
		actual, err := configValue(path)
		if err != nil {
			return fmt.Errorf("read kernel export state %s: %w", path, err)
		}
		if actual != expected {
			return fmt.Errorf("kernel export state %s is %q, want %q", path, actual, expected)
		}
	}
	namespaces, err := os.ReadDir(filepath.Join(subsystemPath, "namespaces"))
	if err != nil {
		return fmt.Errorf("list kernel export namespaces: %w", err)
	}
	linkPath := filepath.Join(portPath, "subsystems", nqn)
	_, linkErr := os.Lstat(linkPath)
	disconnected := allowDisconnected && os.IsNotExist(linkErr)
	if disconnected && len(namespaces) == 0 {
		return nil // interrupted subsystem removal
	}
	if len(namespaces) != 1 || namespaces[0].Name() != "1" || !configValueMatches(filepath.Join(namespacePath, "device_path"), blockPath) {
		return fmt.Errorf("kernel subsystem %s must expose only namespace 1 on %s", nqn, blockPath)
	}
	enabled, err := configValue(filepath.Join(namespacePath, "enable"))
	if err != nil || (enabled != "1" && (!disconnected || enabled != "0")) {
		return fmt.Errorf("kernel namespace state unverified on %s", nqn)
	}
	if disconnected {
		return nil
	}
	if !kernelLinkMatches(linkPath, subsystemPath) {
		return fmt.Errorf("kernel subsystem %s is not linked to port %s", nqn, kernelPortID)
	}
	return nil
}

func (k *KernelBackend) ExportVolume(
	ctx context.Context,
	volumeName, blockPath, portalIP string,
	portalPort int,
	options map[string]string,
) (string, error) {
	nqn := volumeidentity.NQN(volumeName)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := storageoptions.Validate(k.Name(), options); err != nil {
		return "", err
	}
	if _, err := kernelAddressFamily(portalIP); err != nil {
		return "", err
	}
	if portalPort < 1 || portalPort > 65535 {
		return "", fmt.Errorf("kernel NVMe-oF portal port %d is invalid", portalPort)
	}
	if strings.TrimSpace(blockPath) == "" {
		return "", fmt.Errorf("kernel NVMe-oF block path is empty")
	}
	if err := ensureKernelConfigFS(ctx); err != nil {
		return "", err
	}
	klog.InfoS("Ensuring kernel NVMe-oF target export", "blockPath", blockPath, "nqn", nqn, "portalIP", portalIP, "portalPort", portalPort)

	subsystemPath := filepath.Join(nvmetPath, "subsystems", nqn)
	if _, err := os.Lstat(subsystemPath); err == nil && k.id.VolumeName != "" {
		host, err := kernelAuthorizedHost(subsystemPath)
		if err != nil {
			return "", err
		}
		if host != "" && host != k.authorizedHost {
			return "", fmt.Errorf("unexpected kernel host on %s", nqn)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(subsystemPath, "allowed_hosts"), 0755); err != nil {
		return "", fmt.Errorf("create kernel target subsystem %s: %w", nqn, err)
	}
	if err := os.WriteFile(filepath.Join(subsystemPath, "attr_allow_any_host"), []byte("0"), 0644); err != nil {
		return "", fmt.Errorf("disable unrestricted host access: %w", err)
	}
	linkPath := filepath.Join(nvmetPath, "ports", kernelPortID, "subsystems", nqn)
	if err := ensureKernelNamespace(subsystemPath, linkPath, blockPath); err != nil {
		return "", err
	}
	if err := ensureKernelPort(portalIP, portalPort); err != nil {
		return "", err
	}
	if err := ensureKernelSubsystemLink(linkPath, subsystemPath); err != nil {
		return "", err
	}
	if err := k.CheckExport(ctx, nqn, blockPath, portalIP, portalPort, options); err != nil {
		return "", fmt.Errorf("verify repaired kernel export %s: %w", nqn, err)
	}
	return nqn, nil
}

func kernelAuthorizedHost(subsystem string) (string, error) {
	if !configValueMatches(filepath.Join(subsystem, "attr_allow_any_host"), "0") {
		return "", fmt.Errorf("unverified kernel host policy on %s", subsystem)
	}
	hosts := filepath.Join(subsystem, "allowed_hosts")
	entries, err := os.ReadDir(hosts)
	if err != nil || len(entries) == 0 {
		return "", err
	}
	name := entries[0].Name()
	target := filepath.Join(nvmetPath, "hosts", name)
	info, err := os.Lstat(target)
	if len(entries) != 1 || err != nil || !info.IsDir() || !kernelLinkMatches(filepath.Join(hosts, name), target) {
		return "", fmt.Errorf("unexpected kernel ACL on %s", subsystem)
	}
	return name, nil
}

func (k *KernelBackend) ReconcileHostAccess(ctx context.Context, nqn, hostNQN string) error {
	if nqn != volumeidentity.NQN(k.id.VolumeName) || k.id.VolumeName == "" {
		return fmt.Errorf("missing kernel allocation for %s", nqn)
	}
	check := func() error { return k.CheckExport(ctx, nqn, k.id.BackendVolumeID, k.portalIP, k.portalPort, nil) }
	if err := check(); err != nil {
		return err
	}
	subsystem := filepath.Join(nvmetPath, "subsystems", nqn)
	host, err := kernelAuthorizedHost(subsystem)
	if err != nil {
		return err
	}
	if host == hostNQN {
		return nil
	}
	if host != "" {
		return fmt.Errorf("kernel target %s has a different owner", nqn)
	}

	// Configfs does not enumerate live controllers. Never grant on an old
	// subsystem, even with an empty ACL. Disable and remove its namespace
	// and retire the subsystem before exposing the verified mapping anew.
	if err := k.UnexportVolume(ctx, nqn); err != nil {
		return err
	}
	if _, err := k.ExportVolume(ctx, k.id.VolumeName, k.id.BackendVolumeID, k.portalIP, k.portalPort, nil); err != nil {
		return err
	}
	if host, err := kernelAuthorizedHost(subsystem); err != nil || host != "" {
		return fmt.Errorf("could not verify closed kernel target %s: %v", nqn, err)
	}
	hostPath := filepath.Join(nvmetPath, "hosts", hostNQN)
	if err := os.Mkdir(hostPath, 0755); err != nil && !os.IsExist(err) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Symlink(hostPath, filepath.Join(subsystem, "allowed_hosts", hostNQN)); err != nil {
		return err
	}
	if host, err := kernelAuthorizedHost(subsystem); err != nil || host != hostNQN {
		return fmt.Errorf("could not verify exclusive kernel access on %s: %v", nqn, err)
	}
	return check()
}

func (k *KernelBackend) UnexportVolume(ctx context.Context, nqn string) error {
	klog.InfoS("Unexporting kernel NVMe-oF target", "nqn", nqn)
	if err := ctx.Err(); err != nil {
		return err
	}
	subsysPath := filepath.Join(nvmetPath, "subsystems", nqn)
	linkPath := filepath.Join(nvmetPath, "ports", kernelPortID, "subsystems", nqn)
	if _, err := os.Lstat(subsysPath); os.IsNotExist(err) {
		return verifyKernelExportAbsent(subsysPath, linkPath)
	} else if err != nil {
		return fmt.Errorf("inspect kernel target subsystem before unexport: %w", err)
	}
	// Teardown must never re-link a disconnected subsystem or silently
	// discard an unexpected host. Detach must have closed access first.
	unrestricted, err := configValue(filepath.Join(subsysPath, "attr_allow_any_host"))
	if err != nil {
		return err
	}
	hosts, err := os.ReadDir(filepath.Join(subsysPath, "allowed_hosts"))
	if err != nil {
		return err
	}
	if unrestricted != "0" || len(hosts) != 0 {
		return fmt.Errorf("kernel target %s still permits access", nqn)
	}

	// Remove link
	if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove port symlink: %w", err)
	}

	nsPath := filepath.Join(subsysPath, "namespaces", "1")

	// Disable and remove namespace
	if err := os.WriteFile(filepath.Join(nsPath, "enable"), []byte("0"), 0644); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to disable namespace: %w", err)
	}

	if err := removeKernelGroup(nsPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove namespace: %w", err)
	}

	// Remove subsystem
	if err := removeKernelGroup(subsysPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove subsystem: %w", err)
	}

	return verifyKernelExportAbsent(subsysPath, linkPath)
}

func verifyKernelExportAbsent(subsystem, link string) error {
	// A missing configfs mount is not proof that the target is gone.
	if _, err := os.ReadDir(filepath.Dir(subsystem)); err != nil {
		return err
	}
	for _, path := range []string{subsystem, link} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return fmt.Errorf("cannot verify absence of kernel target path %s: %v", path, err)
		}
	}
	return nil
}
