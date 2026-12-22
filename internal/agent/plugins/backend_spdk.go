package plugins

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"distort/internal/volumeidentity"

	"distort/internal/storageoptions"
)

// The registry holds an unbound backend. Each reconciliation gets its own
// immutable copy so concurrent exports never share allocation credentials.
type SPDKBackend struct {
	id             VolumeIdentity
	portalIP       string
	portalPort     int
	authorizedHost string
}

func (s *SPDKBackend) ForAllocation(id VolumeIdentity, ip string, port int, host string) *SPDKBackend {
	return &SPDKBackend{id: id, portalIP: ip, portalPort: port, authorizedHost: host}
}

// ErrBindingUncertain means the operation may have changed the driver or
// attached a controller. Require inspection before attempting another bind.
var ErrBindingUncertain = errors.New("SPDK controller transition uncertain")

var spdkSetupExecutable = "/opt/spdk/scripts/setup.sh"
var deviceSetupMu sync.Mutex
var spdkStartMu sync.Mutex
var spdkTransportMu sync.Mutex
var spdkTargetExecutable = "nvmf_tgt"
var prepareSPDKProcess = raiseMemlockLimit
var inspectSPDKProcess = inspectRunningSPDKProcess
var spdkManagedExit chan error

func init() {
	RegisterTargetBackend(&SPDKBackend{})
}

func (s *SPDKBackend) Name() string {
	return "spdk"
}

type spdkProcessState struct {
	running  bool
	coreMask string
}

func canonicalSPDKCoreMask(coreMask string) (string, error) {
	if coreMask == "" {
		coreMask = "0x1"
	}
	if err := storageoptions.ValidateSPDKCoreMask(coreMask); err != nil {
		return "", err
	}
	value, ok := new(big.Int).SetString(coreMask[2:], 16)
	if !ok {
		return "", fmt.Errorf("parse %s %q", storageoptions.SPDKCoreMaskOption, coreMask)
	}
	return "0x" + value.Text(16), nil
}

func inspectRunningSPDKProcess() (spdkProcessState, error) {
	output, err := exec.Command("pidof", "nvmf_tgt").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return spdkProcessState{}, nil
		}
		return spdkProcessState{}, fmt.Errorf("inspect running nvmf_tgt process: %w", err)
	}
	pids := strings.Fields(string(output))
	if len(pids) != 1 {
		return spdkProcessState{}, fmt.Errorf("expected one running nvmf_tgt process, found %d", len(pids))
	}
	commandLine, err := os.ReadFile(filepath.Join("/proc", pids[0], "cmdline"))
	if err != nil {
		return spdkProcessState{}, fmt.Errorf("read nvmf_tgt process %s command line: %w", pids[0], err)
	}
	args := strings.Split(strings.TrimRight(string(commandLine), "\x00"), "\x00")
	for index, arg := range args {
		var mask string
		switch {
		case arg == "-m" || arg == "--cpumask":
			if index+1 >= len(args) {
				return spdkProcessState{}, fmt.Errorf("nvmf_tgt process %s has %s without a value", pids[0], arg)
			}
			mask = args[index+1]
		case strings.HasPrefix(arg, "--cpumask="):
			mask = strings.TrimPrefix(arg, "--cpumask=")
		default:
			continue
		}
		canonical, err := canonicalSPDKCoreMask(mask)
		if err != nil {
			return spdkProcessState{}, fmt.Errorf("nvmf_tgt process %s has invalid core mask: %w", pids[0], err)
		}
		return spdkProcessState{running: true, coreMask: canonical}, nil
	}
	return spdkProcessState{}, fmt.Errorf("running nvmf_tgt process %s has no verifiable core mask", pids[0])
}

func stopManagedSPDKProcess(cmd *exec.Cmd, exit <-chan error) error {
	var failures []error
	if cmd.Process != nil {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			failures = append(failures, fmt.Errorf("kill nvmf_tgt after initialization failure: %w", err))
		}
	}
	select {
	case <-exit:
	case <-time.After(5 * time.Second):
		failures = append(failures, errors.New("timed out reaping nvmf_tgt after initialization failure"))
	}
	if spdkManagedExit == exit {
		spdkManagedExit = nil
	}
	return errors.Join(failures...)
}

