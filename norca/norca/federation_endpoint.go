// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
	"github.com/hashicorp/hcl/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/bacanoo-io/norca/norca/norca/bus"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/norca/structs/config"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// The rules of a configuration package and of its publish.
const (
	// federationSignedModule is the module a signature of a package names;
	// its version is "<epoch>.<version>" of the pair it is published as.
	federationSignedModule = "federation"

	// federationRegionsDir holds the values of each region of a package,
	// regions/<region>.vars.hcl at the root of its stack.
	federationRegionsDir = "regions/"

	// federationMessageMax bounds the message of a publish, which the
	// history entry of the version carries.
	federationMessageMax = 4 << 10

	// federationPublishTimeout bounds a publish: the evaluations of the
	// stack, one per region, and the writes.
	federationPublishTimeout = 10 * time.Minute

	// federationBusTimeout bounds the reads and writes of the account
	// FEDERATION of one call, and each write of a publish by itself
	// (federationWrite).
	federationBusTimeout = 30 * time.Second
)

// errFederationNotConfigured is the answer of every method on a server
// without the federation block.
var errFederationNotConfigured = structs.NewErrRPCCoded(http.StatusBadRequest, "federation is not configured")

// Federation endpoint publishes the configuration package of the federation
// of regions in its origin, and reads the pointer, the history and the
// packages of the region's own copy (a source in the origin, a mirror
// elsewhere) in every region.
//
// A publish runs on the leader of the origin. The reads and the origin check
// are answered by the server the request reaches in its region: every server
// reads the region's streams through its bus.
type Federation struct {
	srv    *Server
	ctx    *RPCContext
	logger hclog.Logger
}

// NewFederationEndpoint returns the Federation endpoint of a connection.
func NewFederationEndpoint(srv *Server, ctx *RPCContext) *Federation {
	return &Federation{srv: srv, ctx: ctx, logger: srv.logger.Named("federation")}
}

// forwardOtherRegion hands a request of another region to that region. A
// request of this region is not forwarded, and is answered by this server.
func (f *Federation) forwardOtherRegion(method string, info structs.RPCInfo, args, reply any) (bool, error) {
	region := info.RequestRegion()
	if region == "" {
		return true, errors.New("missing region for target RPC")
	}
	if region == f.srv.Region() {
		return false, nil
	}
	info.SetForwarded()
	return true, f.srv.forwardRegion(region, method, args, reply)
}

// Publish publishes a configuration package as the next version of the
// federation. It runs on the leader of the origin, with federation publish;
// publishFederation says what it checks and writes.
func (f *Federation) Publish(args *structs.FederationPublishRequest, reply *structs.FederationPublishResponse) (retErr error) {
	authErr := f.srv.Authenticate(f.ctx, args)
	if done, err := f.srv.forward("Federation.Publish", args, args, reply); done {
		return err
	}
	defer f.srv.auditCall("Federation.Publish", args).done(&retErr)
	f.srv.MeasureRPCRate("federation", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "federation", "publish"}, time.Now())

	aclObj, err := f.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if !aclObj.AllowFederationPublish() {
		return structs.ErrPermissionDenied
	}
	cfg := f.srv.federationConfig()
	if cfg == nil {
		return errFederationNotConfigured
	}
	if region := f.srv.Region(); region != cfg.Origin {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "region %s is not the origin %s", region, cfg.Origin)
	}

	ctx, cancel := context.WithTimeout(f.srv.shutdownCtx, federationPublishTimeout)
	defer cancel()
	pointer, revision, warnings, err := f.srv.publishFederation(ctx, cfg, args)
	if err != nil {
		return err
	}
	f.logger.Info("published a configuration package", "epoch", pointer.Epoch, "version", pointer.Version,
		"digest", pointer.Digest, "warnings", len(warnings))
	reply.Pointer = *pointer
	reply.Warnings = warnings
	reply.Index = revision
	return nil
}

// Current returns the pointer of the region's copy of fed-config, the pair
// the next publish takes, whether the copy is a mirror, and its lineage: the
// id of the config, which a statement of a package names beside the pair
// (publishFederation), "" while the copy holds none. A value on the
// key current that is no valid pointer is returned as no pointer and a
// warning; a next pair that would overflow as the zero pair and a warning.
func (f *Federation) Current(args *structs.FederationCurrentRequest, reply *structs.FederationCurrentResponse) error {
	authErr := f.srv.Authenticate(f.ctx, args)
	if done, err := f.forwardOtherRegion("Federation.Current", args, args, reply); done {
		return err
	}
	f.srv.MeasureRPCRate("federation", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "federation", "current"}, time.Now())

	cfg, js, err := f.readAccess(args, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(f.srv.shutdownCtx, federationBusTimeout)
	defer cancel()

	reply.Region = f.srv.Region()
	reply.Origin = cfg.Origin
	reply.Regions = slices.Clone(cfg.Regions)
	view, err := readFederationConfig(ctx, js)
	switch {
	case errors.Is(err, jetstream.ErrStreamNotFound):
		reply.Next = structs.FederationPair{Epoch: 1, Version: 1}
		reply.Warnings = []string{fmt.Sprintf("the stream %s does not exist yet", bus.FederationConfigStream)}
	case err != nil:
		return federationBusError(err)
	default:
		reply.Pointer = view.pointer
		reply.Next = view.next
		reply.Mirror = view.mirror
		reply.Lineage = view.lineage
		reply.Warnings = view.warnings()
		reply.Index = view.revision
	}
	reply.Index = max(reply.Index, 1)
	f.srv.setQueryMeta(&reply.QueryMeta)
	return nil
}

// History returns the history entries of the region's copy of fed-config,
// newest first. A key whose name or value is no history entry is left out.
func (f *Federation) History(args *structs.FederationHistoryRequest, reply *structs.FederationHistoryResponse) error {
	authErr := f.srv.Authenticate(f.ctx, args)
	if done, err := f.forwardOtherRegion("Federation.History", args, args, reply); done {
		return err
	}
	f.srv.MeasureRPCRate("federation", structs.RateMetricList, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "federation", "history"}, time.Now())

	_, js, err := f.readAccess(args, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(f.srv.shutdownCtx, federationBusTimeout)
	defer cancel()

	reply.Items = []structs.FederationHistoryItem{}
	reply.Index = 1
	f.srv.setQueryMeta(&reply.QueryMeta)
	stream, err := js.Stream(ctx, bus.FederationConfigStream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil
	}
	if err != nil {
		return federationBusError(err)
	}
	keys, _, err := federationHistory(ctx, stream)
	if err != nil {
		return federationBusError(err)
	}
	slices.SortFunc(keys, func(a, b fedHistoryKey) int { return b.pointer.Compare(a.pointer) })
	for _, k := range keys {
		reply.Items = append(reply.Items, structs.FederationHistoryItem{
			Pair:                   structs.FederationPair{Epoch: k.pointer.Epoch, Version: k.pointer.Version},
			FederationHistoryEntry: k.entry,
		})
	}
	return nil
}

