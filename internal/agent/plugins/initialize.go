package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

type extentIO interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
}

// All offsets are relative to the opened partition. Never write the parent
// disk, even when the partition has a nonzero offset or a short last chunk.
func clearAndVerify(ctx context.Context, dev extentIO, size int64, buf []byte) error {
	if size <= 0 || len(buf) == 0 {
		return fmt.Errorf("invalid initialization length")
	}
	clear(buf)
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := buf[:min(int64(len(buf)), size-off)]
		n, err := dev.WriteAt(chunk, off)
		if err != nil {
			return fmt.Errorf("zero at byte %d: %w", off, err)
		}
		if n != len(chunk) {
			return fmt.Errorf("zero at byte %d: %w", off, io.ErrShortWrite)
		}
		off += int64(n)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := dev.Sync(); err != nil {
		return fmt.Errorf("flush zeros: %w", err)
	}
	zero := make([]byte, len(buf))
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := buf[:min(int64(len(buf)), size-off)]
		n, err := dev.ReadAt(chunk, off)
		if err != nil {
			return fmt.Errorf("verify at byte %d: %w", off, err)
		}
		if n != len(chunk) {
			return fmt.Errorf("verify at byte %d: %w", off, io.ErrUnexpectedEOF)
		}
		if !bytes.Equal(chunk, zero[:n]) {
			return fmt.Errorf("nonzero data in read-back at byte %d", off)
		}
		off += int64(n)
	}
	return ctx.Err()
}

func (s *SPDKLvolManager) InitializeVolume(ctx context.Context, base string, id VolumeIdentity) error {
	if err := id.ValidateAllocation(true, id.VolumeName, id.CapacityBytes); err != nil {
		return err
	}
	if base != id.BaseBdev {
		return fmt.Errorf("SPDK initialization base changed")
	}
	current, err := inspectSPDKVolume(ctx, base, id.VolumeName, true)
	if err != nil {
		return err
	}
	if err := CompareAllocation(id, current); err != nil {
		return err
	}
	return initializeLvol(ctx, "/var/tmp/spdk.sock", id)
}

// Only independent, thick lvols created by this manager can be cleared.
func checkNewLvol(bdevs []spdkBdev, id VolumeIdentity) error {
	b, err := findCreatedLvol(bdevs, id.BackendVolumeID, id.VolumeUUID)
	if err != nil {
		return err
	}
	l := b.DriverSpecific.Lvol
	if l == nil || l.BaseBdev != id.BaseBdev || l.LvolStoreUUID != id.VolumeStoreUUID {
		return fmt.Errorf("unverified lvol parent")
	}
	for _, flag := range []*bool{b.Claimed, l.Thin, l.Clone, l.ExternalClone, l.Snapshot} {
		if flag == nil || *flag {
			return fmt.Errorf("cannot confirm new unclaimed thick lvol")
		}
	}
	return nil
}

// The pinned target handles I/O directly on a claimed descriptor. No
// temporary listener, host mapping or controller-wide clear is involved.
func initializeLvol(ctx context.Context, socket string, id VolumeIdentity) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// Allow a minute for setup plus both passes at 1 MiB/s each. Avoid the
	// short metadata RPC timeout for large logical volumes.
	const maxSeconds = int64(30 * 24 * 60 * 60)
	limit := time.Minute + time.Duration(min(maxSeconds, 2*(id.CapacityBytes>>20)))*time.Second
	if err := conn.SetDeadline(time.Now().Add(limit)); err != nil {
		return err
	}
	request := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "distort_lvol_initialize", "params": map[string]any{
		"alias": id.BackendVolumeID, "uuid": id.VolumeUUID, "bytes": id.CapacityBytes, "verify_only": false,
	}}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return err
	}
	var reply struct {
		ID      int
		JSONRPC string
		Result  int64
		Error   json.RawMessage
	}
	err = json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&reply)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("SPDK initialization response: %w", err)
	}
	if reply.ID != 1 || reply.JSONRPC != "2.0" || len(reply.Error) > 0 || reply.Result != id.CapacityBytes {
		return fmt.Errorf("SPDK did not verify %d bytes (reported %d, error %s)", id.CapacityBytes, reply.Result, reply.Error)
	}
	return nil
}

func checkExtentBounds(parts []partedPartition, number int, id VolumeIdentity) error {
	found := false
	for _, part := range parts {
		if part.number == number {
			if found || part.start != id.StartBytes || part.end != id.EndBytes || part.name != id.VolumeName {
				return fmt.Errorf("partition extent or ownership changed")
			}
			found = true
		} else if part.start <= id.EndBytes && part.end >= id.StartBytes {
			return fmt.Errorf("partition extent overlaps partition %d", part.number)
		}
	}
	if !found {
		return fmt.Errorf("partition disappeared before initialization")
	}
	return nil
}
