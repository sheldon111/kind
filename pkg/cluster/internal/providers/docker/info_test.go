/*
Copyright The Kubernetes Authors.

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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/kind/pkg/internal/apis/config"
	"sigs.k8s.io/kind/pkg/log"
)

func installFakeDocker(tb testing.TB, fullJSON, driver, driverStatus, secOpts string) {
	tb.Helper()
	binDir := tb.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "info" ]; then
  exit 1
fi
case "$*" in
  *"{{json .}}"*)
    printf '%%s\n' '%s'
    ;;
  *"{{.Driver}}"*)
    printf '%%s\n' '%s'
    ;;
  *"DriverStatus"*)
    printf '%%s\n' '%s'
    ;;
  *"SecurityOptions"*)
    printf '%%s\n' '%s'
    ;;
  *)
    exit 1
    ;;
esac
`, fullJSON, driver, driverStatus, secOpts)

	dockerPath := filepath.Join(binDir, "docker")
	if err := os.WriteFile(dockerPath, []byte(script), 0o755); err != nil {
		tb.Fatalf("failed to write fake docker binary: %v", err)
	}
	tb.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Prevent proxy lookup from reading host ~/.docker/config.json or spawning docker context inspect
	tb.Setenv("DOCKER_CONFIG", tb.TempDir())
	tb.Setenv("HTTP_PROXY", "")
	tb.Setenv("http_proxy", "")
	tb.Setenv("HTTPS_PROXY", "")
	tb.Setenv("https_proxy", "")
	tb.Setenv("NO_PROXY", "")
	tb.Setenv("no_proxy", "")
}

func TestDockerInfoCommonArgs(t *testing.T) {
	cases := []struct {
		name           string
		fullJSON       string
		driver         string
		driverStatus   string
		secOpts        string
		wantRootless   bool
		wantCgroup2    bool
		wantUserns     bool
		wantDevMapper  bool
		wantFuseDevice bool
	}{
		{
			name:          "rootful overlay2 extfs",
			fullJSON:      `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin","name=cgroupns"],"Driver":"overlay2","DriverStatus":[["Backing Filesystem","extfs"],["Supports d_type","true"]]}`,
			driver:        "overlay2",
			driverStatus:  `[["Backing Filesystem","extfs"],["Supports d_type","true"]]`,
			secOpts:       `'["name=seccomp,profile=builtin","name=cgroupns"]'`,
			wantCgroup2:   true,
			wantDevMapper: false,
		},
		{
			name:          "rootful overlay2 xfs mounts devmapper",
			fullJSON:      `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin"],"Driver":"overlay2","DriverStatus":[["Backing Filesystem","xfs"]]}`,
			driver:        "overlay2",
			driverStatus:  `[["Backing Filesystem","xfs"]]`,
			secOpts:       `'["name=seccomp,profile=builtin"]'`,
			wantCgroup2:   true,
			wantDevMapper: true,
		},
		{
			name:          "rootful btrfs with userns-remap",
			fullJSON:      `{"CgroupDriver":"cgroupfs","CgroupVersion":"1","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=userns","name=seccomp,profile=builtin"],"Driver":"btrfs","DriverStatus":[]}`,
			driver:        "btrfs",
			driverStatus:  `[]`,
			secOpts:       `'["name=userns","name=seccomp,profile=builtin"]'`,
			wantUserns:    true,
			wantDevMapper: true,
		},
		{
			name:           "rootless btrfs skips devmapper and mounts fuse",
			fullJSON:       `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin","name=rootless"],"Driver":"btrfs","DriverStatus":[]}`,
			driver:         "btrfs",
			driverStatus:   `[]`,
			secOpts:        `'["name=seccomp,profile=builtin","name=rootless"]'`,
			wantRootless:   true,
			wantCgroup2:    true,
			wantDevMapper:  false,
			wantFuseDevice: true,
		},
		{
			name:          "null driver status",
			fullJSON:      `{"CgroupDriver":"none","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":[],"Driver":"overlayfs","DriverStatus":null}`,
			driver:        "overlayfs",
			driverStatus:  `null`,
			secOpts:       `'[]'`,
			wantCgroup2:   true,
			wantDevMapper: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installFakeDocker(t, tc.fullJSON, tc.driver, tc.driverStatus, tc.secOpts)

			p := NewProvider(log.NoopLogger{}).(*provider)
			pInfo, err := p.Info()
			if err != nil {
				t.Fatalf("Info() failed: %v", err)
			}
			if pInfo.Rootless != tc.wantRootless {
				t.Errorf("Rootless = %v, want %v", pInfo.Rootless, tc.wantRootless)
			}
			if pInfo.Cgroup2 != tc.wantCgroup2 {
				t.Errorf("Cgroup2 = %v, want %v", pInfo.Cgroup2, tc.wantCgroup2)
			}

			cfg := &config.Cluster{Name: "kind"}
			config.SetDefaultsCluster(cfg)
			args, err := commonArgs(cfg.Name, cfg, "kind", []string{"kind-control-plane"})
			if err != nil {
				t.Fatalf("commonArgs() failed: %v", err)
			}
			joined := strings.Join(args, " ")
			if got := strings.Contains(joined, "--userns=host"); got != tc.wantUserns {
				t.Errorf("has --userns=host = %v, want %v (args=%q)", got, tc.wantUserns, joined)
			}
			if got := strings.Contains(joined, "/dev/mapper:/dev/mapper"); got != tc.wantDevMapper {
				t.Errorf("has /dev/mapper = %v, want %v (args=%q)", got, tc.wantDevMapper, joined)
			}
			if got := strings.Contains(joined, "/dev/fuse"); got != tc.wantFuseDevice {
				t.Errorf("has /dev/fuse = %v, want %v (args=%q)", got, tc.wantFuseDevice, joined)
			}
		})
	}
}

var benchCommonArgsSink []string

func BenchmarkCommonArgsDockerInfo(b *testing.B) {
	fullJSON := `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin","name=cgroupns"],"Driver":"overlay2","DriverStatus":[["Backing Filesystem","extfs"],["Supports d_type","true"]]}`
	installFakeDocker(b, fullJSON, "overlay2", `[["Backing Filesystem","extfs"],["Supports d_type","true"]]`, `'["name=seccomp,profile=builtin","name=cgroupns"]'`)

	cfg := &config.Cluster{Name: "kind"}
	config.SetDefaultsCluster(cfg)
	names := []string{"kind-control-plane"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		args, err := commonArgs(cfg.Name, cfg, "kind", names)
		if err != nil {
			b.Fatal(err)
		}
		benchCommonArgsSink = args
	}
}