// Package returns the envelope of a package of the region's copy of
// fed-packages by its object name, "<epoch>.<version>-<digest>".
func (f *Federation) Package(args *structs.FederationPackageRequest, reply *structs.FederationPackageResponse) error {
	authErr := f.srv.Authenticate(f.ctx, args)
	if done, err := f.forwardOtherRegion("Federation.Package", args, args, reply); done {
		return err
	}
	f.srv.MeasureRPCRate("federation", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "federation", "package"}, time.Now())

	_, js, err := f.readAccess(args, false)
	if err != nil {
		return err
	}
	epoch, version, digest, err := structs.ParseFederationObjectName(args.Name)
	if err == nil {
		err = structs.FederationPointer{Epoch: epoch, Version: version, Digest: digest, Object: args.Name}.Validate()
	}
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid federation object name: %v", err)
	}
	ctx, cancel := context.WithTimeout(f.srv.shutdownCtx, federationBusTimeout)
	defer cancel()

	notFound := structs.NewErrRPCCodedf(http.StatusNotFound, "federation package %s not found", args.Name)
	store, err := js.ObjectStore(ctx, bus.FederationPackagesBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) || errors.Is(err, jetstream.ErrStreamNotFound) {
		return notFound
	}
	if err != nil {
		return federationBusError(err)
	}
	data, err := store.GetBytes(ctx, args.Name)
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		return notFound
	}
	if err != nil {
		return federationBusError(err)
	}
	reply.Package = data
	reply.Index = 1
	f.srv.setQueryMeta(&reply.QueryMeta)
	return nil
}

// OriginCheck tells whether this region may become the origin: its pointer
// (none when the key current holds no valid one), whether its copy of
// fed-config is a mirror, the lineage of that copy, and the warnings of Current (a value on the key
// current that is no pointer, a next pair that would overflow). It needs
// federation publish.
func (f *Federation) OriginCheck(args *structs.FederationOriginCheckRequest, reply *structs.FederationOriginCheckResponse) error {
	authErr := f.srv.Authenticate(f.ctx, args)
	if done, err := f.forwardOtherRegion("Federation.OriginCheck", args, args, reply); done {
		return err
	}
	f.srv.MeasureRPCRate("federation", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "federation", "origin_check"}, time.Now())

	_, js, err := f.readAccess(args, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(f.srv.shutdownCtx, federationBusTimeout)
	defer cancel()

	reply.Region = f.srv.Region()
	reply.Index = 1
	view, err := readFederationConfig(ctx, js)
	switch {
	case errors.Is(err, jetstream.ErrStreamNotFound):
	case err != nil:
		return federationBusError(err)
	default:
		reply.Pointer = view.pointer
		reply.Mirror = view.mirror
		reply.Lineage = view.lineage
		reply.Warnings = view.warnings()
		reply.Index = max(view.revision, 1)
	}
	f.srv.setQueryMeta(&reply.QueryMeta)
	return nil
}

// readAccess checks the access of a read (federation read, or publish when
// publish is set) and returns the federation block and the connection into
// the account FEDERATION.
func (f *Federation) readAccess(args structs.RequestWithIdentity, publish bool) (*config.FederationConfig, jetstream.JetStream, error) {
	aclObj, err := f.srv.ResolveACL(args)
	if err != nil {
		return nil, nil, err
	}
	allowed := aclObj.AllowFederationRead()
	if publish {
		allowed = aclObj.AllowFederationPublish()
	}
	if !allowed {
		return nil, nil, structs.ErrPermissionDenied
	}
	cfg := f.srv.federationConfig()
	if cfg == nil {
		return nil, nil, errFederationNotConfigured
	}
	js, err := f.srv.federationJetStream()
	if err != nil {
		return nil, nil, err
	}
	return cfg, js, nil
}

// publishFederation publishes the package of args as the next version, in
// this order, serialized by the publish mutex of the server:
//
//  1. The envelope is at most fedpackage.MaxBytes, and fedpackage.Read
//     accepts it.
//  2. Its stack loads, at the root of its files, is the stack federation of
//     the namespace norca-system, the one a federation run applies, names no
//     region, and has the digest of the request.
//  3. At least one signature by the keys of the request signs that digest
//     for module federation, version "<epoch>.<version>" and the lineage of
//     this region's config (federationLineage), read before the checks. The
//     pairs start again in a config made fresh, so a statement without the
//     lineage, or of another one, is a package of another series of
//     versions: one signed for an old config, sent again, is refused.
//  4. The stack is a configuration package in every region of the
//     federation, with the values of its region file (checkFederationRegions).
//  5. The pair of the request is the next pair of fed-config
//     (readFederationConfig), read right before the writes; when the next
//     pair would overflow, every publish is refused with a conflict. The
//     config still has the lineage of step 3: one made again while the
//     package was checked refuses the publish with a conflict.
//  6. The object is written, then the pointer with the revision read in
//     step 5, then the history key of the pair (federationWrite.write).
//
// The mutex serializes the publishes of this server only. Publish is
// forwarded to the leader once, and the checks may take minutes, so the
// server checks again that it leads the region after it took the mutex
// and right before the writes (federationPublishLeads), and refuses with a
// retryable error when it does not. A reload does not take the mutex, since a
// publish may hold it for minutes, so the server reads the federation block
// again right before the writes and once more right before the pointer,
// after the object (federationWrite.write): a reload that moved the origin
// away, or changed the regions or the allowed kinds the package was checked
// for, refuses the publish with a conflict (federationBlockUnchanged), with
// no pointer and no history entry written. What remains between those last
// checks and the pointer is written in the doc comment of
// federationWrite.write.
//
// It returns the pointer written, its revision and the warnings.
func (s *Server) publishFederation(ctx context.Context, cfg *config.FederationConfig, args *structs.FederationPublishRequest) (*structs.FederationPointer, uint64, []string, error) {
	pointer := structs.FederationPointer{
		Epoch:   args.Epoch,
		Version: args.Version,
		Digest:  args.Digest,
		Object:  structs.FederationObjectName(args.Epoch, args.Version, args.Digest),
	}
	if err := pointer.Validate(); err != nil {
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "invalid publish: %v", err)
	}
	if len(args.Message) > federationMessageMax {
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the message is %d bytes, more than %d", len(args.Message), federationMessageMax)
	}
	// Refused before the mutex, so that it waits for no other publish;
	// checkFederationPackage checks it again.
	if err := checkFederationPackageSize(args.Package); err != nil {
		return nil, 0, nil, err
	}
	keys, err := parseFederationKeys(args.PublicKeys)
	if err != nil {
		return nil, 0, nil, err
	}

	s.federationPublish.Lock()
	defer s.federationPublish.Unlock()
	if !s.federationPublishLeads() {
		return nil, 0, nil, errFederationNotLeading
	}

	js, err := s.federationJetStream()
	if err != nil {
		return nil, 0, nil, err
	}
	lineage, err := federationPublishLineage(ctx, js)
	if err != nil {
		return nil, 0, nil, err
	}

	signers, warnings, err := s.checkFederationPackage(ctx, cfg, args, keys, lineage)
	if err != nil {
		return nil, 0, nil, err
	}

	busCtx, cancel := context.WithTimeout(ctx, federationBusTimeout)
	defer cancel()
	view, err := readFederationConfig(busCtx, js)
	if err != nil {
		return nil, 0, nil, federationBusError(err)
	}
	if view.lineage != lineage {
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusConflict,
			"the config of the federation was made again while the package was checked (its lineage was %s and is %q): "+
				"no version was published; sign the package for the new lineage and publish again", lineage, view.lineage)
	}
	if view.mirror {
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
			"the stream %s of the origin is still a mirror: the origin has not taken it over yet", bus.FederationConfigStream)
	}
	if view.overflow != nil {
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusConflict, "no version can be published: %v", view.overflow)
	}
	if view.invalid != nil {
		warnings = append(warnings, fmt.Sprintf("the key %s held no valid pointer, replaced: %v", structs.FederationCurrentKey, view.invalid))
	}
	pair := structs.FederationPair{Epoch: args.Epoch, Version: args.Version}
	if pair != view.next {
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusConflict,
			"the pair %d.%d is not the next pair %d.%d", pair.Epoch, pair.Version, view.next.Epoch, view.next.Version)
	}

	if step := s.config.federationPublishStep; step != nil {
		step("check")
	}
	if !s.federationPublishLeads() {
		return nil, 0, nil, errFederationNotLeading
	}
	if err := s.federationBlockUnchanged(cfg); err != nil {
		return nil, 0, nil, err
	}
	entry := structs.FederationHistoryEntry{Signer: strings.Join(signers, ","), Message: args.Message, Time: time.Now().UTC()}
	w := federationWrite{js: js, revision: view.revision, pointer: pointer, envelope: args.Package, entry: entry,
		blockUnchanged: func() error { return s.federationBlockUnchanged(cfg) },
		step:           s.config.federationPublishStep,
		logger:         s.logger.Named("federation"),
		warn:           func(msg string) { warnings = append(warnings, msg) }}
	// Not busCtx: each write has its own time (federationWrite.write), so
	// the read above and a slow write leave the next one its time.
	revision, written, err := w.write(ctx)
	if errors.Is(err, errFederationObjectReplaced) {
		s.logger.Named("federation").Error("a refused publish replaced the object of the published pointer",
			"object_name", pointer.Object, "error", err)
		return nil, 0, nil, structs.NewErrRPCCodedf(http.StatusConflict, "%v", err)
	}
	if err != nil {
		return nil, 0, nil, err
	}
	if written != nil {
		s.logger.Named("federation").Warn("the pointer was written but not its history key", "error", written)
		warnings = append(warnings, written.Error())
	}
	return &pointer, revision, warnings, nil
}

