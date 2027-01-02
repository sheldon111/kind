/*
Copyright 2021 The Kubernetes Authors.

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

package load

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/kind/pkg/cluster/nodes"
	"sigs.k8s.io/kind/pkg/exec"
)

func TestMain(m *testing.M) {
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe") {
	case "docker":
		os.Exit(runFakeDocker(os.Args[1:]))
	case "fake-ctr":
		h := sha256.New()
		if _, err := io.Copy(h, os.Stdin); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
			os.Exit(1)
		}
		_, _ = fmt.Fprintln(os.Stdout, hex.EncodeToString(h.Sum(nil)))
		os.Exit(0)
	}
	code := m.Run()
	if fakeDockerBinDir != "" {
		_ = os.RemoveAll(fakeDockerBinDir)
	}
	os.Exit(code)
}

// runFakeDocker emulates `docker save [-o <path>] <images...>` when the test
// binary is invoked via a helper alias named "docker".
func runFakeDocker(args []string) int {
	if len(args) < 1 || args[0] != "save" {
		_, _ = fmt.Fprintf(os.Stderr, "unexpected docker command: %v\n", args)
		return 2
	}
	rest := args[1:]
	var outPath string
	if len(rest) >= 2 && rest[0] == "-o" {
		outPath = rest[1]
		rest = rest[2:]
	}
	if len(rest) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "docker save requires at least 1 image")
		return 1
	}

	failMode := os.Getenv("FAKE_DOCKER_FAIL")
	if failMode == "immediate" {
		_, _ = fmt.Fprintln(os.Stderr, "Error response from daemon: No such image")
		return 1
	}

	size, err := strconv.Atoi(os.Getenv("FAKE_DOCKER_SIZE"))
	if err != nil || size <= 0 {
		size = 256 * 1024
	}

	var out io.Writer = os.Stdout
	var outFile *os.File
	if outPath != "" {
		outFile, err = os.Create(outPath)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "create %s: %v\n", outPath, err)
			return 1
		}
		out = outFile
	}

	header := []byte("IMAGES:" + strings.Join(rest, ",") + "\n")
	writeTarget := size
	if failMode == "midstream" {
		writeTarget = size / 2
	}
	if failMode == "warn-and-hang" {
		_, _ = fmt.Fprintln(os.Stderr, "WARNING: deprecated CLI option")
	}

	if err := writeFakeArchive(out, header, writeTarget); err != nil {
		if outFile != nil {
			_ = outFile.Close()
		}
		_, _ = fmt.Fprintf(os.Stderr, "write archive: %v\n", err)
		return 1
	}
	if outFile != nil {
		if err := outFile.Close(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "close archive: %v\n", err)
			return 1
		}
	}

	if failMode == "midstream" {
		// Close stdout slightly before exiting so the reader observes EOF while
		// docker is still flushing its error and tearing down.
		_ = os.Stdout.Close()
		time.Sleep(20 * time.Millisecond)
		_, _ = fmt.Fprintln(os.Stderr, "Error response from daemon: unexpected stream failure")
		return 1
	}
	if failMode == "hang" || failMode == "warn-and-hang" {
		time.Sleep(30 * time.Second)
	}
	return 0
}

func writeFakeArchive(w io.Writer, header []byte, total int) error {
	var buf bytes.Buffer
	size := fakeSize(total)
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "blobs/sha256/abc", Size: int64(size), Mode: 0o444}); err != nil {
		return err
	}
	_, _ = tw.Write(append(header, make([]byte, size-len(header))...))
	_ = tw.Close()
	b := buf.Bytes()
	if total < size {
		b = b[:total]
	}
	_, err := w.Write(b)
	return err
}

func expectedFakeArchiveDigest(images []string, size int) string {
	h := sha256.New()
	header := []byte("IMAGES:" + strings.Join(images, ",") + "\n")
	_ = writeFakeArchive(h, header, size)
	return hex.EncodeToString(h.Sum(nil))
}

// linkOrCopyExe places a runnable alias of exe named name (with .exe on
// Windows) in dir, preferring symlink on Unix and hardlink/copy on Windows.
func linkOrCopyExe(tb testing.TB, exe, dir, name string) string {
	tb.Helper()
	dst, err := linkOrCopyExeErr(exe, dir, name)
	if err != nil {
		tb.Fatal(err)
	}
	return dst
}

func linkOrCopyExeErr(exe, dir, name string) (string, error) {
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

var (
	fakeDockerBinOnce sync.Once
	fakeDockerBinDir  string
	fakeDockerBinErr  error
)

func setupFakeDocker(tb testing.TB, size int, failMode string) {
	tb.Helper()
	fakeDockerBinOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			fakeDockerBinErr = fmt.Errorf("os.Executable: %w", err)
			return
		}
		dir, err := os.MkdirTemp("", "kind-fake-docker-*")
		if err != nil {
			fakeDockerBinErr = fmt.Errorf("os.MkdirTemp: %w", err)
			return
		}
		if _, err := linkOrCopyExeErr(exe, dir, "docker"); err != nil {
			_ = os.RemoveAll(dir)
			fakeDockerBinErr = err
			return
		}
		fakeDockerBinDir = dir
	})
	if fakeDockerBinErr != nil {
		tb.Fatal(fakeDockerBinErr)
	}
	tb.Setenv("PATH", fakeDockerBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	tb.Setenv("FAKE_DOCKER_SIZE", strconv.Itoa(size))
	tb.Setenv("FAKE_DOCKER_FAIL", failMode)
}

type fakeNode struct {
	name           string
	snapshotterErr error
	blobs          string
	importFn       func(r io.Reader) error
}

func (n *fakeNode) String() string              { return n.name }
func (n *fakeNode) Role() (string, error)       { return "worker", nil }
func (n *fakeNode) IP() (string, string, error) { return "127.0.0.1", "", nil }
func (n *fakeNode) SerialLogs(_ io.Writer) error {
	return nil
}
func (n *fakeNode) Command(name string, args ...string) exec.Cmd {
	return &fakeCmd{node: n, name: name, args: args}
}
func (n *fakeNode) CommandContext(_ context.Context, name string, args ...string) exec.Cmd {
	return &fakeCmd{node: n, name: name, args: args}
}

type fakeCmd struct {
	node   *fakeNode
	name   string
	args   []string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func (c *fakeCmd) SetEnv(...string) exec.Cmd      { return c }
func (c *fakeCmd) SetStdin(r io.Reader) exec.Cmd  { c.stdin = r; return c }
func (c *fakeCmd) SetStdout(w io.Writer) exec.Cmd { c.stdout = w; return c }
func (c *fakeCmd) SetStderr(w io.Writer) exec.Cmd { c.stderr = w; return c }

func (c *fakeCmd) Run() error {
	switch c.name {
	case "containerd":
		if c.node.snapshotterErr != nil {
			return c.node.snapshotterErr
		}
		if c.stdout != nil {
			_, _ = io.WriteString(c.stdout, "version = 2\n[plugins.\"io.containerd.grpc.v1.cri\".containerd]\n  snapshotter = \"overlayfs\"\n")
		}
		return nil
	case "ctr":
		if len(c.args) > 1 && c.args[1] == "content" {
			if c.node.blobs != "" {
				_, _ = io.WriteString(c.stdout, c.node.blobs+"\n")
			}
			return nil
		}
		if c.node.importFn != nil {
			return c.node.importFn(c.stdin)
		}
		_, err := io.Copy(io.Discard, c.stdin)
		return err
	default:
		return fmt.Errorf("unexpected node command: %s %v", c.name, c.args)
	}
}

func runSaveAndLoadWithTimeout(t *testing.T, images []string, targetNodes []nodes.Node) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- saveAndLoad(images, targetNodes)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("saveAndLoad timed out")
		return nil
	}
}

func Test_saveAndLoad(t *testing.T) {
	t.Run("single node streams directly via stdin FD without temp tarball", func(t *testing.T) {
		const archiveSize = 512 * 1024
		images := []string{"example.com/app:v1", "example.com/sidecar:v2"}
		setupFakeDocker(t, archiveSize, "")

		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		fakeCtrPath := linkOrCopyExe(t, exe, t.TempDir(), "fake-ctr")

		// Point temp env vars at a non-existent directory so any fs.TempDir call fails.
		missingTmp := filepath.Join(t.TempDir(), "must-not-be-used")
		t.Setenv("TMPDIR", missingTmp)
		t.Setenv("TMP", missingTmp)
		t.Setenv("TEMP", missingTmp)

		var gotDigest string
		node := &fakeNode{
			name: "node-0",
			importFn: func(r io.Reader) error {
				cmd := osexec.Command(fakeCtrPath)
				cmd.Stdin = r
				out, err := cmd.Output()
				if err != nil {
					return err
				}
				gotDigest = strings.TrimSpace(string(out))
				return nil
			},
		}
		if err := runSaveAndLoadWithTimeout(t, images, []nodes.Node{node}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantDigest := expectedFakeArchiveDigest(images, archiveSize)
		if gotDigest != wantDigest {
			t.Fatalf("got digest %s, want %s", gotDigest, wantDigest)
		}
	})

	t.Run("multiple nodes receive identical archive", func(t *testing.T) {
		const archiveSize = 512 * 1024
		images := []string{"example.com/multi:latest"}
		setupFakeDocker(t, archiveSize, "")

		var mu sync.Mutex
		digests := make([]string, 3)
		targetNodes := make([]nodes.Node, 3)
		for i := range targetNodes {
			i := i
			targetNodes[i] = &fakeNode{
				name: fmt.Sprintf("node-%d", i),
				importFn: func(r io.Reader) error {
					h := sha256.New()
					if _, err := io.Copy(h, r); err != nil {
						return err
					}
					mu.Lock()
					digests[i] = hex.EncodeToString(h.Sum(nil))
					mu.Unlock()
					return nil
				},
			}
		}
		if err := runSaveAndLoadWithTimeout(t, images, targetNodes); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantDigest := expectedFakeArchiveDigest(images, archiveSize)
		for i, d := range digests {
			if d != wantDigest {
				t.Errorf("node %d digest = %s, want %s", i, d, wantDigest)
			}
		}
	})

	t.Run("docker save fails immediately returns RunError with stderr", func(t *testing.T) {
		setupFakeDocker(t, 512*1024, "immediate")
		node := &fakeNode{
			name: "node-0",
			importFn: func(r io.Reader) error {
				n, err := io.Copy(io.Discard, r)
				if err != nil {
					return err
				}
				if n == 0 {
					return errors.New("unexpected EOF")
				}
				return nil
			},
		}
		err := runSaveAndLoadWithTimeout(t, []string{"missing:latest"}, []nodes.Node{node})
		runErr := exec.RunErrorForError(err)
		if runErr == nil || !strings.Contains(string(runErr.Output), "No such image") {
			t.Fatalf("expected *exec.RunError containing 'No such image', got %v", err)
		}
	})

	t.Run("docker save fails midstream returns RunError with stderr", func(t *testing.T) {
		const archiveSize = 512 * 1024
		setupFakeDocker(t, archiveSize, "midstream")
		node := &fakeNode{
			name: "node-0",
			importFn: func(r io.Reader) error {
				n, err := io.Copy(io.Discard, r)
				if err != nil {
					return err
				}
				if n < archiveSize {
					return errors.New("truncated tar archive")
				}
				return nil
			},
		}
		err := runSaveAndLoadWithTimeout(t, []string{"broken:latest"}, []nodes.Node{node})
		runErr := exec.RunErrorForError(err)
		if runErr == nil || !strings.Contains(string(runErr.Output), "unexpected stream failure") {
			t.Fatalf("expected *exec.RunError containing 'unexpected stream failure', got %v", err)
		}
	})

	t.Run("single node early success drains cleanly", func(t *testing.T) {
		setupFakeDocker(t, 2*1024*1024, "")
		node := &fakeNode{
			name: "node-0",
			importFn: func(r io.Reader) error {
				_, err := io.CopyN(io.Discard, r, 1024)
				return err
			},
		}
		if err := runSaveAndLoadWithTimeout(t, []string{"app:v1"}, []nodes.Node{node}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("single node cancels hanging docker save on snapshotter error", func(t *testing.T) {
		setupFakeDocker(t, 512*1024, "hang")
		node := &fakeNode{name: "node-0", snapshotterErr: errors.New("containerd down")}
		start := time.Now()
		err := runSaveAndLoadWithTimeout(t, []string{"app:v1"}, []nodes.Node{node})
		if err == nil || !strings.Contains(err.Error(), "failed to detect containerd snapshotter") {
			t.Fatalf("unexpected error: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("expected prompt cancellation, took %v", elapsed)
		}
	})

	t.Run("single node cancels hanging docker save on import error", func(t *testing.T) {
		setupFakeDocker(t, 512*1024, "warn-and-hang")
		node := &fakeNode{
			name: "node-0",
			importFn: func(r io.Reader) error {
				_, _ = io.CopyN(io.Discard, r, 16*1024)
				return errors.New("import failed midstream")
			},
		}
		start := time.Now()
		err := runSaveAndLoadWithTimeout(t, []string{"app:v1"}, []nodes.Node{node})
		if err == nil || !strings.Contains(err.Error(), "failed to load image") {
			t.Fatalf("unexpected error: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("expected prompt cancellation, took %v", elapsed)
		}
	})

	t.Run("single node missing docker binary returns RunError", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		node := &fakeNode{name: "node-0"}
		err := runSaveAndLoadWithTimeout(t, []string{"app:v1"}, []nodes.Node{node})
		if exec.RunErrorForError(err) == nil {
			t.Fatalf("expected *exec.RunError in error chain, got %T: %v", err, err)
		}
	})

	t.Run("empty node list returns nil without invoking docker", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if err := runSaveAndLoadWithTimeout(t, []string{"app:v1"}, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func Test_removeDuplicates(t *testing.T) {
	tests := []struct {
		name  string
		slice []string
		want  []string
	}{
		{
			name:  "empty",
			slice: []string{},
			want:  []string{},
		},
		{
			name:  "all different",
			slice: []string{"one", "two"},
			want:  []string{"one", "two"},
		},
		{
			name:  "one dup",
			slice: []string{"one", "two", "two"},
			want:  []string{"one", "two"},
		},
		{
			name:  "two dup",
			slice: []string{"one", "two", "two", "one"},
			want:  []string{"one", "two"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := removeDuplicates(tt.slice)
			sort.Strings(got)
			sort.Strings(tt.want)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("removeDuplicates() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_sanitizeImage(t *testing.T) {
	tests := []struct {
		name           string
		image          string
		sanitizedImage string
	}{
		{
			image:          "ubuntu:18.04",
			sanitizedImage: "docker.io/library/ubuntu:18.04",
		},
		{
			image:          "custom/ubuntu:18.04",
			sanitizedImage: "docker.io/custom/ubuntu:18.04",
		},
		{
			image:          "registry.k8s.io/kindest/node:latest",
			sanitizedImage: "registry.k8s.io/kindest/node:latest",
		},
		{
			image:          "registry.k8s.io/pause:3.6",
			sanitizedImage: "registry.k8s.io/pause:3.6",
		},
		{
			image:          "baz",
			sanitizedImage: "docker.io/library/baz:latest",
		},
		{
			image:          "other-registry/baz",
			sanitizedImage: "docker.io/other-registry/baz:latest",
		},
		{
			image:          "localhost:5000/baz",
			sanitizedImage: "localhost:5000/baz:latest",
		},
		{
			image:          "localhost:5000/baz:quux",
			sanitizedImage: "localhost:5000/baz:quux",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeImage(tt.image)
			if got != tt.sanitizedImage {
				t.Errorf("sanitizeImage(%s) = %s, want %s", tt.image, got, tt.sanitizedImage)
			}
		})
	}
}

func Test_checkIfImageReTagRequired(t *testing.T) {
	tests := []struct {
		name      string
		imageTags struct {
			tags map[string]bool
			err  error
		}
		imageID        string
		imageName      string
		returnValues   []bool
		sanitizedImage string
	}{
		{
			name: "image is already present",
			imageTags: struct {
				tags map[string]bool
				err  error
			}{
				map[string]bool{
					"docker.io/library/image1:tag1": true,
					"k8s.io/image1:tag1":            true,
				},
				nil,
			},
			imageID:        "sha256:fd3fd9ab134a864eeb7b2c073c0d90192546f597c60416b81fc4166cca47f29a",
			imageName:      "k8s.io/image1:tag1",
			returnValues:   []bool{true, false},
			sanitizedImage: "k8s.io/image1:tag1",
		},
		{
			name: "re-tag is required",
			imageTags: struct {
				tags map[string]bool
				err  error
			}{
				map[string]bool{
					"docker.io/library/image1:tag1": true,
					"k8s.io/image1:tag1":            true,
				},
				nil,
			},
			imageID:        "sha256:fd3fd9ab134a864eeb7b2c073c0d90192546f597c60416b81fc4166cca47f29a",
			imageName:      "k8s.io/image1:tag2",
			returnValues:   []bool{true, true},
			sanitizedImage: "k8s.io/image1:tag2",
		},
		{
			name: "re-tag is required with docker.io prefix",
			imageTags: struct {
				tags map[string]bool
				err  error
			}{
				map[string]bool{
					"docker.io/foo/image1:tag1": true,
				},
				nil,
			},
			imageID:        "sha256:fd3fd9ab134a864eeb7b2c073c0d90192546f597c60416b81fc4166cca47f29a",
			imageName:      "foo/image1:tag2",
			returnValues:   []bool{true, true},
			sanitizedImage: "docker.io/foo/image1:tag2",
		},
		{
			name: "image tag fetch failed",
			imageTags: struct {
				tags map[string]bool
				err  error
			}{
				map[string]bool{},
				errors.New("some runtime error"),
			},
			imageID:        "sha256:fd3fd9ab134a864eeb7b2c073c0d90192546f597c60416b81fc4166cca47f29a",
			imageName:      "k8s.io/image1:tag2",
			returnValues:   []bool{false, false},
			sanitizedImage: "",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// checkIfImageReTagRequired doesn't use the `nodes.Node` type for anything. So
			// passing a nil value here should be fine as the other two functions that use the
			// nodes.Node has been stubbed out already
			exists, reTagRequired, sanitizedImage := checkIfImageReTagRequired(nil, tc.imageID, tc.imageName, func(n nodes.Node, s string) (map[string]bool, error) {
				return tc.imageTags.tags, tc.imageTags.err
			})
			if exists != tc.returnValues[0] || reTagRequired != tc.returnValues[1] || sanitizedImage != tc.sanitizedImage {
				t.Errorf("checkIfImageReTagRequired failed. Expected: [%v,%v,%v], got: [%v, %v, %v]", tc.returnValues[0], tc.returnValues[1], tc.sanitizedImage, exists, reTagRequired, sanitizedImage)
			}
		})
	}
}

func fakeSize(total int) int {
	if os.Getenv("FAKE_DOCKER_FAIL") == "midstream" {
		return total * 2
	}
	return total
}

func Test_skipAndFallback(t *testing.T) {
	setupFakeDocker(t, 4<<20, "")
	for _, reject := range []bool{false, true} {
		var a, b []int64
		n1 := &fakeNode{name: "has", blobs: "sha256:abc", importFn: func(r io.Reader) error {
			n, err := io.Copy(io.Discard, r)
			a = append(a, n)
			if reject && n < 1<<20 {
				return errors.New("content not found")
			}
			return err
		}}
		n2 := &fakeNode{name: "lacks", importFn: func(r io.Reader) error {
			n, err := io.Copy(io.Discard, r)
			b = append(b, n)
			return err
		}}
		if err := runSaveAndLoadWithTimeout(t, []string{"x:1"}, []nodes.Node{n1, n2}); err != nil {
			t.Fatal(err)
		}
		t.Logf("reject=%v has=%v lacks=%v", reject, a, b)
		if a[0] > 1<<20 || (reject && len(a) != 2) || b[len(b)-1] < 4<<20 {
			t.Fatal("wrong bytes")
		}
	}
}
