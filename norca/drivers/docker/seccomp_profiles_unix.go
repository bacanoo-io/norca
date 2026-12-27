// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// checkOnlyRootWrites returns an error when anyone but root can write to the file path
// or put another one in its place. A link is refused, as each step of its way would have
// to be checked too.
func checkOnlyRootWrites(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a link: list the path that it leads to", p)
		}
		if stat, ok := fi.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
			return fmt.Errorf("%s is not of root", p)
		}
		// In a sticky directory only root can exchange what is of root
		sticky := p != path && fi.Mode()&os.ModeSticky != 0
		if fi.Mode().Perm()&0o022 != 0 && !sticky {
			return fmt.Errorf("others than root can write to %s (mode %#o)", p, fi.Mode().Perm())
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}