// parseFederationKeys reads the PEM of the public keys of a publish, at most
// sign.MaxSignatures of them.
func parseFederationKeys(pems []string) ([]sign.PublicKey, error) {
	if len(pems) > sign.MaxSignatures {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%d public keys, at most %d", len(pems), sign.MaxSignatures)
	}
	keys := make([]sign.PublicKey, 0, len(pems))
	for i, text := range pems {
		key, err := sign.ParsePublicKey([]byte(text))
		if err != nil {
			return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "public key %d: %v", i, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// checkFederationPackageSize refuses an envelope over fedpackage.MaxBytes.
func checkFederationPackageSize(envelope []byte) error {
	if len(envelope) > fedpackage.MaxBytes {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the package is %d bytes, more than %d", len(envelope), fedpackage.MaxBytes)
	}
	return nil
}

// federationPublishLineage reads the lineage of the config a publish writes
// to, for the statement its package must be signed with. A config without
// one (its key not written yet, or holding another value, which the next
// pass of the origin repairs) refuses the publish for now.
func federationPublishLineage(ctx context.Context, js jetstream.JetStream) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, federationBusTimeout)
	defer cancel()
	stream, err := js.Stream(ctx, bus.FederationConfigStream)
	if err != nil {
		return "", federationBusError(fmt.Errorf("reading the stream %s: %w", bus.FederationConfigStream, err))
	}
	lineage, err := federationLineage(ctx, stream)
	if err != nil {
		return "", federationBusError(err)
	}
	if lineage == "" {
		return "", structs.NewErrRPCCodedf(http.StatusServiceUnavailable,
			"the config of the federation holds no lineage yet (the key %s): nothing was written, publish again",
			structs.FederationLineageKey)
	}
	return lineage, nil
}

// federationQuotedLineages is the number of lineages the refusal of a
// package quotes: its statements are the publisher's, as many as the package
// holds.
const federationQuotedLineages = 3

// federationStatementLineages says, for the refusal of a package, which
// lineages the statements of sigs name for digest. Nothing of it is
// verified, so nothing a signer chose the form of is quoted: only the
// lineages that are an id as the servers make them (sign.Lineages), the
// first few of them, and the count of the rest and of the other values.
func federationStatementLineages(digest string, sigs []sign.Signature) string {
	lineages, other := sign.Lineages(digest, sigs)
	if len(lineages) == 0 && other == 0 {
		return "none of them names a lineage"
	}
	var named strings.Builder
	named.WriteString("they name ")
	if len(lineages) > 0 {
		named.WriteString("the lineage ")
		named.WriteString(strings.Join(lineages[:min(len(lineages), federationQuotedLineages)], ", "))
		if more := len(lineages) - federationQuotedLineages; more > 0 {
			fmt.Fprintf(&named, " and %d more", more)
		}
		if other > 0 {
			named.WriteString(" and ")
		}
	}
	switch {
	case other == 1:
		named.WriteString("1 value that is no lineage of a config (not quoted)")
	case other > 1:
		fmt.Fprintf(&named, "%d values that are no lineage of a config (not quoted)", other)
	}
	return named.String()
}

// checkFederationPackage makes the steps 1 to 4 of publishFederation, for
// the lineage of the config, and returns the IDs of the keys whose signature
// verifies, sorted, and the warnings of the checks, each with its region.
func (s *Server) checkFederationPackage(ctx context.Context, cfg *config.FederationConfig, args *structs.FederationPublishRequest,
	keys []sign.PublicKey, lineage string) ([]string, []string, error) {

	if err := checkFederationPackageSize(args.Package); err != nil {
		return nil, nil, err
	}
	archive, sigs, err := fedpackage.Read(args.Package)
	if err != nil {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}

	eng, err := s.federationCheckEngine(args.AuthToken)
	if err != nil {
		return nil, nil, err
	}
	defer closeRiggerEngine(eng)

	st, diags := eng.LoadStackFiles(ctx, archive)
	if diags.HasErrors() {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "the stack of the package: %s", diagsText(diags))
	}
	if dir := st.Dir(); dir != "." {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack of the package is in the directory %s, not at the root of its files", dir)
	}
	// Each region applies the package with a federation run, which refuses
	// another stack (stackOperation, checkFederationRun): refuse it here
	// before a publish that every region would then refuse.
	if name, namespace := st.Name(), st.Namespace(); name != federationStackName || namespace != federationStackNamespace {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack of the package is %q in the namespace %q: a federation stack is %q in the namespace %q, as each region's federation run refuses another",
			name, namespace, federationStackName, federationStackNamespace)
	}
	if region := st.NamedRegion(); region != "" {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack of the package names the region %q: a federation stack names no region, as each region runs it in its own", region)
	}
	digest, err := st.Digest()
	if err != nil {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "the digest of the stack of the package: %v", err)
	}
	if digest != args.Digest {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack of the package has the digest %s, not %s", digest, args.Digest)
	}

	version := fmt.Sprintf("%d.%d", args.Epoch, args.Version)
	signers := sign.VerifyStatement(digest, federationSignedModule, version, lineage, sigs, keys)
	if len(signers) == 0 {
		// What the statements name is said, not trusted: it tells a package
		// signed for another config from one that is not signed at all.
		return nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"no signature of the package by the public keys given signs its digest %s for the version %s of the lineage %s of this federation's config (%d signatures for the digest: %s)",
			digest, version, lineage, len(sigs), federationStatementLineages(digest, sigs))
	}

	warnings, err := s.checkFederationRegions(ctx, args.AuthToken, archive, st, cfg)
	if err != nil {
		return nil, nil, err
	}
	return signers, warnings, nil
}

