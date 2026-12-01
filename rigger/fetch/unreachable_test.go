// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/source"
)

// A repository that can't be reached is dialled once per run: an install of
// many releases from a bundle on a network that drops packets waited for
// each. The error of the first dial is the answer for the rest of the run,
// still one the cache serves for; the next run dials again.
func TestFetcher_UnreachableDialledOnce(t *testing.T) {
	t.Parallel()

	const again = "not dialled again in this run"

	cache := t.TempDir()
	f := New(cache)
	req := source.Request{Kind: source.KindGit, Repository: "http://127.0.0.1:1/acme/modules", TagPrefix: "web/v"}

	_, first := f.Versions(t.Context(), req)
	if !unreachable(t.Context(), first) || strings.Contains(first.Error(), again) {
		t.Fatalf("Versions() = %v, want the dial that failed", first)
	}

	_, second := f.Versions(t.Context(), req)
	if !unreachable(t.Context(), second) || !strings.Contains(second.Error(), again) {
		t.Errorf("Versions() once more = %v, want the error of the first dial, not dialled again", second)
	}

	if _, next := New(cache).Versions(t.Context(), req); next == nil || strings.Contains(next.Error(), again) {
		t.Errorf("Versions() of the next run = %v, want it dialled again", next)
	}
}