// EnsureSPDKRunning starts nvmf_tgt when needed and waits until its JSON-RPC
// service is usable. The requested core mask is node-global and must match the
// command line of an already running process.
func EnsureSPDKRunning(ctx context.Context, coreMask string) error {
	spdkStartMu.Lock()
	defer spdkStartMu.Unlock()
	requestedMask, err := canonicalSPDKCoreMask(coreMask)
	if err != nil {
		return err
	}
	if spdkManagedExit != nil {
		select {
		case err := <-spdkManagedExit:
			if err != nil {
				klog.ErrorS(err, "Managed nvmf_tgt process exited")
			}
			spdkManagedExit = nil
		default:
		}
	}

	process, err := inspectSPDKProcess()
	if err != nil {
		return err
	}
	if process.running {
		if process.coreMask != requestedMask {
			return fmt.Errorf("running nvmf_tgt uses core mask %s, requested %s", process.coreMask, requestedMask)
		}
		return waitForSPDKRPC(ctx)
	}

	{
		klog.InfoS("Starting SPDK NVMe-oF target daemon")
		iobufArgs, configureIobufPools, err := spdkIobufPoolArgs()
		if err != nil {
			return err
		}
		args := []string{"-m", requestedMask}
		if configureIobufPools {
			args = append(args, "--wait-for-rpc")
		}
		if err := prepareSPDKProcess(); err != nil {
			return fmt.Errorf("prepare nvmf_tgt process limits: %w", err)
		}
		cmd := exec.Command(spdkTargetExecutable, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("failed to start nvmf_tgt: %v", err)
		}
		spdkManagedExit = make(chan error, 1)
		exit := spdkManagedExit
		go func(result chan<- error) { result <- cmd.Wait() }(exit)
		fail := func(initializationErr error) error {
			cleanupErr := stopManagedSPDKProcess(cmd, exit)
			return errors.Join(initializationErr, cleanupErr)
		}

		if configureIobufPools {
			if err := waitForSPDKRPC(ctx); err != nil {
				return fail(err)
			}
			if err := CallSPDKRPCContext(ctx, "iobuf_set_options", nil, iobufArgs...); err != nil {
				return fail(fmt.Errorf("failed to configure SPDK iobuf pools: %w", err))
			}
			if err := CallSPDKRPCContext(ctx, "framework_start_init", nil); err != nil {
				return fail(fmt.Errorf("failed to start SPDK framework initialization: %w", err))
			}
			if err := CallSPDKRPCContext(ctx, "framework_wait_init", nil); err != nil {
				return fail(fmt.Errorf("SPDK framework initialization failed: %w", err))
			}
		}
		if err := waitForSPDKRPC(ctx); err != nil {
			return fail(err)
		}
	}
	return nil
}

func raiseMemlockLimit() error {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err != nil {
		return err
	}
	if limit.Cur == limit.Max {
		return nil
	}
	limit.Cur = limit.Max
	return unix.Setrlimit(unix.RLIMIT_MEMLOCK, &limit)
}