// federationCheck is the check of a configuration package in the
// federation of cfg: the fields of Norca's API types, with the object kinds
// the federation allows besides the configuration ones. Without a
// federation block (one removed by a reload) no other kind is allowed.
func federationCheck(cfg *config.FederationConfig) rigger.FederationCheck {
	var allowed []string
	if cfg != nil {
		allowed = slices.Clone(cfg.AllowedKinds)
	}
	return rigger.FederationCheck{Fields: norcaapi.FederationFields{AllowedKinds: allowed}}
}

// checkFederationRegions checks that the stack is a configuration package in
// every region of the federation (rigger.Engine.CheckFederationStack), with
// the values of the region's file regions/<region>.vars.hcl, or none when
// the stack has no file of the region, and evaluated in that region
// (rigger.region), as the region's federation run evaluates it. The errors
// of every region are returned together, each with its region, and so are
// the warnings; a file of regions/ that no region reads is a warning too.
func (s *Server) checkFederationRegions(ctx context.Context, token string, archive []byte, st *rigger.Stack,
	cfg *config.FederationConfig) ([]string, error) {

	check := federationCheck(cfg)
	var refused, warnings []string
	for _, region := range cfg.Regions {
		values, err := federationRegionValues(st, region)
		if err != nil {
			refused = append(refused, fmt.Sprintf("region %s: %v", region, err))
			continue
		}
		diags, err := s.checkFederationRegion(ctx, token, archive, region, values, check)
		if err != nil {
			return nil, err
		}
		if diags.HasErrors() {
			refused = append(refused, fmt.Sprintf("region %s: %s", region, diagsText(diags)))
			continue
		}
		for _, d := range diags {
			if d.Severity == hcl.DiagWarning {
				warnings = append(warnings, fmt.Sprintf("region %s: %s", region, diagText(d)))
			}
		}
	}
	if len(refused) > 0 {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "the package is refused: %s", strings.Join(refused, "; "))
	}
	unread, err := federationUnreadRegionFiles(st, cfg.Regions)
	if err != nil {
		return nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "the package is refused: listing %s: %v", federationRegionsDir, err)
	}
	return append(warnings, unread...), nil
}

// checkFederationRegion checks the stack of the archive as a configuration
// package in one region: loaded by an engine of that region
// (rigger.WithRegion), so that rigger.region is the region's, and evaluated
// with the values of its region file. The error is one of the engine; the
// stack's own refusals are the diagnostics.
func (s *Server) checkFederationRegion(ctx context.Context, token string, archive []byte, region string, values rigger.Values,
	check rigger.FederationCheck) (hcl.Diagnostics, error) {

	eng, err := s.federationCheckEngine(token, rigger.WithRegion(region))
	if err != nil {
		return nil, err
	}
	defer closeRiggerEngine(eng)

	st, diags := eng.LoadStackFiles(ctx, archive)
	if diags.HasErrors() {
		return diags, nil
	}
	return eng.CheckFederationStack(ctx, st, values, check), nil
}

// federationUnreadRegionFiles warns of each entry of regions/ of the stack
// that is the file of no region of the federation, regions/<region>.vars.hcl
// of one of regions: no region reads it, as a misspelled region name.
func federationUnreadRegionFiles(st *rigger.Stack, regions []string) ([]string, error) {
	files, err := st.RegionFiles()
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, name := range files {
		region, ok := strings.CutSuffix(strings.TrimPrefix(name, federationRegionsDir), ".vars.hcl")
		if !ok || !slices.Contains(regions, region) {
			warnings = append(warnings, fmt.Sprintf("%s is the file of no region of the federation (%s): no region reads it",
				name, strings.Join(regions, ", ")))
		}
	}
	return warnings, nil
}

// federationRegionValues reads the values of the region file of a package's
// stack; nil when the stack has none for the region.
func federationRegionValues(st *rigger.Stack, region string) (rigger.Values, error) {
	name := federationRegionsDir + region + ".vars.hcl"
	data, err := st.ReadValueFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	values, diags := rigger.ParseValues(name, data)
	if diags.HasErrors() {
		return nil, errors.New(diagsText(diags))
	}
	return values, nil
}

// federationCheckEngine returns the engine the checks of a package run in:
// the limits, the decoders and the cluster of the engines of the server,
// evaluating in a process of its own (riggerChildEvaluation), so that the
// stack of a publisher never runs in the server's process. It has no
// releases, secrets, store or fetcher: a check reads nothing of them, and a
// package fetches nothing. The options more are added last.
func (s *Server) federationCheckEngine(token string, more ...rigger.Option) (*rigger.Engine, error) {
	h := &riggerHosts{srv: s, token: token}
	opts := append([]rigger.Option{
		rigger.WithLimits(riggerLimits(s.config.RiggerEvaluationSteps)),
		rigger.WithLogger(slog.New(&hclogHandler{logger: s.logger.Named("rigger")})),
	}, riggerEvaluationOptions()...)
	opts = append(opts,
		rigger.WithCluster(riggerCluster{h}),
		rigger.WithServiceInspector(riggerServiceInspector(h)),
		s.riggerChildEvaluation(),
	)
	return rigger.New(append(opts, more...)...)
}

// federationConfigView is what a server reads of its region's copy of
// fed-config: the pointer on the key current with its revision, or why the
// value there is no pointer, the epoch the promotion of the origin recorded
// (0 for none), the highest epoch and the highest version of its history
// keys (federationHistoryCeiling, nil for none), whether
// the copy is a mirror, the lineage of the copy ("" for none, federationLineage),
// and the pair the next publish takes, or why there is none (overflow,
// errFederationNextPairOverflow; next is the zero pair then).
type federationConfigView struct {
	pointer  *structs.FederationPointer
	revision uint64
	invalid  error
	recorded uint64
	history  *structs.FederationPair
	mirror   bool
	lineage  string
	next     structs.FederationPair
	overflow error
}

// warnings are the warnings of the reads of the view: a value on the key
// current that is no pointer, and a next pair that would overflow.
func (v *federationConfigView) warnings() []string {
	var warnings []string
	if v.invalid != nil {
		warnings = append(warnings, fmt.Sprintf("the key %s holds no valid pointer: %v", structs.FederationCurrentKey, v.invalid))
	}
	if v.overflow != nil {
		warnings = append(warnings, fmt.Sprintf("no version can be published: %v", v.overflow))
	}
	return warnings
}

