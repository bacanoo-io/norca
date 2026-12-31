// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"net/rpc"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-set"
)

const (
	// policyCacheSize is the number of ACL policies to keep cached. Policies have a fetching cost
	// so we keep the hot policies cached to reduce the ACL token resolution time.
	policyCacheSize = 64

	// aclCacheSize is the number of ACL objects to keep cached. ACLs have a parsing and
	// construction cost, so we keep the hot objects cached to reduce the ACL token resolution time.
	aclCacheSize = 64

	// tokenCacheSize is the number of bearer tokens, ACL and workload identity,
	// to keep cached. Tokens have a fetching cost, so we keep the hot tokens
	// cached to reduce the lookups.
	tokenCacheSize = 128

	// roleCacheSize is the number of ACL roles to keep cached. Looking up
	// roles requires an RPC call, so we keep the hot roles cached to reduce
	// the number of lookups.
	roleCacheSize = 64
)

// clientACLResolver holds the state required for client resolution
// of ACLs
type clientACLResolver struct {
	// aclCache is used to maintain the parsed ACL objects
	aclCache *structs.ACLCache[*acl.ACL]

	// policyCache is used to maintain the fetched policy objects
	policyCache *structs.ACLCache[*structs.ACLPolicy]

	// tokenCache is used to maintain the fetched token objects
	tokenCache *structs.ACLCache[*structs.AuthenticatedIdentity]

	// roleCache is used to maintain a cache of the fetched ACL roles. Each
	// entry is keyed by the role ID.
	roleCache *structs.ACLCache[*structs.ACLRole]
}

// init is used to setup the client resolver state
func (c *clientACLResolver) init() {
	c.aclCache = structs.NewACLCache[*acl.ACL](aclCacheSize)
	c.policyCache = structs.NewACLCache[*structs.ACLPolicy](policyCacheSize)
	c.tokenCache = structs.NewACLCache[*structs.AuthenticatedIdentity](tokenCacheSize)
	c.roleCache = structs.NewACLCache[*structs.ACLRole](roleCacheSize)
}

// aclSource says where a lookup of a token, its roles and its policies may
// take what it needs.
type aclSource bool

const (
	// cacheFirst takes what is cached and not too old, and also what is too
	// old when no server answers.
	cacheFirst aclSource = false

	// askServers takes nothing from the cache, and asks the leader: another
	// server can be behind, as after its start, and not know a token yet.
	// Without an answer there is an error.
	askServers aclSource = true
)

// ResolveToken is used to translate an ACL Token Secret ID or workload
// identity into an ACL object, nil if ACLs are disabled, or an error.
func (c *Client) ResolveToken(bearerToken string) (*acl.ACL, error) {
	a, _, err := c.resolveTokenAndACL(bearerToken, cacheFirst)
	return a, err
}

func (c *Client) resolveTokenAndACL(bearerToken string, from aclSource) (*acl.ACL, *structs.AuthenticatedIdentity, error) {
	// Fast-path if ACLs are disabled
	if !c.GetConfig().ACLEnabled {
		return nil, nil, nil
	}
	defer metrics.MeasureSince([]string{"client", "acl", "resolve_token"}, time.Now())

	aclObj, ident, err := c.resolveTokenFrom(bearerToken, from)
	var stale *staleTokenError
	if errors.As(err, &stale) {
		// What the refused lookup asked for came from the cache, and the
		// token or a role of it has changed since. Nothing of it is cached
		// any more, so the servers say what the token is now.
		aclObj, ident, err = c.resolveTokenFrom(bearerToken, from)
	}
	return aclObj, ident, err
}

// staleTokenError is the refusal of a lookup that was made for a token by
// what the cache said of it. The token and its roles have left the cache.
type staleTokenError struct{ err error }

func (e *staleTokenError) Error() string { return e.err.Error() }
func (e *staleTokenError) Unwrap() error { return e.err }

// forgetToken takes a token and its roles out of the cache, after the servers
// refused a lookup for it.
func (c *Client) forgetToken(bearerToken string, roles []*structs.ACLTokenRoleLink, err error) error {
	c.tokenCache.Remove(bearerToken)
	for _, role := range roles {
		c.roleCache.Remove(role.ID)
	}
	return &staleTokenError{err: err}
}

