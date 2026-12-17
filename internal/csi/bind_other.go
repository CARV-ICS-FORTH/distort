//go:build !linux

package csi

import "errors"

var errLinuxMounts = errors.New("CSI mount operations require Linux")

func pathMountID(string) (uint64, error)        { return 0, errLinuxMounts }
func cloneStage(*mountRecord) (bindTree, error) { return nil, errLinuxMounts }
