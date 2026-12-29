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

package patch

import (
	"sigs.k8s.io/yaml"

	"sigs.k8s.io/kind/pkg/errors"
	"sigs.k8s.io/kind/pkg/log"
)

type mergePatch struct {
	raw       string    // the original raw data
	json      []byte    // the processed data (in JSON form)
	matchInfo matchInfo // for matching resources
}

func parseMergePatches(rawPatches []string, logger log.Logger) ([]mergePatch, error) {
	// split document streams before trying to parse them
	splitRawPatches := make([]string, 0, len(rawPatches))
	for _, raw := range rawPatches {
		splitRaw, err := splitYAMLDocuments(raw)
		if err != nil {
			return nil, err
		}
		splitRawPatches = append(splitRawPatches, splitRaw...)
	}
	patches := make([]mergePatch, 0, len(splitRawPatches))
	for _, raw := range splitRawPatches {
		rawBytes := []byte(raw)
		var info matchInfo
		jsonBytes, err := yaml.YAMLToJSONStrict(rawBytes)
		if err != nil {
			var metaErr error
			info, metaErr = parseYAMLMatchInfo(raw)
			if metaErr != nil {
				return nil, errors.WithStack(metaErr)
			}
			logger.Warnf("Failed to strictly convert patch of kind %s to json: \"%v\". "+
				"Trying more permissive conversion.",
				info.Kind,
				err,
			)
			jsonBytes, err = yaml.YAMLToJSON(rawBytes)
			if err != nil {
				return nil, errors.WithStack(err)
			}
		} else {
			info, err = parseJSONMatchInfo(jsonBytes, raw)
			if err != nil {
				return nil, errors.WithStack(err)
			}
		}
		patches = append(patches, mergePatch{
			raw:       raw,
			json:      jsonBytes,
			matchInfo: info,
		})
	}
	return patches, nil
}