// noServerDecided reports whether it is certain that no server has decided on
// the credential of a call that failed with err. Only then may the client go
// on with what it has cached. Every other error counts as a refusal, also one
// that is not known here: the caller may have lost its rights.
func (c *Client) noServerDecided(err error) bool {
	// The error of a server comes as a text of this type. A call that failed
	// before the answer, on the way or in the client, has another one.
	var answer rpc.ServerError
	answered := errors.As(err, &answer)

	if c.GetConfig().RPCHandler != nil {
		// The server is in this process and always answers, once the client
		// calls it.
		answered = !errors.Is(err, noServersErr) &&
			!errors.Is(err, errNotRegistered) &&
			!errors.Is(err, errShuttingDown)
	}
	if !answered {
		return true
	}

	// A server that has no leader to ask did not look at the credential.
	return structs.IsErrNoLeader(err) ||
		strings.Contains(err.Error(), structs.ErrNotReadyForConsistentReads.Error())
}

// resolveTokenFrom resolves a token with what from allows to take from the
// cache, and asks the servers for the rest.
func (c *Client) resolveTokenFrom(bearerToken string, from aclSource) (*acl.ACL, *structs.AuthenticatedIdentity, error) {
	// Resolve the token value
	ident, err := c.resolveTokenValue(bearerToken, from)
	if err != nil {
		return nil, nil, err
	}

	// Only allow ACLs and workload identities to call client RPCs
	if ident.ACLToken == nil && ident.Claims == nil {
		return nil, nil, structs.ErrTokenNotFound
	}

	// Give the token expiry some slight leeway in case the client and server
	// clocks are skewed.
	if ident.IsExpired(time.Now().Add(2 * time.Second)) {
		return nil, nil, structs.ErrTokenExpired
	}

	var policies []*structs.ACLPolicy

	// Resolve token policies
	if token := ident.ACLToken; token != nil {
		// Check if this is a management token
		if ident.ACLToken.Type == structs.ACLManagementToken {
			return acl.ManagementACL, ident, nil
		}

		// Resolve the policy links within the token ACL roles.
		policyNames, err := c.resolveTokenACLRoles(bearerToken, token.Roles, from)
		if err != nil {
			if !c.noServerDecided(err) {
				err = c.forgetToken(bearerToken, token.Roles, err)
			}
			return nil, nil, err
		}

		// Generate a slice of all policy names included within the token, taken
		// from both the ACL roles and the direct assignments.
		policyNames = append(policyNames, token.Policies...)

		// Resolve ACL token policies
		if policies, err = c.resolvePolicies(token.SecretID, policyNames, from); err != nil {
			if !c.noServerDecided(err) {
				err = c.forgetToken(bearerToken, token.Roles, err)
			}
			return nil, nil, err
		}
	} else {
		// Resolve policies for workload identities. They are not cached: the
		// servers look at the allocation each time, and without an answer an
		// identity has no rights here.
		policyArgs := structs.GenericRequest{
			QueryOptions: structs.QueryOptions{
				AuthToken: bearerToken,
				Region:    c.Region(),
			},
		}
		policyReply := structs.ACLPolicySetResponse{}
		if err := c.RPC("ACL.GetClaimPolicies", &policyArgs, &policyReply); err != nil {
			if !c.noServerDecided(err) {
				c.tokenCache.Remove(bearerToken)
			}
			return nil, nil, err
		}
		policies = make([]*structs.ACLPolicy, 0, len(policyReply.Policies))
		for _, p := range policyReply.Policies {
			policies = append(policies, p)
		}
	}

	// Resolve the ACL object
	aclObj, err := structs.CompileACLObject(c.aclCache, policies)
	if err != nil {
		return nil, nil, err
	}
	return aclObj, ident, nil
}

