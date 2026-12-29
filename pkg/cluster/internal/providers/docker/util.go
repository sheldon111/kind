/*
Copyright 2019 The Kubernetes Authors.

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

package docker

import (
	"strings"

	"sigs.k8s.io/kind/pkg/cluster/internal/providers"
	"sigs.k8s.io/kind/pkg/exec"
)

// IsAvailable checks if docker is available in the system
func IsAvailable() bool {
	cmd := exec.Command("docker", "-v")
	lines, err := exec.OutputLines(cmd)
	if err != nil || len(lines) != 1 {
		return false
	}
	return strings.HasPrefix(lines[0], "Docker version")
}

// usernsRemap checks if userns-remap is enabled in dockerd
func usernsRemap(dInfo *dockerInfo) bool {
	if dInfo == nil {
		return false
	}
	for _, opt := range dInfo.SecurityOptions {
		if strings.Contains(opt, "name=userns") {
			return true
		}
	}
	return false
}

// mountDevMapper checks if the Docker storage driver is Btrfs or ZFS
// or if the backing filesystem is Btrfs.
// Rootless Docker cannot create device nodes, so skip the mount.
func mountDevMapper(dInfo *dockerInfo, pInfo *providers.ProviderInfo) bool {
	if pInfo != nil && pInfo.Rootless {
		return false
	}
	if dInfo == nil {
		return false
	}

	storage := strings.ToLower(strings.TrimSpace(dInfo.Driver))
	if storage == "btrfs" || storage == "zfs" || storage == "devicemapper" {
		return true
	}

	for _, item := range dInfo.DriverStatus {
		if len(item) >= 2 && item[0] == "Backing Filesystem" {
			storage = strings.ToLower(item[1])
			break
		}
	}

	return storage == "btrfs" || storage == "zfs" || storage == "xfs"
}

// rootless: use fuse-overlayfs by default
// https://github.com/kubernetes-sigs/kind/issues/2275
func mountFuse(pInfo *providers.ProviderInfo) bool {
	return pInfo != nil && pInfo.Rootless
}