func waitForSPDKRPC(ctx context.Context) error {
	var lastErr error
	for attempt := 1; attempt <= 30; attempt++ {
		var methods []string
		if err := CallSPDKRPCContext(ctx, "rpc_get_methods", &methods); err == nil {
			return nil
		} else {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for nvmf_tgt JSON-RPC readiness: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("nvmf_tgt JSON-RPC was not ready after 30 seconds: %w", lastErr)
}

func spdkIobufPoolArgs() ([]string, bool, error) {
	small := os.Getenv("SPDK_IOBUF_SMALL_POOL_COUNT")
	large := os.Getenv("SPDK_IOBUF_LARGE_POOL_COUNT")
	if small == "" && large == "" {
		return nil, false, nil
	}
	if small == "" || large == "" {
		return nil, false, fmt.Errorf("SPDK_IOBUF_SMALL_POOL_COUNT and SPDK_IOBUF_LARGE_POOL_COUNT must be set together")
	}
	for name, value := range map[string]string{
		"SPDK_IOBUF_SMALL_POOL_COUNT": small,
		"SPDK_IOBUF_LARGE_POOL_COUNT": large,
	} {
		parsed, err := strconv.ParseUint(value, 10, 64)
		if err != nil || parsed == 0 {
			return nil, false, fmt.Errorf("%s must be a positive integer, got %q", name, value)
		}
	}
	return []string{"--small-pool-count", small, "--large-pool-count", large}, true, nil
}

func (s *SPDKBackend) SetupDevice(ctx context.Context, binding DeviceBinding, options map[string]string) error {
	if err := storageoptions.Validate(s.Name(), options); err != nil {
		return err
	}
	if binding.Recheck == nil {
		return fmt.Errorf("SPDK setup requires a verified controller")
	}
	if err := EnsureSPDKRunning(ctx, options[storageoptions.SPDKCoreMaskOption]); err != nil {
		return err
	}
	deviceSetupMu.Lock()
	defer deviceSetupMu.Unlock()
	attached, err := isNVMeControllerAttached(ctx, binding.Name)
	if err != nil {
		return fmt.Errorf("inspect SPDK attachment: %w", err)
	}
	if attached && !binding.Userspace {
		return fmt.Errorf("SPDK controller %q conflicts with kernel inventory", binding.Name)
	}
	if err := binding.Recheck(); err != nil {
		return err
	}
	if attached {
		return nil
	}
	if !binding.Userspace {
		klog.InfoS("Binding verified NVMe controller to SPDK", "device", binding.Name, "pciAddress", binding.PCIAddress)
		cmd := exec.CommandContext(ctx, spdkSetupExecutable)
		for _, env := range cmd.Environ() {
			if !strings.HasPrefix(env, "FORCE=") && !strings.HasPrefix(env, "PCI_ALLOWED=") {
				cmd.Env = append(cmd.Env, env)
			}
		}
		cmd.Env = append(cmd.Env, "PCI_ALLOWED="+binding.PCIAddress)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%w: bind PCI %s to SPDK: %w, output: %s", ErrBindingUncertain, binding.PCIAddress, err, out)
		}
	}
	// After a target restart an already userspace-bound controller only
	// needs reattachment. Never issue setup.sh in that case.
	klog.InfoS("Attaching NVMe controller to SPDK", "device", binding.Name, "pciAddress", binding.PCIAddress)
	if err := CallSPDKRPCContext(ctx, "bdev_nvme_attach_controller", nil, "-b", binding.Name, "-t", "PCIe", "-a", binding.PCIAddress); err != nil {
		return fmt.Errorf("%w: attach NVMe %s to SPDK: %w", ErrBindingUncertain, binding.PCIAddress, err)
	}
	return nil
}

func isNVMeControllerAttached(ctx context.Context, deviceName string) (bool, error) {
	var controllers []struct {
		Name string `json:"name"`
	}
	if err := CallSPDKRPCContext(ctx, "bdev_nvme_get_controllers", &controllers); err != nil {
		return false, err
	}
	if controllers == nil {
		return false, fmt.Errorf("missing SPDK controller inventory")
	}
	found := false
	for _, controller := range controllers {
		if controller.Name == "" || (controller.Name == deviceName && found) {
			return false, fmt.Errorf("incomplete or ambiguous SPDK controller inventory for %s", deviceName)
		}
		if controller.Name == deviceName {
			found = true
		}
	}
	return found, nil
}

func EnsureNVMeTransport(ctx context.Context) error {
	spdkTransportMu.Lock()
	defer spdkTransportMu.Unlock()

	args, err := spdkNVMfTransportArgs()
	if err != nil {
		return err
	}

	var transports []struct {
		Trtype string `json:"trtype"`
	}
	if err := CallSPDKRPCContext(ctx, "nvmf_get_transports", &transports); err != nil {
		return fmt.Errorf("failed to list SPDK NVMe-oF transports: %w", err)
	}
	for _, transport := range transports {
		if strings.EqualFold(transport.Trtype, "RDMA") {
			return nil
		}
	}

	if err := CallSPDKRPCContext(ctx, "nvmf_create_transport", nil, args...); err != nil {
		return fmt.Errorf("failed to create SPDK RDMA transport: %w", err)
	}
	return nil
}

func spdkNVMfTransportArgs() ([]string, error) {
	args := []string{"-t", "RDMA", "-u", "8192", "-i", "131072", "-c", "8192"}
	maxSRQDepth := os.Getenv("SPDK_NVMF_MAX_SRQ_DEPTH")
	if maxSRQDepth == "" {
		return args, nil
	}
	parsed, err := strconv.ParseUint(maxSRQDepth, 10, 32)
	if err != nil || parsed == 0 {
		return nil, fmt.Errorf("SPDK_NVMF_MAX_SRQ_DEPTH must be a positive integer, got %q", maxSRQDepth)
	}
	return append(args, "-s", maxSRQDepth), nil
}

type spdkSubsystem struct {
	NQN          string `json:"nqn"`
	AllowAnyHost *bool  `json:"allow_any_host"`
	Hosts        []struct {
		NQN string `json:"nqn"`
	} `json:"hosts"`
	Namespaces []struct {
		NSID     uint32 `json:"nsid"`
		Name     string `json:"name"`
		BdevName string `json:"bdev_name"`
	} `json:"namespaces"`
	ListenAddresses []struct {
		Trtype  string `json:"trtype"`
		Traddr  string `json:"traddr"`
		Trsvcid string `json:"trsvcid"`
	} `json:"listen_addresses"`
}

func (sub *spdkSubsystem) permitsOnly(host string) bool {
	return !*sub.AllowAnyHost && ((host == "" && len(sub.Hosts) == 0) ||
		(host != "" && len(sub.Hosts) == 1 && sub.Hosts[0].NQN == host))
}

func findSubsystem(ctx context.Context, nqn string) (*spdkSubsystem, error) {
	var subsystems []spdkSubsystem
	if err := CallSPDKRPCContext(ctx, "nvmf_get_subsystems", &subsystems); err != nil {
		return nil, err
	}
	if subsystems == nil {
		return nil, fmt.Errorf("missing SPDK subsystem inventory")
	}
	var found *spdkSubsystem
	for i := range subsystems {
		sub := &subsystems[i]
		if sub.NQN == "" {
			return nil, fmt.Errorf("missing SPDK subsystem NQN")
		}
		if sub.NQN != nqn {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("ambiguous SPDK subsystem %s", nqn)
		}
		if sub.AllowAnyHost == nil || sub.Hosts == nil || sub.Namespaces == nil || sub.ListenAddresses == nil {
			return nil, fmt.Errorf("incomplete SPDK subsystem %s", nqn)
		}
		for _, host := range sub.Hosts {
			if host.NQN == "" {
				return nil, fmt.Errorf("missing host identity for %s", nqn)
			}
		}
		found = sub
	}
	return found, nil
}

var (
	errSubsystemMissing = errors.New("SPDK subsystem missing")
	errListenerMissing  = errors.New("SPDK listener missing")
	// ErrHostPolicy requires a fresh attachment lookup and ACL reconciliation,
	// never subsystem replacement.
	ErrHostPolicy = errors.New("SPDK host access requires verification")
)

func verifyExportBdev(ctx context.Context, id VolumeIdentity) error {
	bdevs, err := listSPDKBdevs(ctx)
	if err != nil {
		return &ExportObservationError{Err: err}
	}
	for _, candidate := range bdevs {
		if candidate.Name == "" {
			return &ExportObservationError{Err: fmt.Errorf("SPDK bdev inventory contains an unnamed entry")}
		}
		if slices.Contains(candidate.Aliases, id.VolumeUUID) {
			return fmt.Errorf("SPDK lvol UUID %s is also an alias", id.VolumeUUID)
		}
	}
	b, err := findCreatedLvol(bdevs, id.BackendVolumeID, id.VolumeUUID)
	if err != nil {
		return err
	}
	lvol := b.DriverSpecific.Lvol
	size, err := spdkBdevCapacity(b)
	if err != nil || size != id.CapacityBytes || b.UUID != id.VolumeUUID || b.Name != id.VolumeUUID ||
		!slices.Contains(b.Aliases, id.BackendVolumeID) || lvol == nil || lvol.LvolStoreUUID != id.VolumeStoreUUID || lvol.BaseBdev != id.BaseBdev {
		return fmt.Errorf("SPDK bdev does not match recorded allocation %s", id.BackendVolumeID)
	}
	return nil
}

// inspectExport checks the full inventory even before creating a missing
// subsystem. A filtered alias lookup cannot detect a second claimant.
func (s *SPDKBackend) inspectExport(ctx context.Context, nqn string) (*spdkSubsystem, error) {
	id := s.id
	if err := id.ValidateAllocation(true, id.VolumeName, id.CapacityBytes); err != nil {
		return nil, err
	}
	if nqn != volumeidentity.NQN(id.VolumeName) || s.portalIP == "" || s.portalPort <= 0 || s.portalPort > 65535 {
		return nil, fmt.Errorf("invalid SPDK export identity for %s", nqn)
	}
	sub, err := findSubsystem(ctx, nqn)
	if err != nil {
		return nil, &ExportObservationError{Err: err}
	}
	if err := verifyExportBdev(ctx, id); err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, errSubsystemMissing
	}
	return s.validateSubsystem(sub)
}

