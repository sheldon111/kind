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

// Package load implements the `load` command
package load

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/cluster/nodes"
	"sigs.k8s.io/kind/pkg/cluster/nodeutils"
	"sigs.k8s.io/kind/pkg/cmd"
	"sigs.k8s.io/kind/pkg/cmd/kind/internal/completion"
	"sigs.k8s.io/kind/pkg/errors"
	"sigs.k8s.io/kind/pkg/exec"
	"sigs.k8s.io/kind/pkg/log"

	"sigs.k8s.io/kind/pkg/internal/cli"
	"sigs.k8s.io/kind/pkg/internal/runtime"
)

type (
	imageTagFetcher func(nodes.Node, string) (map[string]bool, error)
)

type flagpole struct {
	Name  string
	Nodes []string
}

// NewCommand returns a new cobra.Command for loading an image into a cluster
func NewCommand(logger log.Logger, streams cmd.IOStreams) *cobra.Command {
	flags := &flagpole{}
	cmd := &cobra.Command{
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) < 1 {
				return errors.New("a list of image names is required")
			}
			return nil
		},
		Use:   "docker-image <IMAGE> [IMAGE...]",
		Short: "Loads docker images from host into nodes",
		Long:  "Loads docker images from host into all or specified nodes by name",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runE(logger, flags, args)
		},
	}
	cmd.Flags().StringVarP(
		&flags.Name,
		"name",
		"n",
		cli.DefaultName(),
		cli.NameFlagHelp,
	)
	cmd.Flags().StringSliceVar(
		&flags.Nodes,
		"nodes",
		nil,
		"comma separated list of nodes to load images into",
	)
	cobra.CheckErr(cmd.RegisterFlagCompletionFunc("name", completion.ClusterNames(logger)))
	return cmd
}

func runE(logger log.Logger, flags *flagpole, args []string) error {
	provider := cluster.NewProvider(
		cluster.ProviderWithLogger(logger),
		runtime.GetDefault(logger),
	)

	// Check that the image exists locally and gets its ID, if not return error
	imageNames := removeDuplicates(args)
	var imageIDs []string
	for _, imageName := range imageNames {
		imageID, err := imageID(imageName)
		if err != nil {
			return fmt.Errorf("image: %q not present locally", imageName)
		}
		imageIDs = append(imageIDs, imageID)
	}

	// Check if the cluster nodes exist
	nodeList, err := provider.ListInternalNodes(flags.Name)
	if err != nil {
		return err
	}
	if len(nodeList) == 0 {
		return fmt.Errorf("no nodes found for cluster %q", flags.Name)
	}

	// map cluster nodes by their name
	nodesByName := map[string]nodes.Node{}
	for _, node := range nodeList {
		// TODO(bentheelder): this depends on the fact that ListByCluster()
		// will have name for nameOrId.
		nodesByName[node.String()] = node
	}

	// pick only the user selected nodes and ensure they exist
	// the default is all nodes unless flags.Nodes is set
	candidateNodes := nodeList
	if len(flags.Nodes) > 0 {
		candidateNodes = []nodes.Node{}
		for _, name := range flags.Nodes {
			node, ok := nodesByName[name]
			if !ok {
				return fmt.Errorf("unknown node: %q", name)
			}
			candidateNodes = append(candidateNodes, node)
		}
	}

	// pick only the nodes that don't have the image
	selectedNodes := map[string]nodes.Node{}
	for i, imageName := range imageNames {
		imageID := imageIDs[i]
		processed := false
		for _, node := range candidateNodes {
			exists, reTagRequired, sanitizedImageName := checkIfImageReTagRequired(node, imageID, imageName, nodeutils.ImageTags)
			if exists && !reTagRequired {
				continue
			}

			if reTagRequired {
				// We will try to re-tag the image. If the re-tag fails, we will fall back to the default behavior of loading
				// the images into the nodes again
				logger.V(0).Infof("Image with ID: %s already present on the node %s but is missing the tag %s. re-tagging...", imageID, node.String(), sanitizedImageName)
				if err := nodeutils.ReTagImage(node, imageID, sanitizedImageName); err != nil {
					logger.Errorf("failed to re-tag image on the node %s due to an error %s. Will load it instead...", node.String(), err)
					selectedNodes[node.String()] = node
				} else {
					processed = true
				}
				continue
			}
			id, err := nodeutils.ImageID(node, imageName)
			if err != nil || id != imageID {
				selectedNodes[node.String()] = node
				logger.V(0).Infof("Image: %q with ID %q not yet present on node %q, loading...", imageName, imageID, node.String())
			}
			continue
		}
		if len(selectedNodes) == 0 && !processed {
			logger.V(0).Infof("Image: %q with ID %q found to be already present on all nodes.", imageName, imageID)
		}
	}

	// return early if no node needs the image
	if len(selectedNodes) == 0 {
		return nil
	}

	selectedNodeList := make([]nodes.Node, 0, len(selectedNodes))
	for _, selectedNode := range selectedNodes {
		selectedNodeList = append(selectedNodeList, selectedNode)
	}
	return saveAndLoad(imageNames, selectedNodeList)
}

