//go:build !linux

package plugins

import (
	"context"
	"errors"
)

func (*PartedVolumeManager) InitializeVolume(context.Context, string, VolumeIdentity) error {
	return errors.New("partition initialization requires Linux")
}