// readFederationConfig reads the view of the copy of fed-config js sees. A
// missing stream is jetstream.ErrStreamNotFound. The ceiling of the
// history counts only the keys that hold a history entry (federationHistory).
// A next pair that would overflow is no error: the view says so (overflow),
// so that the reads still answer.
func readFederationConfig(ctx context.Context, js jetstream.JetStream) (*federationConfigView, error) {
	stream, err := js.Stream(ctx, bus.FederationConfigStream)
	if err != nil {
		return nil, fmt.Errorf("reading the stream %s: %w", bus.FederationConfigStream, err)
	}
	cfg := stream.CachedInfo().Config
	view := &federationConfigView{mirror: cfg.Mirror != nil}
	view.recorded, _, err = federationMetaEpoch(bus.FederationConfigStream, cfg.Metadata, bus.MetaFederationEpoch)
	if err != nil {
		return nil, err
	}
	view.pointer, view.revision, err = federationCurrent(ctx, stream)
	switch {
	case errors.Is(err, errFederationPointerInvalid):
		view.invalid = err
	case err != nil:
		return nil, err
	}
	keys, _, err := federationHistory(ctx, stream)
	if err != nil {
		return nil, err
	}
	view.history = federationHistoryCeiling(keys)
	view.lineage, err = federationLineage(ctx, stream)
	if err != nil {
		return nil, err
	}
	view.next, err = federationNextPair(view.pointer, view.recorded, view.history)
	switch {
	case errors.Is(err, errFederationNextPairOverflow):
		view.overflow = err
	case err != nil:
		return nil, err
	}
	return view, nil
}

// federationHighestPair returns the highest pair of the history keys, nil
// without one.
func federationHighestPair(keys []fedHistoryKey) *structs.FederationPair {
	var highest *structs.FederationPointer
	for _, k := range keys {
		if highest == nil || k.pointer.Compare(*highest) > 0 {
			highest = &k.pointer
		}
	}
	if highest == nil {
		return nil
	}
	return &structs.FederationPair{Epoch: highest.Epoch, Version: highest.Version}
}

// federationHistoryCeiling returns what the next publish stays above: the
// highest epoch and the highest version of the history keys, each by itself,
// nil without a key. The two need not be of one key: the versions count on
// across the epochs, and where a history holds a higher version in a lower
// epoch, the next version is still above it.
func federationHistoryCeiling(keys []fedHistoryKey) *structs.FederationPair {
	if len(keys) == 0 {
		return nil
	}
	var ceiling structs.FederationPair
	for _, k := range keys {
		ceiling.Epoch = max(ceiling.Epoch, k.pointer.Epoch)
		ceiling.Version = max(ceiling.Version, k.pointer.Version)
	}
	return &ceiling
}

// federationNextPair is the pair the next publish takes. Its version is the
// one after the highest version there is: that of the pointer, or that of
// history, the ceiling of the history keys (federationHistoryCeiling, nil
// for none), when that is higher; 1 with neither. Its epoch is the highest
// of the epoch of the pointer, the recorded epoch of the promotion (above
// the pointer's while the raise of the pointer is still to come), the epoch
// of history, and 1.
//
// So the versions count on across the epochs, in every order a pair comes
// about: a promotion with a pointer and a raise write a new epoch on the
// version there is, and the publish after either takes the next version in
// that epoch; a promotion without a valid pointer goes on above the
// versions of the history. The regions rely on it: a source without a
// pointer reports the version of its history (federationHeldHistoryVersion),
// and a region that keeps the copy another origin left compares the version
// the new origin reports with its own as a number (decideOldOrigin). A
// version that started again at 1 in a new epoch would stand below the
// versions of the epoch before, and the copies that hold it would be
// discarded for a region that holds only those.
//
// Nor is the pair ever at or below a pair of the history: a pointer lower
// than the history, or one whose version is below a version of an earlier
// epoch, must not lead a publish onto a pair whose history key exists.
//
// A version to raise that is already the highest one is
// errFederationNextPairOverflow, with the zero pair.
func federationNextPair(pointer *structs.FederationPointer, recorded uint64, history *structs.FederationPair) (structs.FederationPair, error) {
	next := structs.FederationPair{Epoch: max(recorded, 1)}
	of := "pointer"
	if pointer != nil {
		next.Epoch = max(next.Epoch, pointer.Epoch)
		next.Version = pointer.Version
	}
	if history != nil {
		next.Epoch = max(next.Epoch, history.Epoch)
		if pointer == nil || history.Version > next.Version {
			next.Version, of = history.Version, "history"
		}
	}
	if next.Version == math.MaxUint64 {
		return structs.FederationPair{}, fmt.Errorf("%w: the version %d of the %s can't be raised",
			errFederationNextPairOverflow, next.Version, of)
	}
	next.Version++
	return next, nil
}

// errFederationNextPairOverflow is why there is no next pair: the version it
// would raise is the highest one. The reads answer without a next pair and
// warn; a publish is refused with a conflict.
var errFederationNextPairOverflow = errors.New("the next pair would overflow")

// federationPairCompare orders two pairs as FederationPointer.Compare does:
// by epoch, then by version.
func federationPairCompare(a, b structs.FederationPair) int {
	return structs.FederationPointer{Epoch: a.Epoch, Version: a.Version}.Compare(
		structs.FederationPointer{Epoch: b.Epoch, Version: b.Version})
}

// errFederationNotLeading refuses a publish on a server that no longer leads
// its region; the client may send it again, to the new leader.
var errFederationNotLeading = structs.NewErrRPCCoded(http.StatusServiceUnavailable,
	"this server no longer leads the region: nothing was written, publish again")

// errFederationObjectReplaced is the error of a publish that lost the race
// for the pointer to a publish of the same object name, after its own
// envelope replaced, or may have replaced, the winner's object
// (federationWrite.write).
var errFederationObjectReplaced = errors.New("the object of the published pointer may hold the envelope of this refused publish")

// federationBlockUnchanged refuses, with a conflict, a publish whose
// federation block a reload changed while the package was checked against
// cfg: the origin moved away, and the writes would land in the config of an
// old origin, or the regions or the allowed kinds changed, so the package
// was not checked for the block that holds now. It is called before the
// writes and again right before the pointer, so the refusal says that no
// version was published: an object may have been written (federationWrite.write
// says how long it stays).
func (s *Server) federationBlockUnchanged(cfg *config.FederationConfig) error {
	now := s.federationConfig()
	switch {
	case now == nil:
		return structs.NewErrRPCCoded(http.StatusConflict,
			"the federation block was removed while the package was checked: no version was published")
	case now.Origin != s.Region():
		return structs.NewErrRPCCodedf(http.StatusConflict,
			"the origin moved to %s while the package was checked: no version was published; publish on %s", now.Origin, now.Origin)
	case !slices.Equal(now.Regions, cfg.Regions) || !slices.Equal(now.AllowedKinds, cfg.AllowedKinds):
		return structs.NewErrRPCCoded(http.StatusConflict,
			"the regions or the allowed kinds of the federation changed while the package was checked: no version was published; publish again")
	}
	return nil
}

// federationPublishLeads reports whether this server still leads its region,
// for a publish.
func (s *Server) federationPublishLeads() bool {
	if leads := s.config.federationPublishIsLeader; leads != nil {
		return leads()
	}
	return s.IsLeader()
}

