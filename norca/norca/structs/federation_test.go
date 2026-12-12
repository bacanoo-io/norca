// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

var (
	fedDigestA = "sha256:" + strings.Repeat("a", 64)
	fedDigestB = "sha256:" + strings.Repeat("b", 64)
)

func TestFederationPointer_Compare(t *testing.T) {
	ci.Parallel(t)

	tests := []struct {
		name     string
		a, b     FederationPointer
		expected int
	}{
		{"lower epoch wins over higher version", FederationPointer{Epoch: 1, Version: 9}, FederationPointer{Epoch: 2, Version: 1}, -1},
		{"versions compare as numbers", FederationPointer{Epoch: 2, Version: 11}, FederationPointer{Epoch: 2, Version: 9}, 1},
		{"digest does not decide", FederationPointer{Epoch: 2, Version: 3, Digest: fedDigestA}, FederationPointer{Epoch: 2, Version: 3, Digest: fedDigestB}, 0},
		{"object does not decide", FederationPointer{Epoch: 2, Version: 3, Object: "x"}, FederationPointer{Epoch: 2, Version: 3, Object: "y"}, 0},
		{"after a move the raised epoch is greater", FederationPointer{Epoch: 4, Version: 11}, FederationPointer{Epoch: 3, Version: 12}, 1},
		{"reverse of the move", FederationPointer{Epoch: 3, Version: 12}, FederationPointer{Epoch: 4, Version: 11}, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must.Eq(t, tt.expected, tt.a.Compare(tt.b))
		})
	}
}

func TestFederationPointer_Validate(t *testing.T) {
	ci.Parallel(t)

	good := FederationPointer{
		Epoch:   2,
		Version: 3,
		Digest:  fedDigestA,
		Object:  FederationObjectName(2, 3, fedDigestA),
	}
	promoted := FederationPointer{Epoch: 3, Version: 5, Digest: fedDigestA, Object: "2.5-" + fedDigestA}

	tests := []struct {
		name    string
		mutate  func(p FederationPointer) FederationPointer
		pointer *FederationPointer
		wantErr bool
	}{
		{name: "good", pointer: &good},
		{name: "promoted keeps the object of the lower epoch", pointer: &promoted},
		{name: "epoch zero", wantErr: true, mutate: func(p FederationPointer) FederationPointer { p.Epoch = 0; return p }},
		{name: "version zero", wantErr: true, mutate: func(p FederationPointer) FederationPointer { p.Version = 0; return p }},
		{name: "other digest algorithm", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Digest = "md5:" + strings.Repeat("a", 32)
			return p
		}},
		{name: "short digest", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Digest = "sha256:abc"
			return p
		}},
		{name: "uppercase digest", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Digest = "sha256:" + strings.Repeat("A", 64)
			return p
		}},
		{name: "object of another version", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Object = FederationObjectName(2, 4, fedDigestA)
			return p
		}},
		{name: "object of another digest", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Object = FederationObjectName(2, 3, fedDigestB)
			return p
		}},
		{name: "object of a higher epoch", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Object = FederationObjectName(3, 3, fedDigestA)
			return p
		}},
		{name: "object that does not parse", wantErr: true, mutate: func(p FederationPointer) FederationPointer {
			p.Object = "garbage"
			return p
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := good
			if tt.pointer != nil {
				p = *tt.pointer
			}
			if tt.mutate != nil {
				p = tt.mutate(p)
			}
			if tt.wantErr {
				must.Error(t, p.Validate())
				return
			}
			must.NoError(t, p.Validate())
		})
	}
}

func TestFederationObjectName_RoundTrip(t *testing.T) {
	ci.Parallel(t)

	name := FederationObjectName(2, 17, fedDigestA)
	must.Eq(t, "2.17-"+fedDigestA, name)

	epoch, version, digest, err := ParseFederationObjectName(name)
	must.NoError(t, err)
	must.Eq(t, uint64(2), epoch)
	must.Eq(t, uint64(17), version)
	must.Eq(t, fedDigestA, digest)

	for _, bad := range []string{"", "2.17", "x.1-" + fedDigestA, "2.x-" + fedDigestA, "2-" + fedDigestA, "2.17-"} {
		_, _, _, err := ParseFederationObjectName(bad)
		must.Error(t, err, must.Sprintf("name %q", bad))
	}
}

func TestFederationHistoryKey_RoundTrip(t *testing.T) {
	ci.Parallel(t)

	key := FederationHistoryKey(2, 17)
	must.Eq(t, "history.2.17", key)

	epoch, version, err := ParseFederationHistoryKey(key)
	must.NoError(t, err)
	must.Eq(t, uint64(2), epoch)
	must.Eq(t, uint64(17), version)

	for _, bad := range []string{"", "current", "history.2", "history.x.1", "history.2.x", "history.2.17.3", "hist.2.17"} {
		_, _, err := ParseFederationHistoryKey(bad)
		must.Error(t, err, must.Sprintf("key %q", bad))
	}
}

func TestFederationHistoryEntry_Validate(t *testing.T) {
	ci.Parallel(t)

	keyA := "sha256:" + strings.Repeat("a", 64)
	keyB := "sha256:" + strings.Repeat("b", 64)
	now := time.Now().UTC()

	tests := []struct {
		name  string
		entry FederationHistoryEntry
		ok    bool
	}{
		{"one key", FederationHistoryEntry{Signer: keyA, Time: now}, true},
		{"two sorted keys", FederationHistoryEntry{Signer: keyA + "," + keyB, Message: "m", Time: now}, true},
		{"unsorted keys", FederationHistoryEntry{Signer: keyB + "," + keyA, Time: now}, false},
		{"repeated key", FederationHistoryEntry{Signer: keyA + "," + keyA, Time: now}, false},
		{"uppercase hex", FederationHistoryEntry{Signer: "sha256:" + strings.Repeat("A", 64), Time: now}, false},
		{"free text signer", FederationHistoryEntry{Signer: "x", Time: now}, false},
		{"empty signer", FederationHistoryEntry{Time: now}, false},
		{"empty key in list", FederationHistoryEntry{Signer: keyA + ",", Time: now}, false},
		{"zero time", FederationHistoryEntry{Signer: keyA}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.entry.Validate()
			if tc.ok {
				must.NoError(t, err)
			} else {
				must.Error(t, err)
			}
		})
	}
}

func TestBusAssetToken(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, "a_b", BusAssetToken("a.b"))
	must.Eq(t, "us-east_1", BusAssetToken("us-east_1"))
	must.Eq(t, "a_b_c", BusAssetToken("a b>c"))
}