// minSkippableBlobSize keeps manifests and configs in the stream: they are
// needed to import the image, and are far smaller than this. Layers cannot be
// identified exactly, as docker save writes the image index after the blobs.
const minSkippableBlobSize = 1 << 20

// saveAndLoad loads the images, leaving out layers a node already has. If that
// fails it loads the full images.
func saveAndLoad(imageNames []string, selectedNodes []nodes.Node) error {
	nodeBlobs := make([]map[string]bool, len(selectedNodes))
	listFns := []func() error{}
	for i, node := range selectedNodes {
		i, node := i, node // capture loop variables
		listFns = append(listFns, func() error {
			nodeBlobs[i] = listBlobs(node)
			return nil
		})
	}
	_ = errors.UntilErrorConcurrent(listFns)

	skipped, err := streamImages(imageNames, selectedNodes, nodeBlobs)
	if err != nil && skipped {
		_, err = streamImages(imageNames, selectedNodes, make([]map[string]bool, len(selectedNodes)))
	}
	return err
}

// listBlobs returns the archive paths of the blobs in the node's content store,
// or nothing if they cannot be listed.
func listBlobs(node nodes.Node) map[string]bool {
	lines, err := exec.OutputLines(node.Command("ctr", "--namespace=k8s.io", "content", "ls", "--quiet"))
	if err != nil {
		return nil
	}
	blobs := map[string]bool{}
	for _, digest := range lines {
		blobs["blobs/"+strings.Replace(digest, ":", "/", 1)] = true
	}
	return blobs
}

// copyMissingBlobs copies the image archive to every node's writer, leaving out
// the large blobs which that node already has.
func copyMissingBlobs(archive io.Reader, writers []*os.File, nodeBlobs []map[string]bool) (skipped bool, err error) {
	tarWriters := make([]*tar.Writer, len(writers))
	for i, w := range writers {
		tarWriters[i] = tar.NewWriter(w)
	}
	tr := tar.NewReader(archive)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return skipped, errors.Wrap(err, "failed to read image archive")
		}
		dsts := []io.Writer{}
		for i, tw := range tarWriters {
			if hdr.Size >= minSkippableBlobSize && nodeBlobs[i][hdr.Name] {
				skipped = true
				continue
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return skipped, errors.Wrap(err, "failed to write image archive")
			}
			dsts = append(dsts, tw)
		}
		if _, err := io.Copy(io.MultiWriter(dsts...), tr); err != nil {
			return skipped, errors.Wrap(err, "failed to copy image archive")
		}
	}
	for _, tw := range tarWriters {
		if err := tw.Close(); err != nil {
			return skipped, errors.Wrap(err, "failed to write image archive")
		}
	}
	// Drain any trailing padding so that docker save exits cleanly.
	_, err = io.Copy(io.Discard, archive)
	return skipped, err
}