// federationWrite is the step 6 of a publish: the pointer to write, the
// revision of the key current it was checked against, the envelope and the
// history entry. blockUnchanged, when set, is called after the object and
// right before the pointer, and an error from it refuses the pointer
// (Server.federationBlockUnchanged). step, when set, is called right before
// the object and right before the pointer, before blockUnchanged (tests).
// logger, when set, logs a replaced history value and a pointer found
// written after its write failed (none without it). warn, when set, takes
// what the client must be told of a version that is published all the same
// (unanswered). timeout bounds each write by itself, federationBusTimeout
// when zero.
type federationWrite struct {
	js             jetstream.JetStream
	revision       uint64
	pointer        structs.FederationPointer
	envelope       []byte
	entry          structs.FederationHistoryEntry
	blockUnchanged func() error
	step           func(string)
	logger         hclog.Logger
	warn           func(string)
	timeout        time.Duration
}

// bounded is ctx with the time of one write of the publish.
func (w federationWrite) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, cmp.Or(w.timeout, federationBusTimeout))
}

// write writes a published version: the envelope as the object the pointer
// names, then the pointer on the key current with the revision read before
// (created when there was none), then the history entry on the key of its
// pair. The history key is written only after the pointer: no history key
// may exist for a pair that lost a race for the pointer. It is created, and
// a history entry already there is never overwritten: it is kept and
// reported. A value there that is no history entry, which the next pair does
// not count (federationHistory), is replaced at the revision read, and the
// replace is logged (writeHistory). A failed history write after the pointer
// is returned as historyErr; the version is published.
//
// The object, the pointer and the history key each have their own time
// (bounded), so one slow write does not take the time of the next. A pointer
// write that fails otherwise than on its revision, as a timeout or a lost
// answer, may have been stored all the same: the pointer is read again
// (pointerWritten), and when it is the pointer of this write, the version is
// published and its history key is written as after an answered write
// (unanswered, which also says how a pointer of another publish of the same
// pair is told from it). Without that the caller would be told to retry a
// pair that is no longer the next one, and the version would stay without
// its history entry: a pointer that is stored ends with its history key,
// written by this write or by the other publish of the pair. When the
// pointer can't be read again either, the error of the write is returned and
// that stays possible.
//
// An object written for a pointer that is then refused stays. It carries the
// pair the publish took, the next one, so the pruning keeps it among the
// newest ten versions until ten newer ones exist; a publish again of the same
// pair and digest overwrites it, and one with another digest leaves it beside
// its own object until then.
//
// What the revision check of the pointer does not cover: the object is
// written before it, under a name that the pair and the digest make. The
// caller checks that it leads its region right before, but a server that
// loses the leadership after that check, and a new leader that publishes the
// same pair with the same digest meanwhile (the same stack, other
// signatures), both write the object; it holds the envelope written last,
// while only one pointer and one history key pass. The stack in it is the
// same either way; its signatures may not be those of the history entry. A
// publish whose pointer is refused therefore reads the pointer again: when
// it names the same object and the object holds this publish's envelope, it
// returns errFederationObjectReplaced, so the caller logs and reports it,
// and the next version supersedes it. Not detected: a publisher that stops
// between its object and its pointer write.
//
// What the block check right before the pointer does not cover: a reload
// that changes the federation block after that check, while the write of the
// pointer is under way, still lets the pointer and the history key through.
// A reload does not wait for the publish mutex, since a publish may hold it
// for minutes, so this window is not closed. It is as wide as one write
// request to the bus of the region, with no evaluation and no hop to another
// region in it, and a version that passes it is the same as one whose publish
// finished right before the reload: checked against the block of a moment
// before, and after an origin move a version of the old epoch, which the new
// origin carries over only when its mirror had it before the promotion.
func (w federationWrite) write(ctx context.Context) (written uint64, historyErr, err error) {
	store, kv, err := w.buckets(ctx)
	if err != nil {
		return 0, nil, err
	}
	value, err := json.Marshal(w.pointer)
	if err != nil {
		return 0, nil, fmt.Errorf("encoding the federation pointer: %w", err)
	}

	w.atStep("object")
	if err := w.writeObject(ctx, store); err != nil {
		return 0, nil, federationBusError(fmt.Errorf("writing the object %s: %w", w.pointer.Object, err))
	}

	w.atStep("pointer")
	if w.blockUnchanged != nil {
		if err := w.blockUnchanged(); err != nil {
			return 0, nil, err
		}
	}
	written, err = w.writePointer(ctx, kv, value)
	switch {
	case errors.Is(err, jetstream.ErrKeyExists), errors.Is(err, jetstream.ErrKeyRevisionMismatch):
		readCtx, cancel := w.bounded(ctx)
		defer cancel()
		if replaced := w.replacedObject(readCtx, store, kv); replaced != nil {
			return 0, nil, replaced
		}
		return 0, nil, structs.NewErrRPCCodedf(http.StatusConflict,
			"the pointer changed while the pair %d.%d was published; read the next pair again", w.pointer.Epoch, w.pointer.Version)
	case err != nil:
		return w.unanswered(ctx, store, kv, value, err)
	}

	historyCtx, cancel := w.bounded(ctx)
	defer cancel()
	_, historyErr = w.writeHistory(historyCtx, kv)
	return written, historyErr, nil
}

