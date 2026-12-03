package desktop

import (
	"os"
	"os/exec"
	"path/filepath"
)

// Browser is an installed Chromium-family browser. Name also names its profile
// directory: two browsers must never share one profile.
type Browser struct {
	Name string
	Path string
}

type browserSpec struct {
	name string
	// Absolute paths, or bare names to look up on PATH.
	paths []string
}

// FindBrowser returns the first installed browser of this platform's list,
// or nil.
func FindBrowser() *Browser {
	for _, spec := range browserSpecs() {
		for _, p := range spec.paths {
			if p == "" {
				continue
			}
			if !filepath.IsAbs(p) {
				if found, err := exec.LookPath(p); err == nil {
					return &Browser{spec.name, found}
				}
				continue
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return &Browser{spec.name, p}
			}
		}
	}
	return nil
}
