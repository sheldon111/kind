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
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/kind/pkg/internal/apis/config"
	"sigs.k8s.io/kind/pkg/log"
)

var (
	fakeDockerBinOnce sync.Once
	fakeDockerBinDir  string
	fakeDockerBinErr  error
)

func TestMain(m *testing.M) {
	if strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe") == "docker" {
		os.Exit(runFakeDocker(os.Args[1:]))
	}
	code := m.Run()
	if fakeDockerBinDir != "" {
		_ = os.RemoveAll(fakeDockerBinDir)
	}
	os.Exit(code)
}

// runFakeDocker emulates `docker info --format {{json .}}` when the test
// binary is invoked via a helper alias named "docker".
func runFakeDocker(args []string) int {
	if countFile := os.Getenv("FAKE_DOCKER_INFO_COUNT_FILE"); countFile != "" {
		f, err := os.OpenFile(countFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "open count file: %v\n", err)
			return 2
		}
		_, _ = fmt.Fprintln(f, strings.Join(args, " "))
		_ = f.Close()
	}
	if os.Getenv("FAKE_DOCKER_INFO_FAIL") == "1" {
		_, _ = fmt.Fprintln(os.Stderr, "Cannot connect to the Docker daemon")
		return 1
	}
	if len(args) != 3 || args[0] != "info" || args[1] != "--format" || args[2] != "{{json .}}" {
		_, _ = fmt.Fprintf(os.Stderr, "unexpected docker invocation: %v\n", args)
		return 2
	}
	_, _ = fmt.Fprintln(os.Stdout, os.Getenv("FAKE_DOCKER_INFO_JSON"))
	return 0
}

func linkOrCopyExe(exe, dir, name string) (string, error) {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(exe, dst); err == nil {
			return dst, nil
		}
	}
	if err := os.Link(exe, dst); err == nil {
		return dst, nil
	}
	srcFile, err := os.Open(exe)
	if err != nil {
		return "", fmt.Errorf("open executable %s: %w", exe, err)
	}
	defer srcFile.Close()
	dstFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", fmt.Errorf("create helper %s: %w", dst, err)
	}
	if _, err := io.Copy(dstFile, srcFile); err != nil {
		_ = dstFile.Close()
		return "", fmt.Errorf("copy helper %s: %w", dst, err)
	}
	if err := dstFile.Close(); err != nil {
		return "", fmt.Errorf("close helper %s: %w", dst, err)
	}
	return dst, nil
}

func installFakeDocker(tb testing.TB, fullJSON string, fail bool) string {
	tb.Helper()
	fakeDockerBinOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			fakeDockerBinErr = fmt.Errorf("os.Executable: %w", err)
			return
		}
		dir, err := os.MkdirTemp("", "kind-fake-docker-info-*")
		if err != nil {
			fakeDockerBinErr = fmt.Errorf("os.MkdirTemp: %w", err)
			return
		}
		if _, err := linkOrCopyExe(exe, dir, "docker"); err != nil {
			_ = os.RemoveAll(dir)
			fakeDockerBinErr = err
			return
		}
		fakeDockerBinDir = dir
	})
	if fakeDockerBinErr != nil {
		tb.Fatal(fakeDockerBinErr)
	}
	countFile := filepath.Join(tb.TempDir(), "calls.log")
	tb.Setenv("PATH", fakeDockerBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	tb.Setenv("FAKE_DOCKER_INFO_JSON", fullJSON)
	tb.Setenv("FAKE_DOCKER_INFO_COUNT_FILE", countFile)
	if fail {
		tb.Setenv("FAKE_DOCKER_INFO_FAIL", "1")
	} else {
		tb.Setenv("FAKE_DOCKER_INFO_FAIL", "")
	}
	// Prevent proxy lookup from reading host ~/.docker/config.json or spawning docker context inspect.
	tb.Setenv("DOCKER_CONFIG", tb.TempDir())
	tb.Setenv("HTTP_PROXY", "")
	tb.Setenv("http_proxy", "")
	tb.Setenv("HTTPS_PROXY", "")
	tb.Setenv("https_proxy", "")
	tb.Setenv("NO_PROXY", "")
	tb.Setenv("no_proxy", "")
	return countFile
}

