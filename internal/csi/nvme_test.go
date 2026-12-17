package csi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestControllerByNQN(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		nqn     string
		want    string
		wantErr string
	}{
		{
			name: "selects live path from matching subsystem",
			data: `[{"Subsystems":[
                {"NQN":"nqn.other","Paths":[{"Name":"nvme1","State":"live"}]},
                {"NQN":"nqn.test","Paths":[{"Name":"nvme2","State":"connecting"},{"Name":"nvme3","Transport":"rdma","State":"live"}]}
            ]}]`,
			nqn:  "nqn.test",
			want: "nvme3",
		},
		{name: "rejects malformed JSON", data: `{`, nqn: "nqn.test", wantErr: "failed to parse"},
		{name: "rejects missing subsystem", data: `[{"Subsystems":[]}]`, nqn: "nqn.test", wantErr: "not found"},
		{
			name:    "rejects subsystem without live named path",
			data:    `[{"Subsystems":[{"NQN":"nqn.test","Paths":[{"Name":"","State":"live"},{"Name":"nvme2","State":"connecting"}]}]}]`,
			nqn:     "nqn.test",
			wantErr: "unexpected",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := controllerByNQN([]byte(test.data), test.nqn)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("controllerByNQN() error = %v, want substring %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("controllerByNQN() returned error: %v", err)
			}
			if got != test.want {
				t.Fatalf("controllerByNQN() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConnectRDMAReusesExistingLiveConnection(t *testing.T) {
	fakeBin := t.TempDir()
	commandLog := filepath.Join(t.TempDir(), "nvme.log")
	script := `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$NVME_LOG"
if [ "$1" = "list-subsys" ]; then
  printf '%s\n' '[{"Subsystems":[{"NQN":"nqn.test","Paths":[{"Name":"nvme7","Transport":"rdma","State":"live"}]}]}]'
  exit 0
fi
printf '%s\n' 'duplicate connect must not run' >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(fakeBin, "nvme"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NVME_LOG", commandLog)

	created, err := ConnectRDMA(context.Background(), "nqn.test", "192.0.2.10", "4420", "nqn.test:host")
	if err != nil {
		t.Fatalf("ConnectRDMA returned an error for an existing connection: %v", err)
	}
	if created {
		t.Fatal("ConnectRDMA reported creating an existing connection")
	}
	calls, err := os.ReadFile(commandLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(calls)); got != "list-subsys -o json" {
		t.Fatalf("nvme calls = %q, want only the observation command", got)
	}
}

func TestConnectRDMATreatsLivePostFailureStateAsConcurrentSuccess(t *testing.T) {
	fakeBin := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "connected")
	script := `#!/usr/bin/env bash
set -eu
if [ "$1" = "list-subsys" ]; then
  if [ -f "$NVME_STATE" ]; then
    printf '%s\n' '[{"Subsystems":[{"NQN":"nqn.test","Paths":[{"Name":"nvme8","Transport":"rdma","State":"live"}]}]}]'
  else
    printf '%s\n' '[{"Subsystems":[]}]'
  fi
  exit 0
fi
if [ "$1" = "connect" ]; then
  : > "$NVME_STATE"
  printf '%s\n' 'Failed to write to /dev/nvme-fabrics: Invalid argument' >&2
  printf '%s\n' 'could not add new controller: invalid arguments/configuration' >&2
  exit 1
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(fakeBin, "nvme"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NVME_STATE", stateFile)

	created, err := ConnectRDMA(context.Background(), "nqn.test", "192.0.2.10", "4420", "nqn.test:host")
	if err != nil {
		t.Fatalf("ConnectRDMA rejected the resulting live connection: %v", err)
	}
	if created {
		t.Fatal("ConnectRDMA claimed ownership of a concurrently established connection")
	}
}

func TestF28NamespaceByController(t *testing.T) {
	const nqn = "nqn.test"
	for _, tc := range []struct {
		name, parentNQN string
		nsids           []string
		head, valid     bool
	}{
		{"renumbered direct namespace", nqn, []string{"1"}, false, true},
		{"multipath head", nqn, []string{"1"}, true, true},
		{"wrong controller NQN", "nqn.other", []string{"1"}, false, false},
		{"wrong head NQN", "nqn.other", []string{"1"}, true, false},
		{"missing namespace", nqn, nil, false, false},
		{"missing NSID", nqn, []string{""}, false, false},
		{"wrong NSID", nqn, []string{"2"}, false, false},
		{"duplicate NSID", nqn, []string{"1", "1"}, false, false},
		{"unexpected namespace", nqn, []string{"1", "2"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := t.TempDir()
			write := func(dir, attr, value string) {
				t.Helper()
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, attr), []byte(value+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(src, dst string) {
				t.Helper()
				if err := os.Symlink(src, dst); err != nil {
					t.Fatal(err)
				}
			}
			ctrl := filepath.Join(class, "nvme", "nvme7")
			parent := ctrl
			if tc.head {
				write(ctrl, "subsysnqn", nqn)
				parent = filepath.Join(class, "nvme-subsystem", "nvme-subsys2")
			}
			write(parent, "subsysnqn", tc.parentNQN)
			if tc.head {
				link(ctrl, filepath.Join(parent, "nvme7"))
			}
			// The guessed nvme7n1 belongs to an unrelated controller.
			other := filepath.Join(class, "nvme", "nvme1")
			write(other, "subsysnqn", "nqn.unrelated")
			decoy := filepath.Join(class, "block", "nvme7n1")
			write(decoy, "nsid", "1")
			link(other, filepath.Join(decoy, "device"))
			for i, id := range tc.nsids {
				block := filepath.Join(class, "block", []string{"nvme2n4", "nvme2n5"}[i])
				if err := os.MkdirAll(block, 0755); err != nil {
					t.Fatal(err)
				}
				if id != "" {
					write(block, "nsid", id)
				}
				link(parent, filepath.Join(block, "device"))
			}
			got, err := namespaceByController(class, "nvme7", nqn)
			if tc.valid {
				if err != nil || got != "nvme2n4" {
					t.Fatalf("namespace %q: %v", got, err)
				}
			} else if err == nil || got != "" {
				t.Fatalf("unsafe namespace %q: %v", got, err)
			}
		})
	}
}

func TestF28StageDiscovery(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		server := &NodeServer{nodeID: "node-a", devicePollInterval: time.Millisecond, deviceDiscoveryTimeout: time.Second}
		request := validNodeStageRequest(t, server.nodeID)
		server.connectRDMA = func(context.Context, string, string, string, string) (bool, error) { return false, nil }
		attempts, mounts := 0, 0
		path := t.TempDir()
		server.getDeviceByNQN = func(_ context.Context, nqn string) (string, error) {
			attempts++
			if ambiguous {
				return controllerByNQN([]byte(`[{"Subsystems":[{"NQN":"`+nqn+`","Paths":[{"Name":"nvme1","Transport":"rdma","State":"live"},{"Name":"nvme2","Transport":"rdma","State":"live"}]}]}]`), nqn)
			}
			if attempts == 1 {
				return "", errNVMePending
			}
			return path, nil
		}
		server.stageMount = func(_ context.Context, source, _, _ string) (bool, error) {
			mounts++
			if source != path {
				t.Fatalf("unexpected probe or format of %s", source)
			}
			return true, nil
		}
		_, err := server.NodeStageVolume(t.Context(), request)
		if ambiguous {
			if err == nil || mounts != 0 || attempts != 1 {
				t.Fatalf("ambiguous device reached staging: %v, attempts=%d mounts=%d", err, attempts, mounts)
			}
		} else if err != nil || mounts != 1 || attempts != 2 {
			t.Fatalf("delayed discovery: %v attempts=%d mounts=%d", err, attempts, mounts)
		}
	}
}
