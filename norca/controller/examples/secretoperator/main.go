// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Command secretoperator is a sample operator of the dynamic secrets of Norca,
// built on the controller/secrets package. Its target system is a table in
// memory: it shows the contract, and the lab tests run against it.
//
// The role config "renew" = "replace" makes a renewal return new values, as a
// certificate operator does; "renewable" = "false" makes the credentials end
// with their lease. A param "fail" refuses the request.
//
// It prints what happens to standard output, without the passwords:
//
//	issued lease=<id> ref=<ref> task=<job>/<group>/<task>
//	renewed ref=<ref>
//	revoked ref=<ref>
//	ended ref=<ref>
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"maps"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/bacanoo-io/norca/norca/controller/secrets"
)

// backend is the target system: the users that exist.
type backend struct {
	lock    sync.Mutex
	byLease map[string]*credential
	refs    map[string]string // the lease of each user
}

// credential is a user with the lease that it belongs to.
type credential struct {
	secrets.Credential
	config map[string]string
	end    time.Time
}

func newBackend() *backend {
	return &backend{byLease: map[string]*credential{}, refs: map[string]string{}}
}

func randomHex() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Issue is idempotent by the lease ID.
func (b *backend) Issue(_ context.Context, req *secrets.IssueRequest) (*secrets.Credential, error) {
	if reason := req.Params["fail"]; reason != "" {
		return nil, &secrets.Invalid{Reason: reason}
	}
	b.lock.Lock()
	defer b.lock.Unlock()
	b.endExpired()
	if cred, ok := b.byLease[req.LeaseID]; ok {
		return cred.answer(), nil
	}
	// The whole lease ID: two leases can begin with the same characters.
	user := "v-" + req.Role + "-" + req.LeaseID
	cred := &credential{config: req.Config, end: req.MaxExpire}
	cred.Items = map[string]string{"username": user, "password": randomHex(), "generation": "1"}
	cred.Ref = user
	if req.Config["renewable"] == "false" {
		no := false
		cred.Renewable = &no
	}
	b.byLease[req.LeaseID] = cred
	b.refs[user] = req.LeaseID
	fmt.Printf("issued lease=%s ref=%s task=%s/%s/%s\n", req.LeaseID, user, req.JobID, req.TaskGroup, req.Task)
	return cred.answer(), nil
}

// answer returns a copy: the caller encodes it while the next call may change
// the credential.
func (c *credential) answer() *secrets.Credential {
	out := c.Credential
	out.Items = maps.Clone(c.Items)
	return &out
}

// endExpired removes the users whose lease has reached its maximum life: the
// leader does not name them to Revoke any more. A real operator calls this
// periodically, and gives the target system the end of the user too if it can.
func (b *backend) endExpired() {
	now := time.Now()
	for lease, cred := range b.byLease {
		if !cred.end.IsZero() && now.After(cred.end) {
			b.remove(lease, cred)
			fmt.Printf("ended ref=%s\n", cred.Ref)
		}
	}
}

func (b *backend) remove(lease string, cred *credential) {
	delete(b.refs, cred.Ref)
	delete(b.byLease, lease)
}

// Renew extends a credential, or replaces it with the "replace" config.
func (b *backend) Renew(_ context.Context, req *secrets.RenewRequest) (*secrets.Renewal, error) {
	b.lock.Lock()
	defer b.lock.Unlock()
	b.endExpired()
	fmt.Printf("renewed ref=%s\n", req.Ref)
	cred, ok := b.byLease[req.LeaseID]
	if !ok || cred.config["renew"] != "replace" {
		return &secrets.Renewal{}, nil
	}
	generation := 0
	_, _ = fmt.Sscan(cred.Items["generation"], &generation)
	cred.Items = map[string]string{"username": cred.Items["username"], "password": randomHex(),
		"generation": fmt.Sprint(generation + 1)}
	cred.end = time.Now().Add(time.Hour)
	return &secrets.Renewal{Items: maps.Clone(cred.Items), Expires: cred.end}, nil
}

// Revoke removes the users of the list; unknown ones are ignored. A
// reference is the lease ID when the leader never got the answer of the
// issue, so a user is found by its lease ID too.
func (b *backend) Revoke(_ context.Context, req *secrets.RevokeRequest) error {
	b.lock.Lock()
	defer b.lock.Unlock()
	b.endExpired()
	for ref := range req.Revoked {
		lease := ref
		if l, ok := b.refs[ref]; ok {
			lease = l
		}
		cred, ok := b.byLease[lease]
		if !ok {
			continue
		}
		b.remove(lease, cred)
		fmt.Printf("revoked ref=%s\n", cred.Ref)
	}
	return nil
}

func main() {
	addr := flag.String("addr", ":"+os.Getenv("NORCA_PORT_api"), "address to listen on")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := secrets.Serve(ctx, *addr, secrets.TLSFromEnv(), newBackend()); err != nil {
		log.Fatal(err)
	}
}
