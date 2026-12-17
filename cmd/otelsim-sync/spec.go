package main

import (
	"bytes"
	"os"

	"clickcannon/internal/otelsim/catalog"
	"clickcannon/internal/otelsim/spec"
)

// writeDefaultSpec regenerates the default spec from the catalog: every unit,
// metric and event listed and enabled. The file is only rewritten when its
// content changes.
func writeDefaultSpec(cat *catalog.Catalog, path string) error {
	out := spec.Render(spec.Default(cat), cat)
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, out) {
		return nil
	}
	return os.WriteFile(path, out, 0o644)
}