// resolveTokenValue is used to translate a bearer token, either an ACL token's
// secret or a workload identity, into an ACL token with caching We use a local
// cache up to the TTL limit, and then resolve via a server. If we cannot
// reach a server, but have a cached value we extend the TTL to gracefully handle outages.
// A token that a server refuses leaves the cache.
func (c *Client) resolveTokenValue(bearerToken string, from aclSource) (*structs.AuthenticatedIdentity, error) {
	// Hot-path the anonymous token
	if bearerToken == "" {
		return &structs.AuthenticatedIdentity{ACLToken: structs.AnonymousACLToken}, nil
	}

	// Lookup the token entry in the cache
	entry, ok := c.tokenCache.Get(bearerToken)
	ok = ok && from == cacheFirst
	if ok {
		if entry.Age() <= c.GetConfig().ACLTokenTTL {
			return entry.Get(), nil
		}
	}

	// Lookup the token
	req := structs.GenericRequest{
		QueryOptions: structs.QueryOptions{
			AuthToken:  bearerToken,
			Region:     c.Region(),
			AllowStale: from == cacheFirst,
		},
	}
	var resp structs.ACLWhoAmIResponse
	if err := c.RPC("ACL.WhoAmI", &req, &resp); err != nil {
		if !c.noServerDecided(err) {
			c.tokenCache.Remove(bearerToken)
			return nil, err
		}
		// No server answered: mask the error and extend the cache
		if ok {
			c.logger.Warn("failed to resolve token, using expired cached value", "error", err)
			return entry.Get(), nil
		}
		return nil, err
	}

	// Cache the response (positive or negative)
	c.tokenCache.Add(bearerToken, resp.Identity)
	return resp.Identity, nil
}

// resolvePolicies is used to translate a set of named ACL policies into the objects.
// We cache the policies locally, and fault them from a server as necessary. Policies
// are cached for a TTL, and then refreshed. If a server cannot be reached, the cache TTL
// will be ignored to gracefully handle outages.
//
// An entry without a policy says that the servers have none of that name. It
// is asked for each time, and only without an answer it counts: what is gone
// gives no rights then, and keeps no token from resolving.
func (c *Client) resolvePolicies(secretID string, policies []string, from aclSource) ([]*structs.ACLPolicy, error) {
	var out []*structs.ACLPolicy
	var expired []*structs.ACLPolicy
	var fetch []string
	allCached := true

	// Scan the cache for each policy
	for _, policyName := range policies {
		// Lookup the policy in the cache
		entry, ok := c.policyCache.Get(policyName)
		if !ok || from == askServers {
			fetch = append(fetch, policyName)
			allCached = false
			continue
		}

		// Check if the cached value is valid or expired
		policy := entry.Get()
		if policy != nil && entry.Age() <= c.GetConfig().ACLPolicyTTL {
			out = append(out, policy)
			continue
		}
		fetch = append(fetch, policyName)
		if policy != nil {
			expired = append(expired, policy)
		}
	}

	// Hot-path if we have no missing or expired policies
	if len(fetch) == 0 {
		return out, nil
	}

	// Lookup the missing and expired policies
	req := structs.ACLPolicySetRequest{
		Names: fetch,
		QueryOptions: structs.QueryOptions{
			Region:     c.Region(),
			AuthToken:  secretID,
			AllowStale: from == cacheFirst,
		},
	}
	var resp structs.ACLPolicySetResponse
	if err := c.RPC("ACL.GetPolicies", &req, &resp); err != nil {
		// No server answered but we have cached policies: mask the error and extend the cache
		if allCached && c.noServerDecided(err) {
			c.logger.Warn("failed to resolve policies, using expired cached value", "error", err)
			out = append(out, expired...)
			return out, nil
		}
		return nil, err
	}

	// Handle each output
	for _, name := range fetch {
		policy := resp.Policies[name]
		c.policyCache.Add(name, policy)
		if policy != nil {
			out = append(out, policy)
		}
	}

	// Return the valid policies
	return out, nil
}

