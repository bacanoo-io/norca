// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca/norca/controller/secrets"
	"github.com/shoenig/test/must"
)

// The leader revokes by the lease ID when it never got the answer of the
// issue: the user created for that lease must go.
func TestRevoke_ByLeaseID(t *testing.T) {
	ctx := context.Background()
	b := newBackend()
	lease := "0123456789abcdef"
	if _, err := b.Issue(ctx, &secrets.IssueRequest{Role: "app", LeaseID: lease}); err != nil {
		t.Fatal(err)
	}
	other, err := b.Issue(ctx, &secrets.IssueRequest{Role: "app", LeaseID: "fedcba9876543210"})
	if err != nil {
		t.Fatal(err)
	}

	revoked := map[string]time.Time{lease: time.Now().Add(time.Hour), "unknown": time.Now().Add(time.Hour)}
	if err := b.Revoke(ctx, &secrets.RevokeRequest{Revoked: revoked}); err != nil {
		t.Fatal(err)
	}
	if n := len(b.byLease); n != 1 {
		t.Fatalf("%d credentials are left after the revoke by lease ID, expected 1", n)
	}
	if len(b.refs) != 1 {
		t.Fatalf("leftovers: refs=%d", len(b.refs))
	}

	// Revoking by the reference still works, and repeating it is harmless.
	for range 2 {
		err := b.Revoke(ctx, &secrets.RevokeRequest{Revoked: map[string]time.Time{other.Ref: time.Now()}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(b.byLease) != 0 || len(b.refs) != 0 {
		t.Fatalf("leftovers: byLease=%d refs=%d", len(b.byLease), len(b.refs))
	}
}

// The handler only requires a lease ID that is not empty.
func TestIssue_ShortLeaseID(t *testing.T) {
	b := newBackend()
	cred, err := b.Issue(context.Background(), &secrets.IssueRequest{Role: "app", LeaseID: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if cred.Ref != "v-app-abc" {
		t.Fatalf("ref %q", cred.Ref)
	}
}

func issue(t *testing.T, b *backend, lease string, config map[string]string, life time.Duration) *secrets.Credential {
	t.Helper()
	cred, err := b.Issue(t.Context(), &secrets.IssueRequest{
		LeaseID: lease, Role: "app", Config: config, MaxExpire: time.Now().Add(life)})
	must.NoError(t, err)
	return cred
}

// The leader names a revoked credential only until its lease has reached its
// maximum life, so the operator ends the others itself.
func TestBackend_CredentialEndsWithItsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBackend()
		issue(t, b, "lease-1", nil, time.Hour)
		issue(t, b, "lease-2", nil, 3*time.Hour)
		time.Sleep(2 * time.Hour)
		must.NoError(t, b.Revoke(t.Context(), &secrets.RevokeRequest{}))
		must.MapLen(t, 1, b.byLease)
		must.MapContainsKey(t, b.byLease, "lease-2")
	})
}

// A replaced credential has an end of its own.
func TestBackend_ReplacedCredentialLivesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBackend()
		issue(t, b, "lease-1", map[string]string{"renew": "replace"}, time.Hour)
		time.Sleep(50 * time.Minute)
		renewal, err := b.Renew(t.Context(), &secrets.RenewRequest{LeaseID: "lease-1", TTL: time.Hour})
		must.NoError(t, err)
		time.Sleep(time.Until(renewal.Expires) - time.Second)
		must.NoError(t, b.Revoke(t.Context(), &secrets.RevokeRequest{}))
		must.MapLen(t, 1, b.byLease)
		time.Sleep(2 * time.Second)
		must.NoError(t, b.Revoke(t.Context(), &secrets.RevokeRequest{}))
		must.MapEmpty(t, b.byLease)
	})
}

func TestBackend_EachLeaseHasItsUser(t *testing.T) {
	b := newBackend()
	first := issue(t, b, "aaaaaaaa-1", nil, time.Hour)
	second := issue(t, b, "aaaaaaaa-2", nil, time.Hour)
	must.NotEq(t, first.Ref, second.Ref)

	must.NoError(t, b.Revoke(t.Context(), &secrets.RevokeRequest{Revoked: map[string]time.Time{first.Ref: time.Now()}}))
	must.MapContainsKey(t, b.byLease, "aaaaaaaa-2")
	must.MapNotContainsKey(t, b.byLease, "aaaaaaaa-1")
}

// The handler encodes an answer while another call may change the credential.
func TestBackend_AnswerIsACopy(t *testing.T) {
	b := newBackend()
	cred := issue(t, b, "lease-1", map[string]string{"renew": "replace"}, time.Hour)
	_, err := b.Renew(t.Context(), &secrets.RenewRequest{LeaseID: "lease-1"})
	must.NoError(t, err)
	must.Eq(t, "1", cred.Items["generation"])
}
