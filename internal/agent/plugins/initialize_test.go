package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fakeExtent struct {
	data          []byte
	fault         string
	cancel        context.CancelFunc
	written, read int
	synced        bool
}

var errTestIO = errors.New("device failure")

func (f *fakeExtent) WriteAt(p []byte, off int64) (int, error) {
	if f.synced || off != int64(f.written) {
		return 0, errors.New("unexpected write offset")
	}
	switch f.fault {
	case "write failure":
		return 0, errTestIO
	case "short write":
		return len(p) - 1, nil
	case "cancel write":
		f.cancel()
	}
	n := copy(f.data[off:off+int64(len(p))], p)
	f.written += n
	return n, nil
}

func (f *fakeExtent) Sync() error {
	if f.fault == "flush failure" {
		return errTestIO
	}
	if f.written != len(f.data) {
		return io.ErrShortWrite
	}
	f.synced = true
	return nil
}

func (f *fakeExtent) ReadAt(p []byte, off int64) (int, error) {
	if !f.synced || off != int64(f.read) {
		return 0, errors.New("unexpected read ordering")
	}
	switch f.fault {
	case "read failure":
		return 0, errTestIO
	case "short read":
		return len(p) - 1, nil
	case "cancel read":
		f.cancel()
	}
	n := copy(p, f.data[off:off+int64(len(p))])
	f.read += n
	if f.fault == "stale tail" && f.read == len(f.data) {
		p[n-1] = 1
	}
	return n, nil
}

func TestF26ExactExtent(t *testing.T) {
	for _, fault := range []string{"success", "write failure", "short write", "flush failure", "read failure", "short read", "stale tail", "cancel write", "cancel read", "cancel before"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const start, end = 73, 1098
			media := bytes.Repeat([]byte{0xa5}, end+55)
			original := bytes.Clone(media)
			f := &fakeExtent{data: media[start:end], fault: fault, cancel: cancel}
			if fault == "cancel before" {
				cancel()
			}
			err := clearAndVerify(ctx, f, end-start, bytes.Repeat([]byte{0x42}, 128))
			if (err == nil) != (fault == "success") {
				t.Fatalf("unexpected result: %v", err)
			}
			if !bytes.Equal(media[:start], original[:start]) || !bytes.Equal(media[end:], original[end:]) {
				t.Fatal("neighbor modified")
			}
			if err == nil && (f.read != len(f.data) || !bytes.Equal(f.data, make([]byte, len(f.data)))) {
				t.Fatal("incomplete verification")
			}
			if fault == "cancel before" && f.written != 0 || fault == "cancel write" && f.written != 128 || fault == "cancel read" && f.read != 128 {
				t.Fatal("cancellation ignored")
			}
		})
	}
}

func TestF26CheckAdjacentPartitions(t *testing.T) {
	id := VolumeIdentity{VolumeName: "new", StartBytes: 4096, EndBytes: 8191}
	parts := []partedPartition{{number: 1, start: 0, end: 4095}, {number: 2, start: 4096, end: 8191, name: id.VolumeName}, {number: 3, start: 8192, end: 16383}}
	if err := checkExtentBounds(parts, 2, id); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []partedPartition{{number: 1, end: 4096}, {number: 3, start: 8191, end: 9000}, parts[1]} {
		if checkExtentBounds(append(parts, bad), 2, id) == nil {
			t.Fatal("overlap accepted")
		}
	}
	if checkExtentBounds(parts[:1], 2, id) == nil {
		t.Fatal("missing partition accepted")
	}
}

func TestF26SPDKInitializationRPC(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"verified", `{"jsonrpc":"2.0","id":1,"result":4194304}`},
		{"short", `{"jsonrpc":"2.0","id":1,"result":4194303}`},
		{"wrong response", `{"jsonrpc":"2.0","id":2,"result":4194304}`},
		{"unavailable", `{"jsonrpc":"2.0","id":1,"error":{"code":-32601}}`},
		{"interrupted", ""}, {"cancel", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "f26-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "rpc")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			id := VolumeIdentity{BackendVolumeID: "lvs_base/vol-abc", VolumeUUID: "original", CapacityBytes: 4194304}
			done := make(chan error, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					done <- err
					return
				}
				defer func() { _ = c.Close() }()
				var rpc struct {
					Method string
					Params struct {
						Alias, UUID string
						Bytes       int64
						Verify      *bool `json:"verify_only"`
					}
				}
				if err := json.NewDecoder(c).Decode(&rpc); err != nil {
					done <- err
					return
				}
				if rpc.Method != "distort_lvol_initialize" || rpc.Params.Alias != id.BackendVolumeID || rpc.Params.UUID != id.VolumeUUID ||
					rpc.Params.Bytes != id.CapacityBytes || rpc.Params.Verify == nil || *rpc.Params.Verify {
					done <- fmt.Errorf("wrong target %+v", rpc)
					return
				}
				if tc.name == "cancel" {
					cancel()
					_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
					_, err = c.Read(make([]byte, 1))
					if !errors.Is(err, io.EOF) {
						done <- fmt.Errorf("socket remained open: %v", err)
						return
					}
				} else if tc.reply != "" {
					_, err = io.WriteString(c, tc.reply)
					if err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			err = initializeLvol(ctx, socket, id)
			if serverErr := <-done; serverErr != nil {
				t.Fatal(serverErr)
			}
			if (err == nil) != (tc.name == "verified") || tc.name == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("RPC result: %v", err)
			}
		})
	}
}

func TestF26SPDKRefusesAmbiguousOwnership(t *testing.T) {
	id := VolumeIdentity{BackendVolumeID: "lvs_base/owner", BaseBdev: "base", VolumeUUID: "uid", VolumeStoreUUID: "store"}
	var b spdkBdev
	if err := json.Unmarshal([]byte(`{"uuid":"uid","aliases":["lvs_base/owner"],"claimed":false,
 "driver_specific":{"lvol":{"base_bdev":"base","lvol_store_uuid":"store","snapshot":false,
 "clone":false,"esnap_clone":false,"thin_provision":false}}}`), &b); err != nil {
		t.Fatal(err)
	}
	if err := checkNewLvol([]spdkBdev{b}, id); err != nil {
		t.Fatal(err)
	}
	l := b.DriverSpecific.Lvol
	for _, flag := range []**bool{&b.Claimed, &l.Thin, &l.Clone, &l.ExternalClone, &l.Snapshot} {
		original := *flag
		for _, value := range []*bool{nil, new(bool)} {
			if value != nil {
				*value = true
			}
			*flag = value
			if checkNewLvol([]spdkBdev{b}, id) == nil {
				t.Fatal("unverified lvol accepted")
			}
		}
		*flag = original
	}
}