// resolveTokenACLRoles is used to unpack an ACL roles and their policy
// assignments into a list of ACL policy names. This can then be used to
// compile an ACL object.
//
// When roles need to be looked up from state via server RPC, we may use the
// expired cache version. This can only occur if we can fully resolve the role
// via the cache, and no server answered. An entry without a role says that the
// servers have none of that ID, as for the policies.
func (c *Client) resolveTokenACLRoles(secretID string, roleLinks []*structs.ACLTokenRoleLink, from aclSource) ([]string, error) {

	var (
		// missingRoleIDs are the roles linked which are not found within our
		// cache. These must be looked up from the server via and RPC, so we
		// can correctly identify the policy links.
		missingRoleIDs []string

		// expiredRoleIDs are the roles linked which have been found within our
		// cache, but are expired. These must be looked up from the server via
		// and RPC, so we can correctly identify the policy links.
		expiredRoleIDs []string

		// expiredRoles are the expired cache entries of expiredRoleIDs, used
		// when the RPC fails (Norca, MUK-27).
		expiredRoles []*structs.ACLRole
	)

	// policyNames tracks the resolved ACL policies which are linked to the
	// role as a deduplicated list. This is the output object and represents
	// the authorisation this role provides token bearers.
	policyNames := set.New[string](0)

	for _, roleLink := range roleLinks {

		// Look within the cache to see if the role is already present. If we
		// do not find it, add the ID to our tracking, so we look this up via
		// RPC.
		entry, ok := c.roleCache.Get(roleLink.ID)
		if !ok || from == askServers {
			missingRoleIDs = append(missingRoleIDs, roleLink.ID)
			continue
		}
		aclRole := entry.Get()
		if aclRole == nil {
			expiredRoleIDs = append(expiredRoleIDs, roleLink.ID)
			continue
		}

		// If the cached value is expired, add the ID to our tracking, so we
		// look this up via RPC. Otherwise, iterate the policy links and add
		// each policy name to our return object tracking.
		if entry.Age() <= c.GetConfig().ACLRoleTTL {
			for _, policyLink := range aclRole.Policies {
				policyNames.Insert(policyLink.Name)
			}
		} else {
			expiredRoleIDs = append(expiredRoleIDs, aclRole.ID)
			expiredRoles = append(expiredRoles, aclRole)
		}
	}

	// Hot-path: we were able to resolve all ACL roles via the cache and
	// generate a list of linked policy names. Therefore, we can avoid making
	// any RPC calls.
	if len(missingRoleIDs)+len(expiredRoleIDs) == 0 {
		return policyNames.Slice(), nil
	}

	// Created a combined list of role IDs that we need to lookup from server
	// state.
	roleIDsToFetch := missingRoleIDs
	roleIDsToFetch = append(roleIDsToFetch, expiredRoleIDs...)

	// Generate an RPC request to detail all the ACL roles that we did not find
	// or were expired within the cache.
	roleByIDReq := structs.ACLRolesByIDRequest{
		ACLRoleIDs: roleIDsToFetch,
		QueryOptions: structs.QueryOptions{
			Region:     c.Region(),
			AuthToken:  secretID,
			AllowStale: from == cacheFirst,
		},
	}

	var roleByIDResp structs.ACLRolesByIDResponse

	// Perform the RPC call to detail the required ACL roles. If the RPC call
	// is not answered, and we are only updating expired cache entries, use the
	// expired entries. This allows use to handle intermittent failures.
	err := c.RPC(structs.ACLGetRolesByIDRPCMethod, &roleByIDReq, &roleByIDResp)
	if err != nil {
		if len(missingRoleIDs) == 0 && c.noServerDecided(err) {
			c.logger.Warn("failed to resolve ACL roles, using expired cached value", "error", err)
			// The response of a failed RPC is empty: use the expired cache
			// entries, as the token and policy caches do (MUK-27).
			for _, aclRole := range expiredRoles {
				for _, rolePolicyLink := range aclRole.Policies {
					policyNames.Insert(rolePolicyLink.Name)
				}
			}
			return policyNames.Slice(), nil
		}
		return nil, err
	}

	// Generate a timestamp for the cache entry. We do not need to use a
	// timestamp per ACL role response integration.
	now := time.Now()
	for _, roleID := range roleIDsToFetch {
		// Add an entry to the cache using the generated timestamp for future
		// expiry calculations. Any existing, expired entry will be
		// overwritten, also by the answer that the role is gone.
		aclRole := roleByIDResp.ACLRoles[roleID]
		c.roleCache.AddAtTime(roleID, aclRole, now)
		if aclRole == nil {
			continue
		}

		// Iterate the role policy links, extracting the name and adding this
		// to our return response tracking.
		for _, rolePolicyLink := range aclRole.Policies {
			policyNames.Insert(rolePolicyLink.Name)
		}
	}

	return policyNames.Slice(), nil
}
