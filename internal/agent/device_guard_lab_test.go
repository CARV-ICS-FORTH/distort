//go:build linux && p001lab

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	storagev1alpha1 "distort/api/v1alpha1"
)

// Run only via vagrant/test-device-guard.sh in the deployed lab agent.
// This probe does not set up storage or change drivers, even on failure.
func TestF42Lab(t *testing.T) {
	const serial = "SN-distort-worker-2"
	mode := os.Getenv("DISTORT_GUARD_CASE")
	if os.Getenv("NODE_NAME") != "distort-worker-2" || mode == "" {
		t.Fatal("run via the guarded Vagrant lab wrapper")
	}
	entries, err := os.ReadDir(sysClassNVMe)
	if err != nil {
		t.Fatal(err)
	}
	var controller string
	for _, entry := range entries {
		value, err := readAttribute(filepath.Join(sysClassNVMe, entry.Name(), "serial"))
		if err == nil && value == serial {
			if controller != "" {
				t.Fatal("duplicate virtual serial")
			}
			controller = entry.Name()
		}
	}
	if controller == "" {
		t.Fatal("missing disposable lab controller")
	}
	link, err := os.Readlink(filepath.Join(sysClassNVMe, controller, "device"))
	if err != nil {
		t.Fatal(err)
	}
	pci := filepath.Base(link)
	probe := localControllerProbe()
	driver, err := probe.driver(pci)
	if err != nil || driver != nvmeDriver {
		t.Fatalf("expected kernel NVMe at %s: %s %v", pci, driver, err)
	}
	t.Logf("controller=%s serial=%s PCI=%s driver=%s", controller, serial, pci, driver)
	want, valid := map[string]string{
		"unused": "", "host": "n1 is mounted", "partition": "n1p1 is mounted",
		"secondary": "n2 is mounted", "swap": "is active swap", "holder": "has holder", "inspection": "",
	}[mode]
	if !valid {
		t.Fatalf("unknown case %q", mode)
	}
	err = probe.usage.check(controller, nil)
	if (want == "" && err != nil) || (want != "" && (err == nil || !strings.Contains(err.Error(), want))) {
		t.Fatalf("host check = %v, want %q", err, want)
	}
	t.Logf("host use result: %v", err)
	if mode == "inspection" {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "lsblk"), []byte("#!/bin/sh\nexit 9\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		t.Setenv(unsafeMountInspectionEnv, "true")
	}
	var device storagev1alpha1.NVMeDevice
	device.Spec.SerialNumber, device.Spec.PCIAddress = serial, pci
	device.Spec.TotalCapacity = resource.MustParse("1012Mi")
	_, err = probe.inspect(&device, &storagev1alpha1.NVMePartition{}, spdkTargetBackend, nil, false)
	if (mode == "unused") != (err == nil) {
		t.Fatalf("unexpected preflight result for %s: %v", mode, err)
	}
	if mode == "inspection" && !strings.Contains(err.Error(), "lsblk") {
		t.Fatalf("unexpected inspection failure: %v", err)
	}
	t.Logf("preflight result: %v", err)
	if after, err := probe.driver(pci); err != nil || after != driver {
		t.Fatalf("driver changed to %s: %v", after, err)
	}
}