func (s *SPDKBackend) validateSubsystem(sub *spdkSubsystem) (*spdkSubsystem, error) {
	nqn, id := sub.NQN, s.id
	if len(sub.Namespaces) != 1 {
		return nil, fmt.Errorf("SPDK subsystem %s must expose exactly one namespace", nqn)
	}
	ns := sub.Namespaces[0]
	if ns.NSID != 1 || ns.BdevName != id.VolumeUUID || (ns.Name != "" && ns.Name != id.VolumeUUID) {
		return nil, fmt.Errorf("SPDK subsystem %s must map NSID 1 to %s", nqn, id.VolumeUUID)
	}
	if len(sub.ListenAddresses) == 0 && sub.permitsOnly("") {
		return nil, errListenerMissing
	}
	if len(sub.ListenAddresses) != 1 {
		return nil, fmt.Errorf("expected a single RDMA listener for %s", nqn)
	}
	listener := sub.ListenAddresses[0]
	if !strings.EqualFold(listener.Trtype, "RDMA") || listener.Traddr != s.portalIP || listener.Trsvcid != strconv.Itoa(s.portalPort) {
		return nil, fmt.Errorf("unexpected SPDK listener for %s", nqn)
	}
	return sub, nil
}

func (s *SPDKBackend) checkTarget(ctx context.Context, nqn, blockPath, ip string, port int, options map[string]string) (*spdkSubsystem, error) {
	if blockPath != s.id.BackendVolumeID || ip != s.portalIP || port != s.portalPort {
		return nil, fmt.Errorf("SPDK target does not match allocation")
	}
	if err := EnsureSPDKRunning(ctx, options[storageoptions.SPDKCoreMaskOption]); err != nil {
		return nil, &ExportObservationError{Err: err}
	}
	return s.inspectExport(ctx, nqn)
}

