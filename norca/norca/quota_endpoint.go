// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Quota endpoint is used for managing quota specifications and reading quota
// usage.
type Quota struct {
	srv *Server
	ctx *RPCContext
}

func NewQuotaEndpoint(srv *Server, ctx *RPCContext) *Quota {
	return &Quota{srv: srv, ctx: ctx}
}

// UpsertQuotaSpecs is used to create or update a set of quota specifications.
func (q *Quota) UpsertQuotaSpecs(args *structs.QuotaSpecUpsertRequest, reply *structs.GenericResponse) error {
	authErr := q.srv.Authenticate(q.ctx, args)
	if done, err := q.srv.forward("Quota.UpsertQuotaSpecs", args, args, reply); done {
		return err
	}
	q.srv.MeasureRPCRate("quota", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "quota", "upsert_quota_specs"}, time.Now())

	aclObj, err := q.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowQuotaWrite() {
		return structs.ErrPermissionDenied
	}

	if !ServersMeetMinimumNorcaVersion(q.srv.serf.Members(), q.srv.Region(), false) {
		return fmt.Errorf("all servers must be running Norca %v or later to upsert quotas", minNorcaFeaturesVersion)
	}

	if len(args.Quotas) == 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "must specify at least one quota specification")
	}
	for _, spec := range args.Quotas {
		if err := spec.Validate(); err != nil {
			name := ""
			if spec != nil {
				name = spec.Name
			}
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid quota specification %q: %v", name, err)
		}
		if err := quotaLimitsOfRegion(spec, q.srv.Region()); err != nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid quota specification %q: %v", spec.Name, err)
		}
		spec.Canonicalize()
		spec.SetHash()
	}
	// A check-and-set upsert is checked on a snapshot first.
	if err := q.srv.checkQuotaIndexes(args); err != nil {
		return err
	}

	_, index, err := q.srv.raftApply(structs.QuotaSpecUpsertRequestType|structs.IgnoreUnknownTypeFlag, args)
	if err != nil {
		return err
	}
	reply.Index = index
	return nil
}

// DeleteQuotaSpecs is used to delete a set of quota specifications. A quota
// that is still attached to a namespace can't be deleted.
func (q *Quota) DeleteQuotaSpecs(args *structs.QuotaSpecDeleteRequest, reply *structs.GenericResponse) error {
	authErr := q.srv.Authenticate(q.ctx, args)
	if done, err := q.srv.forward("Quota.DeleteQuotaSpecs", args, args, reply); done {
		return err
	}
	q.srv.MeasureRPCRate("quota", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "quota", "delete_quota_specs"}, time.Now())

	aclObj, err := q.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowQuotaWrite() {
		return structs.ErrPermissionDenied
	}

	if !ServersMeetMinimumNorcaVersion(q.srv.serf.Members(), q.srv.Region(), false) {
		return fmt.Errorf("all servers must be running Norca %v or later to delete quotas", minNorcaFeaturesVersion)
	}

	if len(args.Names) == 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "must specify at least one quota specification to delete")
	}

	// Check up front that the quotas exist and are unused so the caller gets a
	// meaningful error instead of a failed Raft apply.
	snap, err := q.srv.State().Snapshot()
	if err != nil {
		return err
	}
	for _, name := range args.Names {
		spec, err := snap.QuotaSpecByName(nil, name)
		if err != nil {
			return err
		}
		if spec == nil {
			return structs.NewErrRPCCodedf(http.StatusNotFound, "quota %q not found", name)
		}
		iter, err := snap.NamespacesByQuota(nil, name)
		if err != nil {
			return err
		}
		if raw := iter.Next(); raw != nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest,
				"quota %q is in use by namespace %q", name, raw.(*structs.Namespace).Name)
		}
	}

	_, index, err := q.srv.raftApply(structs.QuotaSpecDeleteRequestType|structs.IgnoreUnknownTypeFlag, args)
	if err != nil {
		return err
	}
	reply.Index = index
	return nil
}

// ListQuotaSpecs is used to list the quota specifications.
func (q *Quota) ListQuotaSpecs(args *structs.QuotaSpecListRequest, reply *structs.QuotaSpecListResponse) error {
	authErr := q.srv.Authenticate(q.ctx, args)
	if done, err := q.srv.forward("Quota.ListQuotaSpecs", args, args, reply); done {
		return err
	}
	q.srv.MeasureRPCRate("quota", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "quota", "list_quota_specs"}, time.Now())

	if err := q.checkRead(args); err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			var iter memdb.ResultIterator
			var err error
			if prefix := args.QueryOptions.Prefix; prefix != "" {
				iter, err = store.QuotaSpecsByNamePrefix(ws, prefix, state.SortDefault)
			} else {
				iter, err = store.QuotaSpecs(ws, state.SortDefault)
			}
			if err != nil {
				return err
			}

			reply.Quotas = nil
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				reply.Quotas = append(reply.Quotas, raw.(*structs.QuotaSpec))
			}

			index, err := store.Index(state.TableQuotaSpecs)
			if err != nil {
				return err
			}
			reply.Index = max(1, index)
			return nil
		}}
	return q.srv.blockingRPC(&opts)
}

