package plugins

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// Port 1 is node-wide, even when two reconciles hold different device
// locks. Only the winner of mkdir may write its attributes. No existing
// listener is ever rewritten, including after interrupted initialization.
type kernelPort struct {
	path  string
	attrs [4]struct{ name, value string }
}

func targetPort(ip string, port int) (kernelPort, error) {
	family, err := kernelAddressFamily(ip)
	if err != nil {
		return kernelPort{}, err
	}
	if port < 1 || port > 65535 {
		return kernelPort{}, fmt.Errorf("kernel NVMe-oF portal port %d is invalid", port)
	}
	return kernelPort{
		path: filepath.Join(nvmetPath, "ports", kernelPortID),
		attrs: [4]struct{ name, value string }{
			{"addr_adrfam", family}, {"addr_trtype", "rdma"},
			{"addr_trsvcid", strconv.Itoa(port)}, {"addr_traddr", ip},
		},
	}, nil
}

func (p kernelPort) verify() error {
	for _, path := range []string{p.path, filepath.Join(p.path, "subsystems")} {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect kernel port directory: %w", err)
		}
		if !info.IsDir() {
			return fmt.Errorf("unexpected kernel port directory %s", path)
		}
	}
	for _, attr := range p.attrs {
		path := filepath.Join(p.path, attr.name)
		value, err := configValue(path)
		if err != nil {
			return fmt.Errorf("inspect kernel port attribute %s: %w", path, err)
		}
		if value != attr.value {
			return fmt.Errorf("kernel port conflict at %s: found %q, expected %q, refusing listener change", path, value, attr.value)
		}
	}
	return nil
}

func (p kernelPort) ensure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0755); err != nil {
		return err
	}
	if err := os.Mkdir(p.path, 0755); err != nil {
		if !os.IsExist(err) {
			return fmt.Errorf("create kernel port: %w", err)
		}
		return p.verify()
	}
	// Configfs supplies the subsystems directory when creating the group.
	if err := os.MkdirAll(filepath.Join(p.path, "subsystems"), 0755); err != nil {
		return err
	}
	for _, attr := range p.attrs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(p.path, attr.name), []byte(attr.value), 0644); err != nil {
			return fmt.Errorf("initialize kernel port %s: %w", attr.name, err)
		}
	}
	return p.verify()
}

// Before adding or repairing a link, check every other linked subsystem
// against the provider's recorded allocations. A DISTORT prefix alone is
// insufficient. A healthy export and explicit detach need no peer lookup.
func (k *KernelBackend) checkPortLinks(ctx context.Context, port kernelPort, nqn string) error {
	dir := filepath.Join(port.path, "subsystems")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list kernel port links: %w", err)
	}
	var peers map[string]string
	for _, entry := range entries {
		name := entry.Name()
		subsystem := filepath.Join(nvmetPath, "subsystems", name)
		if !kernelLinkMatches(filepath.Join(dir, name), subsystem) {
			return fmt.Errorf("unexpected kernel port link for %s", name)
		}
		if name == nqn {
			continue
		}
		if peers == nil && k.ListPortPeers != nil {
			peers, err = k.ListPortPeers(ctx)
			if err != nil {
				return fmt.Errorf("verify kernel port owners: %w", err)
			}
		}
		if peers[name] == "" || !configValueMatches(filepath.Join(subsystem, "namespaces", "1", "device_path"), peers[name]) {
			return fmt.Errorf("unverified subsystem %s on kernel port %s", name, kernelPortID)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The API read can block. Check the endpoint again before mutation.
	return port.verify()
}

// An absent link is safe to retry. Never replace or delete an unknown one.
func kernelLinkPresent(link, subsystem string) (bool, error) {
	if _, err := os.Lstat(link); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if !kernelLinkMatches(link, subsystem) {
		return false, fmt.Errorf("kernel port link %s does not point to %s", link, subsystem)
	}
	return true, nil
}

func unlinkKernelSubsystem(link, subsystem string) error {
	if present, err := kernelLinkPresent(link, subsystem); err != nil || !present {
		return err
	}
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
