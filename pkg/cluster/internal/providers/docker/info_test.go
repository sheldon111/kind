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
	"errors"
	"strings"
	"testing"

	"sigs.k8s.io/kind/pkg/cluster/internal/providers"
	"sigs.k8s.io/kind/pkg/internal/apis/config"
	"sigs.k8s.io/kind/pkg/log"
)

func isolateProxyEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
}

func TestDockerInfoCommonArgs(t *testing.T) {
	cases := []struct {
		name           string
		fullJSON       string
		wantRootless   bool
		wantCgroup2    bool
		wantLimits     bool
		wantUserns     bool
		wantDevMapper  bool
		wantFuseDevice bool
	}{
		{
			name:          "rootful overlay2 extfs",
			fullJSON:      `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin","name=cgroupns"],"Driver":"overlay2","DriverStatus":[["Backing Filesystem","extfs"],["Supports d_type","true"]]}`,
			wantCgroup2:   true,
			wantLimits:    true,
			wantDevMapper: false,
		},
		{
			name:          "rootful overlay2 xfs mounts devmapper",
			fullJSON:      `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin"],"Driver":"overlay2","DriverStatus":[["Backing Filesystem","xfs"]]}`,
			wantCgroup2:   true,
			wantLimits:    true,
			wantDevMapper: true,
		},
		{
			name:          "rootful btrfs with userns-remap",
			fullJSON:      `{"CgroupDriver":"cgroupfs","CgroupVersion":"1","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=userns","name=seccomp,profile=builtin"],"Driver":"btrfs","DriverStatus":[]}`,
			wantLimits:    true,
			wantUserns:    true,
			wantDevMapper: true,
		},
		{
			name:          "rootful zfs mounts devmapper",
			fullJSON:      `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":[],"Driver":"zfs","DriverStatus":[]}`,
			wantCgroup2:   true,
			wantLimits:    true,
			wantDevMapper: true,
		},
		{
			name:          "rootful devicemapper mounts devmapper",
			fullJSON:      `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":[],"Driver":"devicemapper","DriverStatus":[]}`,
			wantCgroup2:   true,
			wantLimits:    true,
			wantDevMapper: true,
		},
		{
			name:           "rootless btrfs skips devmapper and mounts fuse",
			fullJSON:       `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin","name=rootless"],"Driver":"btrfs","DriverStatus":[]}`,
			wantRootless:   true,
			wantCgroup2:    true,
			wantLimits:     true,
			wantDevMapper:  false,
			wantFuseDevice: true,
		},
		{
			name:          "null driver status with CgroupDriver none",
			fullJSON:      `{"CgroupDriver":"none","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":[],"Driver":"overlayfs","DriverStatus":null}`,
			wantCgroup2:   true,
			wantLimits:    false,
			wantDevMapper: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateProxyEnv(t)

			calls := 0
			p := NewProvider(log.NoopLogger{}).(*provider)
			p.fetchInfo = func() (*dockerInfo, *providers.ProviderInfo, error) {
				calls++
				return parseDockerInfo([]byte(tc.fullJSON))
			}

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
			if pInfo.SupportsMemoryLimit != tc.wantLimits || pInfo.SupportsPidsLimit != tc.wantLimits || pInfo.SupportsCPUShares != tc.wantLimits {
				t.Errorf("cgroup limits = (%v,%v,%v), want all %v",
					pInfo.SupportsMemoryLimit, pInfo.SupportsPidsLimit, pInfo.SupportsCPUShares, tc.wantLimits)
			}

			dInfo, cachedPInfo, err := p.getDockerInfo()
			if err != nil {
				t.Fatalf("getDockerInfo() failed: %v", err)
			}

			cfg := &config.Cluster{Name: "kind"}
			config.SetDefaultsCluster(cfg)
			args, err := commonArgs(cfg.Name, cfg, "kind", []string{"kind-control-plane"}, dInfo, cachedPInfo)
			if err != nil {
				t.Fatalf("commonArgs() failed: %v", err)
			}
			if _, err := planCreation(cfg, "kind", dInfo, cachedPInfo); err != nil {
				t.Fatalf("planCreation() failed: %v", err)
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

			if calls != 1 {
				t.Errorf("fetchInfo called %d times, want 1", calls)
			}
		})
	}
}

func TestDockerInfoEdgeCases(t *testing.T) {
	t.Run("error is not cached and retries on subsequent call", func(t *testing.T) {
		validJSON := []byte(`{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":[],"Driver":"overlay2","DriverStatus":[]}`)
		calls := 0
		fail := true
		p := NewProvider(log.NoopLogger{}).(*provider)
		p.fetchInfo = func() (*dockerInfo, *providers.ProviderInfo, error) {
			calls++
			if fail {
				return nil, nil, errors.New("daemon unavailable")
			}
			return parseDockerInfo(validJSON)
		}

		if _, err := p.Info(); err == nil {
			t.Fatal("expected error from failing docker info, got nil")
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}

		fail = false
		if _, err := p.Info(); err != nil {
			t.Fatalf("expected retry Info() to succeed, got: %v", err)
		}
		if _, _, err := p.getDockerInfo(); err != nil {
			t.Fatalf("expected cached getDockerInfo() to succeed, got: %v", err)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
	})

	t.Run("nil info safely defaults to false", func(t *testing.T) {
		isolateProxyEnv(t)
		if usernsRemap(nil) || mountDevMapper(nil, nil) || mountFuse(nil) {
			t.Fatal("expected nil info helpers to return false")
		}
		cfg := &config.Cluster{Name: "kind"}
		config.SetDefaultsCluster(cfg)
		args, err := commonArgs(cfg.Name, cfg, "kind", []string{"kind-control-plane"}, nil, nil)
		if err != nil {
			t.Fatalf("commonArgs with nil info failed: %v", err)
		}
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--userns=host") || strings.Contains(joined, "/dev/mapper") || strings.Contains(joined, "/dev/fuse") {
			t.Errorf("unexpected optional flags for nil info: %q", joined)
		}
	})

	t.Run("malformed SecurityOptions CSV returns partial dInfo and nil pInfo", func(t *testing.T) {
		raw := []byte(`{"CgroupDriver":"systemd","CgroupVersion":"2","SecurityOptions":["\"unterminated"],"Driver":"btrfs","DriverStatus":[]}`)
		dInfo, pInfo, err := parseDockerInfo(raw)
		if err == nil {
			t.Fatal("expected CSV parse error, got nil")
		}
		if dInfo == nil || pInfo != nil {
			t.Fatalf("got (dInfo=%v, pInfo=%v), want (non-nil, nil)", dInfo, pInfo)
		}
		if !mountDevMapper(dInfo, pInfo) {
			t.Error("expected mountDevMapper to still inspect dInfo.Driver on partial parse")
		}
	})

	t.Run("malformed DriverStatus entry does not panic", func(t *testing.T) {
		dInfo := &dockerInfo{
			Driver:       "overlay2",
			DriverStatus: [][]string{{"Backing Filesystem"}},
		}
		if mountDevMapper(dInfo, nil) {
			t.Error("mountDevMapper with truncated DriverStatus = true, want false")
		}
	})
}