func (s *SPDKBackend) CheckExport(ctx context.Context, nqn, blockPath, ip string, port int, options map[string]string) error {
	sub, err := s.checkTarget(ctx, nqn, blockPath, ip, port, options)
	if err != nil {
		return err
	}
	if !sub.permitsOnly(s.authorizedHost) {
		return ErrHostPolicy
	}
	return nil
}

func (s *SPDKBackend) ExportVolume(ctx context.Context, name, blockPath, ip string, port int, options map[string]string) (string, error) {
	nqn := volumeidentity.NQN(name)
	sub, err := s.checkTarget(ctx, nqn, blockPath, ip, port, options)
	if errors.Is(err, errSubsystemMissing) {
		if err := EnsureNVMeTransport(ctx); err != nil {
			return "", err
		}
		if err := CallSPDKRPCContext(ctx, "nvmf_create_subsystem", nil, nqn, "-s", "distort"); err != nil {
			return "", err
		}
		// A lost response does not establish ownership of a later subsystem
		// at the same NQN. Leave partial state for inspection, never delete it.
		if err := CallSPDKRPCContext(ctx, "nvmf_subsystem_add_ns", nil, nqn, s.id.VolumeUUID, "-n", "1"); err != nil {
			return "", err
		}
		sub, err = s.inspectExport(ctx, nqn)
	}
	if errors.Is(err, errListenerMissing) {
		if err := CallSPDKRPCContext(ctx, "nvmf_subsystem_add_listener", nil, nqn, "-t", "RDMA", "-a", ip, "-s", strconv.Itoa(port)); err != nil {
			return "", err
		}
		sub, err = s.inspectExport(ctx, nqn)
	}
	if err != nil {
		return "", err
	}
	if !sub.permitsOnly("") && !sub.permitsOnly(s.authorizedHost) {
		return "", ErrHostPolicy
	}
	return nqn, nil
}

// A closed ACL only excludes new connections. Account for controllers and
// their queue pairs separately, including on retries after a lost reply.
func verifySPDKSessions(ctx context.Context, nqn, host string) error {
	var controllers []struct {
		ID   uint16 `json:"cntlid"`
		Host string `json:"hostnqn"`
	}
	if err := CallSPDKRPCContext(ctx, "nvmf_subsystem_get_controllers", &controllers, nqn); err != nil {
		return err
	}
	if controllers == nil {
		return fmt.Errorf("missing SPDK controller inventory for %s", nqn)
	}
	ids := make(map[uint16]bool, len(controllers))
	for _, c := range controllers {
		if host == "" || c.Host != host || c.ID == 0 || ids[c.ID] {
			return fmt.Errorf("unverified controller %d on %s", c.ID, nqn)
		}
		ids[c.ID] = true
	}
	var queues []struct {
		ID uint16 `json:"cntlid"`
	}
	if err := CallSPDKRPCContext(ctx, "nvmf_subsystem_get_qpairs", &queues, nqn); err != nil {
		return err
	}
	if queues == nil {
		return fmt.Errorf("missing SPDK queue inventory for %s", nqn)
	}
	for _, q := range queues {
		if !ids[q.ID] {
			return fmt.Errorf("unverified queue for controller %d on %s", q.ID, nqn)
		}
	}
	return nil
}

