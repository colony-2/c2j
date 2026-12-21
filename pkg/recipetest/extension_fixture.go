package recipetest

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/colony-2/c2j/internal/preparedtest"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
)

func loadExtensionManifests(rootPath string, runtime *RuntimeCase) (map[string]preparedtest.Manifest, []Issue) {
	if runtime == nil || len(runtime.ExtensionManifests) == 0 {
		return nil, nil
	}
	const field = "case.runtime.extension_manifests"
	const code = "invalid_extension_manifest"
	if rootPath == "" {
		return nil, []Issue{{Code: code, Field: field, Message: "a suite fixture directory is required"}}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, []Issue{{Code: code, Field: field, Message: err.Error()}}
	}
	defer root.Close()
	bindings := make(map[string]preparedtest.Manifest, len(runtime.ExtensionManifests))
	var issues []Issue
	for _, selector := range slices.Sorted(maps.Keys(runtime.ExtensionManifests)) {
		name := runtime.ExtensionManifests[selector]
		manifest, err := readExtensionManifest(root, selector, name)
		if err != nil {
			issues = append(issues, Issue{Code: code, Field: fmt.Sprintf("%s[%q]", field, selector), Message: err.Error()})
			continue
		}
		bindings[selector] = manifest
	}
	return bindings, issues
}

func readExtensionManifest(root *os.Root, selector, name string) (preparedtest.Manifest, error) {
	if err := extops.ValidateFixtureSelector(selector); err != nil {
		return preparedtest.Manifest{}, err
	}
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:") || path.Base(name) != "op.yaml" {
		return preparedtest.Manifest{}, fmt.Errorf("fixture %q must be a suite-relative path to op.yaml", name)
	}
	info, err := root.Stat(name)
	if err != nil {
		return preparedtest.Manifest{}, fmt.Errorf("stat extension manifest fixture: %w", err)
	}
	if !info.Mode().IsRegular() {
		return preparedtest.Manifest{}, fmt.Errorf("extension manifest fixture %q must be a regular file", name)
	}
	data, err := root.ReadFile(name)
	if err != nil {
		return preparedtest.Manifest{}, fmt.Errorf("read extension manifest fixture: %w", err)
	}
	manifest := preparedtest.Manifest{Path: name, Data: data}
	if _, err := extops.ResolveFixtureManifest(selector, manifest); err != nil {
		return preparedtest.Manifest{}, fmt.Errorf("invalid extension manifest fixture: %w", err)
	}
	return manifest, nil
}
