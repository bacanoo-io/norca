// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// missingModules returns the names of kernel modules that are neither loaded nor built
// in, and that the kernel cannot load when they are needed. sys is the directory of
// the loaded ones, lib that of the modules of the running kernel.
func missingModules(sys, lib string, names []string) ([]string, error) {
	var missing []string
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(sys, name)); err != nil {
			missing = append(missing, name)
		}
	}
	for _, list := range []string{"modules.builtin", "modules.dep"} {
		if len(missing) == 0 {
			return nil, nil
		}
		data, err := os.ReadFile(filepath.Join(lib, list))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(data)) {
			// A line is "<path>/<name>.ko", or in the second list also with the way
			// it is packed and the modules that it needs.
			file, _, _ := strings.Cut(strings.TrimSpace(line), ":")
			name, _, _ := strings.Cut(path.Base(file), ".ko")
			name = strings.ReplaceAll(name, "-", "_") // a file can have either
			missing = slices.DeleteFunc(missing, func(m string) bool { return m == name })
		}
	}
	return missing, nil
}