// unanswered ends a write whose pointer write failed (writeErr) otherwise
// than on its revision, so that the pointer may be stored all the same. It
// reads the pointer again (pointerWritten). A pointer that is not found
// written, or can't be read, is the error of the write, for a retry.
//
// A stored pointer of this pair must end with its history key, so from here
// on the history key is written whatever else can be read: only a history
// key that is there already says that the version is another publish's.
// That other publish is one of the same pair and digest, through a server
// that took the leadership meanwhile: it writes the same pointer value and
// the same object name, and only the publish whose pointer passed writes
// the history key.
//
//   - The history key is created: the version is this write's, and it is
//     published, with a warning in the log. The object is read again
//     (readObject) to say what it holds. When it holds another envelope,
//     the other publish wrote the object last and was then refused at the
//     pointer, without a history key of its own: the version is published
//     with the history entry of this write, the object carries the
//     signatures of the other one, and the caller is told (warn). When the
//     object can't be read within its time, the same holds unchecked, and
//     the caller is told that.
//   - The history key exists: the other publish won the pointer. When the
//     object holds another envelope too, the version is published with its
//     package and its entry, not with those of this write (409). When the
//     object holds the envelope of this write, or can't be read to tell, it
//     is errFederationObjectReplaced, as when the pointer is refused.
//
// A pointer of the next version (superseded) says that a pointer of this
// pair was stored before it, not whose: another publish of the pair with
// another digest writes another object. So when the packages hold another
// object of this pair (otherObjectOfPair), or can't be listed, this write
// does not claim the pair: nothing more is written and it is refused. An
// object left by an earlier refused publish of the pair refuses it the same
// way, and the pair then stays without a history key, below a pointer that
// has moved on.
//
// Not told apart: another publish of the same pair and digest whose pointer
// passed and that has not written its history key yet, or never does. The
// version is then published with the history entry of this write, and with
// the package written last, which is what a publish is; the other publish
// finds the history key kept and says so.
func (w federationWrite) unanswered(ctx context.Context, store jetstream.ObjectStore, kv jetstream.KeyValue,
	value []byte, writeErr error) (uint64, error, error) {

	failed := federationBusError(fmt.Errorf("writing the federation pointer: %w", writeErr))
	readCtx, cancel := w.bounded(ctx)
	defer cancel()
	written, ok, superseded := w.pointerWritten(readCtx, kv, value)
	if !ok {
		return 0, nil, failed
	}
	if superseded {
		other, err := w.otherObjectOfPair(ctx, store)
		if err != nil {
			return 0, nil, failed
		}
		if other != "" {
			return 0, nil, structs.NewErrRPCCodedf(http.StatusConflict,
				"the pointer moved on to the next version after the write of the pair %d.%d got no answer, "+
					"and the packages hold another object of that pair, %s: which of the two was published can't be told, "+
					"and no history key is written for this publish; read the pointer and the next pair again",
				w.pointer.Epoch, w.pointer.Version, other)
		}
	}

	stored, readErr := w.readObject(ctx, store)
	ours := readErr == nil && bytes.Equal(stored, w.envelope)

	historyCtx, cancel := w.bounded(ctx)
	defer cancel()
	historyRevision, historyErr := w.writeHistory(historyCtx, kv)
	if errors.Is(historyErr, jetstream.ErrKeyExists) {
		switch {
		case readErr != nil:
			return 0, nil, fmt.Errorf("%w: another publish of the pair %d.%d won the pointer and wrote its history key, "+
				"and the object %s can't be read again to tell: %w",
				errFederationObjectReplaced, w.pointer.Epoch, w.pointer.Version, w.pointer.Object, readErr)
		case ours:
			return 0, nil, fmt.Errorf("%w, and it does: another publish of the pair %d.%d won the pointer and wrote its history key, "+
				"and the object %s holds the same stack with the signatures of this publish, not those of its history entry; "+
				"publish the next version to supersede it",
				errFederationObjectReplaced, w.pointer.Epoch, w.pointer.Version, w.pointer.Object)
		}
		return 0, nil, structs.NewErrRPCCodedf(http.StatusConflict,
			"the pair %d.%d is published, but by another publish of the same stack, which wrote the object %s after this one: "+
				"the version has its signatures, not those of this publish; read the next pair again",
			w.pointer.Epoch, w.pointer.Version, w.pointer.Object)
	}

	switch {
	case readErr != nil:
		w.warnf("the pair %d.%d is published with the history entry of this publish, but the object %s could not be read again "+
			"to check that it holds the package of this publish: %v", w.pointer.Epoch, w.pointer.Version, w.pointer.Object, readErr)
	case !ours:
		w.warnf("the pair %d.%d is published with the history entry of this publish, but another publish of the same stack "+
			"wrote the object %s after this one: the object holds its signatures, not those of this publish",
			w.pointer.Epoch, w.pointer.Version, w.pointer.Object)
	}
	if superseded && historyRevision > 0 {
		// The pointer this write stored is gone with its revision: the
		// history key is the last thing the publish stored.
		written = historyRevision
	}
	if w.logger != nil {
		w.logger.Warn("the write of the pointer failed, but the pointer is written: the version is published",
			"object_name", w.pointer.Object, "revision", written, "error", writeErr)
	}
	return written, historyErr, nil
}

// warnf tells the caller, and the log, what the client must know of a
// version that is published all the same.
func (w federationWrite) warnf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if w.warn != nil {
		w.warn(msg)
	}
	if w.logger != nil {
		w.logger.Warn("the version is published with a warning for the publisher",
			"object_name", w.pointer.Object, "warning", msg)
	}
}

// federationObjectRetryWait is the pause between two reads of an object that
// did not answer (federationWrite.readObject).
const federationObjectRetryWait = 250 * time.Millisecond

// readObject reads the object of this write again, for unanswered. A read
// that fails is done again until one answers or the time of one write is
// over: the pointer is stored by then, and what follows must not hang on one
// lost answer. An object that is not there is an answer, and is not read
// again.
func (w federationWrite) readObject(ctx context.Context, store jetstream.ObjectStore) ([]byte, error) {
	ctx, cancel := w.bounded(ctx)
	defer cancel()
	wait := time.NewTimer(federationObjectRetryWait)
	defer wait.Stop()
	for {
		stored, err := store.GetBytes(ctx, w.pointer.Object)
		if err == nil || errors.Is(err, jetstream.ErrObjectNotFound) {
			return stored, err
		}
		wait.Reset(federationObjectRetryWait)
		select {
		case <-ctx.Done():
			return nil, err
		case <-wait.C:
		}
	}
}