// streamImages streams a single `docker save` to every node at once, without a
// temporary tarball. All nodes receive the stream at the pace of the slowest.
// It returns whether any blobs in nodeBlobs were left out.
func streamImages(imageNames []string, selectedNodes []nodes.Node, nodeBlobs []map[string]bool) (skipped bool, err error) {
	if len(selectedNodes) == 0 {
		return false, nil
	}

	var readers, writers []*os.File
	closeAll := func(files []*os.File) {
		for _, f := range files {
			_ = f.Close()
		}
	}
	defer func() { closeAll(readers); closeAll(writers) }()

	loadFns := []func() error{}
	for _, node := range selectedNodes {
		node := node // capture loop variable
		pr, pw, err := os.Pipe()
		if err != nil {
			return false, errors.Wrap(err, "failed to create pipe")
		}
		readers = append(readers, pr)
		writers = append(writers, pw)
		loadFns = append(loadFns, func() error {
			if err := nodeutils.LoadImageArchive(node, pr); err != nil {
				return err
			}
			// Drain any unread trailing tar padding so the other nodes are not blocked.
			_, _ = io.Copy(io.Discard, pr)
			return nil
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use os/exec directly instead of pkg/exec.LocalCmd, which buffers all
	// stdout into memory for RunError.
	cmd := osexec.CommandContext(ctx, "docker", append([]string{"save"}, imageNames...)...)
	archiveReader, archiveWriter := io.Pipe()
	cmd.Stdout = archiveWriter
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second

	var copyErr error
	copyDone := make(chan struct{})
	go func() {
		skipped, copyErr = copyMissingBlobs(archiveReader, writers, nodeBlobs)
		_ = archiveReader.CloseWithError(copyErr)
		closeAll(writers)
		close(copyDone)
	}()

	saveErrCh := make(chan error, 1)
	go func() {
		err := cmd.Run()
		_ = archiveWriter.Close()
		if err != nil {
			err = errors.WithStack(&exec.RunError{
				Command: cmd.Args,
				Output:  stderr.Bytes(),
				Inner:   err,
			})
		}
		saveErrCh <- err
	}()

	loadErr := errors.UntilErrorConcurrent(loadFns)
	if loadErr == nil {
		<-copyDone
		if saveErr := <-saveErrCh; saveErr != nil {
			return skipped, saveErr
		}
		return skipped, copyErr
	}

	// Wait briefly for an already-failing docker save to exit before cancelling.
	// Readers stay open until then so that docker save does not fail with EPIPE.
	graceTimer := time.AfterFunc(100*time.Millisecond, func() {
		cancel()
		closeAll(readers)
	})
	defer graceTimer.Stop()
	saveErr := <-saveErrCh
	<-copyDone
	// Once cancelled, saveErr only reports that we killed docker save.
	if saveErr != nil && ctx.Err() == nil {
		return skipped, saveErr
	}
	return skipped, loadErr
}

// imageID return the Id of the container image
func imageID(containerNameOrID string) (string, error) {
	cmd := exec.Command("docker", "image", "inspect",
		"-f", "{{ .Id }}",
		containerNameOrID, // ... against the container
	)
	lines, err := exec.OutputLines(cmd)
	if err != nil {
		return "", err
	}
	if len(lines) != 1 {
		return "", errors.Errorf("Docker image ID should only be one line, got %d lines", len(lines))
	}
	return lines[0], nil
}

// removeDuplicates removes duplicates from a string slice
func removeDuplicates(slice []string) []string {
	result := []string{}
	seenKeys := make(map[string]struct{})
	for _, k := range slice {
		if _, seen := seenKeys[k]; !seen {
			result = append(result, k)
			seenKeys[k] = struct{}{}
		}
	}
	return result
}

// checkIfImageExists makes sure we only perform the reverse lookup of the ImageID to tag map
func checkIfImageReTagRequired(node nodes.Node, imageID, imageName string, tagFetcher imageTagFetcher) (exists, reTagRequired bool, sanitizedImage string) {
	tags, err := tagFetcher(node, imageID)
	if len(tags) == 0 || err != nil {
		exists = false
		return
	}
	exists = true
	sanitizedImage = sanitizeImage(imageName)
	if ok := tags[sanitizedImage]; ok {
		reTagRequired = false
		return
	}
	reTagRequired = true
	return
}

// sanitizeImage is a helper to return human readable image name
// This is a modified version of the same function found under providers/podman/images.go
func sanitizeImage(image string) (sanitizedName string) {
	const (
		defaultDomain    = "docker.io/"
		officialRepoName = "library"
	)
	sanitizedName = image

	if !strings.ContainsRune(image, '/') {
		sanitizedName = officialRepoName + "/" + image
	}

	i := strings.IndexRune(sanitizedName, '/')
	if i == -1 || (!strings.ContainsAny(sanitizedName[:i], ".:") && sanitizedName[:i] != "localhost") {
		sanitizedName = defaultDomain + sanitizedName
	}

	if !hasTag(sanitizedName) && !strings.ContainsRune(sanitizedName, '@') {
		sanitizedName += ":latest"
	}

	return
}

func hasTag(image string) bool {
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	return lastColon > lastSlash
}