func countFakeDockerCalls(tb testing.TB, countFile string) int {
	tb.Helper()
	data, err := os.ReadFile(countFile)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		tb.Fatalf("failed to read count file: %v", err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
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
			countFile := installFakeDocker(t, tc.fullJSON, false)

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

			if calls := countFakeDockerCalls(t, countFile); calls != 1 {
				t.Errorf("docker info called %d times, want 1", calls)
			}
		})
	}
}

func TestDockerInfoEdgeCases(t *testing.T) {
	t.Run("docker info error is not cached and retries on subsequent call", func(t *testing.T) {
		validJSON := `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":[],"Driver":"overlay2","DriverStatus":[]}`
		countFile := installFakeDocker(t, validJSON, true)

		p := NewProvider(log.NoopLogger{}).(*provider)
		if _, err := p.Info(); err == nil {
			t.Fatal("expected error from failing docker info, got nil")
		}
		if calls := countFakeDockerCalls(t, countFile); calls != 1 {
			t.Fatalf("after failed Info(), docker info called %d times, want 1", calls)
		}

		// Clear failure and verify the next call retries and caches the result.
		t.Setenv("FAKE_DOCKER_INFO_FAIL", "")
		if _, err := p.Info(); err != nil {
			t.Fatalf("expected retry Info() to succeed, got: %v", err)
		}
		if _, _, err := p.getDockerInfo(); err != nil {
			t.Fatalf("expected cached getDockerInfo() to succeed, got: %v", err)
		}
		if calls := countFakeDockerCalls(t, countFile); calls != 2 {
			t.Fatalf("after retry + cached call, docker info called %d times, want 2", calls)
		}
	})

	t.Run("nil dockerInfo and ProviderInfo safely default to false", func(t *testing.T) {
		installFakeDocker(t, "", true)
		if usernsRemap(nil) {
			t.Error("usernsRemap(nil) = true, want false")
		}
		if mountDevMapper(nil, nil) {
			t.Error("mountDevMapper(nil, nil) = true, want false")
		}
		if mountFuse(nil) {
			t.Error("mountFuse(nil) = true, want false")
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
		if dInfo == nil {
			t.Fatal("expected non-nil partial dInfo")
		}
		if pInfo != nil {
			t.Fatalf("expected nil pInfo on CSV parse error, got %+v", pInfo)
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

var benchCommonArgsSink []string

func BenchmarkCommonArgsDockerInfo(b *testing.B) {
	fullJSON := `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"PidsLimit":true,"CPUShares":true,"SecurityOptions":["name=seccomp,profile=builtin","name=cgroupns"],"Driver":"overlay2","DriverStatus":[["Backing Filesystem","extfs"],["Supports d_type","true"]]}`
	installFakeDocker(b, fullJSON, false)

	cfg := &config.Cluster{Name: "kind"}
	config.SetDefaultsCluster(cfg)
	names := []string{"kind-control-plane"}

	b.Run("CachedProvider", func(b *testing.B) {
		p := NewProvider(log.NoopLogger{}).(*provider)
		if _, err := p.Info(); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dInfo, pInfo, err := p.getDockerInfo()
			if err != nil {
				b.Fatal(err)
			}
			args, err := commonArgs(cfg.Name, cfg, "kind", names, dInfo, pInfo)
			if err != nil {
				b.Fatal(err)
			}
			benchCommonArgsSink = args
		}
	})

	b.Run("ColdProvider", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p := NewProvider(log.NoopLogger{}).(*provider)
			if _, err := p.Info(); err != nil {
				b.Fatal(err)
			}
			dInfo, pInfo, err := p.getDockerInfo()
			if err != nil {
				b.Fatal(err)
			}
			args, err := commonArgs(cfg.Name, cfg, "kind", names, dInfo, pInfo)
			if err != nil {
				b.Fatal(err)
			}
			benchCommonArgsSink = args
		}
	})
}
