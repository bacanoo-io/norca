// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// missingRootKeys returns the root keys that something in the state needs and that are not
// among those of the keyring of this server.
func missingRootKeys(store *state.StateStore, have []string) ([]*structs.BackupMissingKey, error) {
	iter, err := store.RootKeyMetas(nil)
	if err != nil {
		return nil, err
	}
	var missing []*structs.BackupMissingKey
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		id := raw.(*structs.RootKeyMeta).KeyID
		if slices.Contains(have, id) {
			continue
		}
		uses, err := store.RootKeyMetaUses(id)
		if err != nil {
			return nil, err
		}
		var needed []string
		for _, use := range []struct {
			count int
			what  string
		}{
			{uses.Variables, "Variables"},
			{uses.Allocations, "workload identities of allocations"},
			{uses.MTLSRoots, "mTLS certificate authorities"},
			{uses.MTLSLinkCA, "link certificate authority"},
			{uses.CertificateAuthorities, "certificate authorities"},
		} {
			if use.count > 0 {
				needed = append(needed, fmt.Sprintf("%s (%d)", use.what, use.count))
			}
		}
		if len(needed) > 0 {
			missing = append(missing, &structs.BackupMissingKey{KeyID: id, NeededFor: strings.Join(needed, ", ")})
		}
	}
	return missing, nil
}

func describeMissingKeys(keys []*structs.BackupMissingKey) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s (needed for %s)", k.KeyID, k.NeededFor))
	}
	return "missing keys: " + strings.Join(parts, ", ")
}