func (s *SPDKBackend) ReconcileHostAccess(ctx context.Context, nqn, hostNQN string) error {
	current, err := s.inspectExport(ctx, nqn)
	if err != nil {
		return err
	}
	if current.permitsOnly(hostNQN) {
		return verifySPDKSessions(ctx, nqn, hostNQN)
	}
	// Only the deleting attachment can revoke an existing grant.
	if !current.permitsOnly("") {
		return ErrHostPolicy
	}
	if err := verifySPDKSessions(ctx, nqn, ""); err != nil {
		return err
	}
	if err := CallSPDKRPCContext(ctx, "nvmf_subsystem_add_host", nil, nqn, hostNQN); err != nil {
		return err
	}
	current, err = s.inspectExport(ctx, nqn)
	if err != nil {
		return err
	}
	if !current.permitsOnly(hostNQN) {
		return fmt.Errorf("could not verify exclusive SPDK host access for %s", nqn)
	}
	return verifySPDKSessions(ctx, nqn, hostNQN)
}

// OpenForCleanup may start the daemon and reattach an already verified
// userspace controller. It cannot change drivers, create storage or export.
func (s *SPDKBackend) OpenForCleanup(ctx context.Context, binding DeviceBinding, options map[string]string, id VolumeIdentity) error {
	if !binding.Userspace || binding.Name+"n1" != id.BaseBdev || id.VolumeStoreName != "lvs_"+id.BaseBdev {
		return fmt.Errorf("SPDK cleanup requires the original userspace namespace")
	}
	if err := id.ValidateAllocation(true, id.VolumeName, id.CapacityBytes); err != nil {
		return err
	}
	if err := s.SetupDevice(ctx, binding, options); err != nil {
		return fmt.Errorf("recover SPDK controller for cleanup: %w", err)
	}
	_, err := cleanupLvol(ctx, id)
	return err
}

// UnexportVolume requires the original allocation and closed access. A
// missing export is safe only when the backing store was positively loaded.
func (s *SPDKBackend) UnexportVolume(ctx context.Context, nqn string) error {
	if nqn != volumeidentity.NQN(s.id.VolumeName) {
		return fmt.Errorf("unexpected SPDK cleanup NQN %s", nqn)
	}
	lvol, err := cleanupLvol(ctx, s.id)
	if err != nil {
		return err
	}
	sub, err := findSubsystem(ctx, nqn)
	if err != nil || sub == nil {
		return err
	}
	if lvol == nil || !sub.permitsOnly("") {
		return fmt.Errorf("SPDK target %s has unverified storage or active access", nqn)
	}
	if _, err := s.validateSubsystem(sub); err != nil && !errors.Is(err, errListenerMissing) {
		return err
	}
	if err := verifySPDKSessions(ctx, nqn, ""); err != nil {
		return err
	}
	deleteErr := CallSPDKRPCContext(ctx, "nvmf_delete_subsystem", nil, nqn)
	if err := verifySubsystemAbsent(ctx, nqn); err != nil {
		return errors.Join(err, deleteErr)
	}
	return nil
}

func verifySubsystemAbsent(ctx context.Context, nqn string) error {
	sub, err := findSubsystem(ctx, nqn)
	if err != nil {
		return fmt.Errorf("verify SPDK subsystem %s absence: %w", nqn, err)
	}
	if sub != nil {
		return fmt.Errorf("SPDK subsystem %s still exists after deletion", nqn)
	}
	return nil
}

func (s *SPDKBackend) VerifyCleanup(ctx context.Context, id VolumeIdentity) error {
	if err := verifySubsystemAbsent(ctx, volumeidentity.NQN(id.VolumeName)); err != nil {
		return err
	}
	lvol, err := cleanupLvol(ctx, id)
	if err != nil {
		return err
	}
	if lvol != nil {
		return fmt.Errorf("SPDK lvol %s remains in store %s", id.VolumeUUID, id.VolumeStoreUUID)
	}
	return nil
}