// otherObjectOfPair returns the name of an object of the packages that
// carries the pair of this write and is not the object of this write: the
// package of another publish of the pair, with another digest. "" when
// there is none.
func (w federationWrite) otherObjectOfPair(ctx context.Context, store jetstream.ObjectStore) (string, error) {
	ctx, cancel := w.bounded(ctx)
	defer cancel()
	objects, err := store.List(ctx)
	if errors.Is(err, jetstream.ErrNoObjectsFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, obj := range objects {
		if obj.Name == w.pointer.Object {
			continue
		}
		epoch, version, _, err := structs.ParseFederationObjectName(obj.Name)
		if err == nil && epoch == w.pointer.Epoch && version == w.pointer.Version {
			return obj.Name, nil
		}
	}
	return "", nil
}

// buckets opens the object store of the packages and the bucket of the
// pointer and the history.
func (w federationWrite) buckets(ctx context.Context) (jetstream.ObjectStore, jetstream.KeyValue, error) {
	ctx, cancel := w.bounded(ctx)
	defer cancel()
	store, err := w.js.ObjectStore(ctx, bus.FederationPackagesBucket)
	if err != nil {
		return nil, nil, federationBusError(fmt.Errorf("opening the object store %s: %w", bus.FederationPackagesBucket, err))
	}
	kv, err := w.js.KeyValue(ctx, bus.FederationConfigBucket)
	if err != nil {
		return nil, nil, federationBusError(fmt.Errorf("opening the bucket %s: %w", bus.FederationConfigBucket, err))
	}
	return store, kv, nil
}

// writeObject writes the envelope as the object the pointer names.
func (w federationWrite) writeObject(ctx context.Context, store jetstream.ObjectStore) error {
	ctx, cancel := w.bounded(ctx)
	defer cancel()
	_, err := store.PutBytes(ctx, w.pointer.Object, w.envelope)
	return err
}

// writePointer writes the pointer on the key current at the revision read
// before, or creates the key when there was none.
func (w federationWrite) writePointer(ctx context.Context, kv jetstream.KeyValue, value []byte) (uint64, error) {
	ctx, cancel := w.bounded(ctx)
	defer cancel()
	if w.revision == 0 {
		return kv.Create(ctx, structs.FederationCurrentKey, value)
	}
	return kv.Update(ctx, structs.FederationCurrentKey, value, w.revision)
}

// pointerWritten tells, after the write of the pointer failed with no answer
// on its revision, whether a pointer of the pair of this write is written
// all the same, and at which revision. It is when the key current, at a
// revision after the one read before, holds the value of this write. It is
// too when the key holds the pointer of the next version of the same epoch
// (superseded): a publish takes the pair after the pointer or after the
// highest history key (federationNextPair), so a pointer of this pair was
// stored before it, or a history key of this pair exists, which unanswered
// then finds. The revision is then that of the pointer found, the next
// version's: the stream keeps one value of a key, and the one that was
// stored is gone with its revision, so whether it was the value of this
// write can't be read any more (unanswered, which answers the revision of
// the history key it writes; a publish never answers the revision 0). A
// later pointer than that says nothing of this pair (an origin move takes a
// new epoch), and counts as not written, as a pointer that can't be read
// does.
func (w federationWrite) pointerWritten(ctx context.Context, kv jetstream.KeyValue, value []byte) (revision uint64, written, superseded bool) {
	entry, err := kv.Get(ctx, structs.FederationCurrentKey)
	if err != nil || entry.Revision() <= w.revision {
		return 0, false, false
	}
	if bytes.Equal(entry.Value(), value) {
		return entry.Revision(), true, false
	}
	var current structs.FederationPointer
	if json.Unmarshal(entry.Value(), &current) != nil {
		return 0, false, false
	}
	if current.Epoch != w.pointer.Epoch || current.Version == 0 || current.Version-1 != w.pointer.Version {
		return 0, false, false
	}
	return entry.Revision(), true, true
}

// writeHistory writes the history entry on the key of the pair, after the
// pointer, and returns the revision it wrote, or why the entry is not
// there. The key is created; when it
// exists, a history entry there (federationHistory counts it) is kept and
// reported, and a value that is no history entry is replaced with an update
// at the revision read, so a value written since is not overwritten.
func (w federationWrite) writeHistory(ctx context.Context, kv jetstream.KeyValue) (uint64, error) {
	key := structs.FederationHistoryKey(w.pointer.Epoch, w.pointer.Version)
	data, err := json.Marshal(w.entry)
	if err != nil {
		return 0, fmt.Errorf("the pointer %d.%d was written, but not the history key %s: %w", w.pointer.Epoch, w.pointer.Version, key, err)
	}
	revision, err := kv.Create(ctx, key, data)
	if err == nil {
		return revision, nil
	}
	if !errors.Is(err, jetstream.ErrKeyExists) {
		return 0, fmt.Errorf("the pointer %d.%d was written, but not the history key %s: %w", w.pointer.Epoch, w.pointer.Version, key, err)
	}
	existing, getErr := kv.Get(ctx, key)
	if getErr != nil {
		return 0, fmt.Errorf("the pointer %d.%d was written, but the history key %s exists already and can't be read: %w",
			w.pointer.Epoch, w.pointer.Version, key, errors.Join(err, getErr))
	}
	invalid := validFederationHistoryEntry(existing.Value())
	if invalid == nil {
		return 0, fmt.Errorf("the pointer %d.%d was written, but the history key %s exists already and was kept: %w",
			w.pointer.Epoch, w.pointer.Version, key, err)
	}
	revision, err = kv.Update(ctx, key, data, existing.Revision())
	if err != nil {
		return 0, fmt.Errorf("the pointer %d.%d was written, but the history key %s holds no history entry (%v) and was not replaced: %w",
			w.pointer.Epoch, w.pointer.Version, key, invalid, err)
	}
	if w.logger != nil {
		w.logger.Warn("replaced a value on a history key that was no history entry",
			"history_key", key, "replaced_revision", existing.Revision(), "error", invalid)
	}
	return revision, nil
}

// atStep calls the step hook, when set.
func (w federationWrite) atStep(step string) {
	if w.step != nil {
		w.step(step)
	}
}

// replacedObject tells, after the pointer of this write was refused, whether
// the pointer another publish wrote names the object this write wrote, and
// the object holds this write's envelope: errFederationObjectReplaced then,
// and an error that says so when that can't be read; nil otherwise.
func (w federationWrite) replacedObject(ctx context.Context, store jetstream.ObjectStore, kv jetstream.KeyValue) error {
	entry, err := kv.Get(ctx, structs.FederationCurrentKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrKeyDeleted) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: the pointer can't be read again to tell: %w", errFederationObjectReplaced, err)
	}
	var current structs.FederationPointer
	if json.Unmarshal(entry.Value(), &current) != nil || current.Object != w.pointer.Object {
		return nil
	}
	stored, err := store.GetBytes(ctx, w.pointer.Object)
	if err != nil {
		return fmt.Errorf("%w: the object %s can't be read again to tell: %w", errFederationObjectReplaced, w.pointer.Object, err)
	}
	if !bytes.Equal(stored, w.envelope) {
		return nil
	}
	return fmt.Errorf("%w, and it does: another publish of the pair %d.%d won the pointer, and the object %s holds the same stack "+
		"with the signatures of this publish, not those of its history entry; publish the next version to supersede it",
		errFederationObjectReplaced, w.pointer.Epoch, w.pointer.Version, w.pointer.Object)
}

// federationBusError maps the errors of the bus that a retry may resolve to
// 503, with the error; others are returned as they are.
func federationBusError(err error) error {
	switch {
	case errors.Is(err, nats.ErrNoResponders), errors.Is(err, nats.ErrTimeout),
		errors.Is(err, nats.ErrConnectionClosed), errors.Is(err, nats.ErrConnectionReconnecting),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, jetstream.ErrNoStreamResponse),
		errors.Is(err, jetstream.ErrStreamNotFound), errors.Is(err, jetstream.ErrBucketNotFound),
		errors.Is(err, jetstream.ErrJetStreamNotEnabled):
		return structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "the federation streams can't be used now: %v", err)
	}
	return err
}

// federationConn is the long-lived in-process connection of the Federation
// endpoint into the account FEDERATION. It reconnects by itself when the
// embedded NATS server restarts; it is closed with the bus.
type federationConn struct {
	l      sync.Mutex
	nc     *nats.Conn
	js     jetstream.JetStream
	closed bool
}

// close closes the connection, on the shutdown of the bus; it is not made
// again.
func (c *federationConn) close() {
	c.l.Lock()
	defer c.l.Unlock()
	if c.nc != nil {
		c.nc.Close()
	}
	c.nc, c.js, c.closed = nil, nil, true
}

// federationJetStream returns the JetStream context of the connection of the
// Federation endpoint into the account FEDERATION, made once per server at
// its first use; a coded 503 error when the server runs no bus or JetStream
// can't be used yet.
func (s *Server) federationJetStream() (jetstream.JetStream, error) {
	if s.bus == nil {
		return nil, structs.NewErrRPCCoded(http.StatusServiceUnavailable, "the servers run no system bus")
	}
	if !s.bus.JetStreamReady() {
		return nil, structs.NewErrRPCCoded(http.StatusServiceUnavailable, "the system bus has no JetStream meta leader")
	}
	c := &s.federationConn
	c.l.Lock()
	defer c.l.Unlock()
	if c.closed {
		return nil, structs.NewErrRPCCoded(http.StatusServiceUnavailable, "the system bus is shut down")
	}
	if c.js != nil {
		return c.js, nil
	}
	nc, err := s.bus.ConnectFederation(nats.Name("norca-server-federation-endpoint"))
	if err != nil {
		return nil, structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "connecting to the account FEDERATION: %v", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("the JetStream context of the account FEDERATION: %w", err)
	}
	c.nc, c.js = nc, js
	return js, nil
}