// GetQuotaSpec is used to get a single quota specification.
func (q *Quota) GetQuotaSpec(args *structs.QuotaSpecSpecificRequest, reply *structs.SingleQuotaSpecResponse) error {
	authErr := q.srv.Authenticate(q.ctx, args)
	if done, err := q.srv.forward("Quota.GetQuotaSpec", args, args, reply); done {
		return err
	}
	q.srv.MeasureRPCRate("quota", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "quota", "get_quota_spec"}, time.Now())

	if err := q.checkRead(args); err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			spec, err := store.QuotaSpecByName(ws, args.Name)
			if err != nil {
				return err
			}

			reply.Quota = spec
			if spec != nil {
				reply.Index = spec.ModifyIndex
				return nil
			}

			index, err := store.Index(state.TableQuotaSpecs)
			if err != nil {
				return err
			}
			reply.Index = max(1, index)
			return nil
		}}
	return q.srv.blockingRPC(&opts)
}

// ListQuotaUsages is used to list the quota usages in this region.
func (q *Quota) ListQuotaUsages(args *structs.QuotaSpecListRequest, reply *structs.QuotaUsageListResponse) error {
	authErr := q.srv.Authenticate(q.ctx, args)
	if done, err := q.srv.forward("Quota.ListQuotaUsages", args, args, reply); done {
		return err
	}
	q.srv.MeasureRPCRate("quota", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "quota", "list_quota_usages"}, time.Now())

	if err := q.checkRead(args); err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			var iter memdb.ResultIterator
			var err error
			if prefix := args.QueryOptions.Prefix; prefix != "" {
				iter, err = store.QuotaUsagesByNamePrefix(ws, prefix, state.SortDefault)
			} else {
				iter, err = store.QuotaUsages(ws, state.SortDefault)
			}
			if err != nil {
				return err
			}

			reply.Usages = nil
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				usage, err := store.QuotaUsageWithVariables(ws, raw.(*structs.QuotaUsage))
				if err != nil {
					return err
				}
				reply.Usages = append(reply.Usages, usage)
			}

			index, err := quotaUsageIndex(store, 0)
			if err != nil {
				return err
			}
			reply.Index = index
			return nil
		}}
	return q.srv.blockingRPC(&opts)
}

// quotaUsageIndex returns the index of a reply with quota usage: the newest
// of the usage table (or of the usage record, if given) and of the Variables
// table. The usage in a reply includes the size of the Variables, which
// changes with the Variables writes and has no index of its own: without the
// index of the Variables a blocking query woke on such a write, found its
// index unchanged and went on waiting until its time ran out.
func quotaUsageIndex(store *state.StateStore, usageIndex uint64) (uint64, error) {
	if usageIndex == 0 {
		index, err := store.Index(state.TableQuotaUsage)
		if err != nil {
			return 0, err
		}
		usageIndex = index
	}
	variablesIndex, err := store.Index(state.TableVariables)
	if err != nil {
		return 0, err
	}
	return max(1, usageIndex, variablesIndex), nil
}

// GetQuotaUsage is used to get the usage of a single quota in this region.
func (q *Quota) GetQuotaUsage(args *structs.QuotaSpecSpecificRequest, reply *structs.SingleQuotaUsageResponse) error {
	authErr := q.srv.Authenticate(q.ctx, args)
	if done, err := q.srv.forward("Quota.GetQuotaUsage", args, args, reply); done {
		return err
	}
	q.srv.MeasureRPCRate("quota", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "quota", "get_quota_usage"}, time.Now())

	if err := q.checkRead(args); err != nil {
		return err
	}

	opts := blockingOptions{
		queryOpts: &args.QueryOptions,
		queryMeta: &reply.QueryMeta,
		run: func(ws memdb.WatchSet, store *state.StateStore) error {
			usage, err := store.QuotaUsageByName(ws, args.Name)
			if err != nil {
				return err
			}

			reply.Usage, err = store.QuotaUsageWithVariables(ws, usage)
			if err != nil {
				return err
			}
			var usageIndex uint64
			if usage != nil {
				usageIndex = usage.ModifyIndex
			}
			index, err := quotaUsageIndex(store, usageIndex)
			if err != nil {
				return err
			}
			reply.Index = index
			return nil
		}}
	return q.srv.blockingRPC(&opts)
}

// checkRead verifies the request has the quota read capability.
func (q *Quota) checkRead(args structs.RequestWithIdentity) error {
	aclObj, err := q.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowQuotaRead() {
		return structs.ErrPermissionDenied
	}
	return nil
}

// quotaLimitsOfRegion refuses a quota specification with a limit of another
// region than region: every region is its own cluster and applies only its
// own limits, so a limit of another region would never be enforced.
func quotaLimitsOfRegion(spec *structs.QuotaSpec, region string) error {
	for _, l := range spec.Limits {
		if l != nil && l.Region != region {
			return fmt.Errorf("the limit of region %q is not applied here: this is region %q, "+
				"and every region is its own cluster; apply the limit in region %q", l.Region, region, l.Region)
		}
	}
	return nil
}
