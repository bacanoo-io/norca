// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/api/contexts"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/posener/complete"
)

// allocMoveSettleWait is how long the command waits, once the evaluation of the
// move ended, for the allocation to stop and for its replacement. It matters only
// when that evaluation did not do the work itself, as when it was canceled for a
// newer one of the job.
const allocMoveSettleWait = 30 * time.Second

type AllocMoveCommand struct {
	Meta

	// settleWait and pollInterval replace allocMoveSettleWait and updateWait in
	// tests.
	settleWait, pollInterval time.Duration
}

func (c *AllocMoveCommand) Name() string { return "alloc move" }

func (c *AllocMoveCommand) Synopsis() string {
	return "Move a running allocation to another node or datacenter"
}

func (c *AllocMoveCommand) Help() string {
	helpText := `
Usage: norca alloc move [options] <allocation>

  Move one allocation to a node or a datacenter: it is stopped like a migration,
  and its replacement is placed there. Without -node and -datacenter the servers
  choose another node of its datacenter. The servers first check that the
  scheduler can place the replacement on the target; if not, the move is refused
  and the allocation keeps running.

  The target is not reserved. When other work takes it before the replacement is
  placed, the replacement goes to another node, and the command says so and exits
  with 1.

  The disruption budget of the task group applies, also with -force. The group
  does not have to allow rebalancing, and the rebalancer may be off.

  The command follows the evaluation of the move until the replacement is
  placed, and does not wait until it runs. It is safe to stop the command early
  with ctrl-c: the move goes on.

  Exit codes: 0 when the replacement is on the node or in the datacenter that was
  asked for, or without a target on another node of its datacenter, when a dry
  run passed, or with -detach when the move was written; 2 when the move was
  refused, and nothing was changed; 1 on an error, when the allocation was
  stopped and its replacement is elsewhere or not placed, or when it still runs:
  an update of its job at the same time can take the mark of the move back.
  After an error that leaves the outcome of the move unknown, the command says so:
  check the allocation before you try again.

  When ACLs are enabled, this command requires a token with the
  'alloc-lifecycle' and 'read-job' capabilities for the allocation's namespace.
  The 'node:read' capability is needed for a prefix of a node ID in -node, and
  to check the datacenter when the scheduler chose another node than the servers
  expected.

General Options:

  ` + generalOptionsUsage(usageOptsDefault) + `

Move Specific Options:

  -node=<node ID>
    The node to move the allocation to. A prefix of the ID is enough.

  -datacenter=<datacenter>
    The datacenter to move the allocation to. The scheduler chooses the node.
    Cannot be used with -node.

  -dry-run
    Only check the move and show its target. Nothing is changed.

  -force
    Accept what the move loses or changes: data of the allocation that stays on
    its node, a batch job that starts over, and a replacement that runs another
    version of the job. With interrupted = "fail" in the reschedule block, a
    batch job does not start over: the move ends the work. The move is refused
    without -force, with the reasons. It accepts no other refusal.

  -detach
    Return once the move is written, instead of following it. The ID of its
    evaluation is printed, which can be used with the eval status command.

  -json
    Output the result and the replacement as one JSON document. The replacement
    is null with -detach, for a dry run and for a refused move. The exit codes
    stay, and messages go to standard error.
`
	return strings.TrimSpace(helpText)
}

func (c *AllocMoveCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-node":       c.predict(contexts.Nodes),
			"-datacenter": complete.PredictAnything,
			"-dry-run":    complete.PredictNothing,
			"-force":      complete.PredictNothing,
			"-detach":     complete.PredictNothing,
			"-json":       complete.PredictNothing,
		})
}

func (c *AllocMoveCommand) AutocompleteArgs() complete.Predictor {
	return c.predict(contexts.Allocs)
}

// predict completes the prefix of an ID of the context.
func (c *AllocMoveCommand) predict(context contexts.Context) complete.Predictor {
	return complete.PredictFunc(func(a complete.Args) []string {
		client, err := c.Meta.Client()
		if err != nil {
			return nil
		}
		resp, _, err := client.Search().PrefixSearch(a.Last, context, nil)
		if err != nil {
			return nil
		}
		return resp.Matches[context]
	})
}

func (c *AllocMoveCommand) Run(args []string) int {
	var opts api.AllocMoveOptions
	var detach, jsonOutput bool

	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&opts.NodeID, "node", "", "")
	flags.StringVar(&opts.Datacenter, "datacenter", "", "")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "")
	flags.BoolVar(&opts.Force, "force", false, "")
	flags.BoolVar(&detach, "detach", false, "")
	flags.BoolVar(&jsonOutput, "json", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}

	args = flags.Args()
	if len(args) != 1 {
		c.Ui.Error("This command takes one argument: <allocation>")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	if err := checkMoveTargets(flags); err != nil {
		c.Ui.Error(err.Error())
		c.Ui.Error(commandErrorText(c))
		return 1
	}

	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	alloc, err := lookupMovingAlloc(client, args[0])
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	if opts.NodeID != "" {
		if opts.NodeID, err = lookupMoveTarget(client, opts.NodeID); err != nil {
			c.Ui.Error(err.Error())
			return 1
		}
	}

	res, wm, err := client.Allocations().Move(alloc.ID, &opts, &api.WriteOptions{Namespace: alloc.Namespace})
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error moving allocation %q: %s", limit(alloc.ID, shortId), err))
		switch {
		case strings.Contains(err.Error(), "can't find method"):
			// The leader does not know the call.
			c.Ui.Error("Nothing was written: the servers are too old to move an allocation.")
		case !opts.DryRun && !isClientError(err):
			c.Ui.Error(fmt.Sprintf("The move may have been written all the same. "+
				"Check the allocation with \"norca alloc status %s\" before you try again.", limit(alloc.ID, shortId)))
		}
		return 1
	}

	code := 0
	if res.RefusalKind != "" {
		code = 2
	} else if err := checkMoveAnswer(res, opts.DryRun); err != nil {
		c.Ui.Error(fmt.Sprintf("%s\nCheck the allocation with \"norca alloc status %s\".", err, limit(alloc.ID, shortId)))
		return c.finish(jsonOutput, 1, res, nil)
	}
	if !jsonOutput {
		c.Ui.Output(formatAllocMove(res))
	}
	if code != 0 || opts.DryRun || detach {
		return c.finish(jsonOutput, code, res, nil)
	}

	// The move is written: follow it.
	f := &allocMoveFollower{
		client: client,
		res:    res,
		name:   alloc.Name,
		index:  wm.LastIndex,
		node:   opts.NodeID,
		wait:   cmp.Or(c.settleWait, allocMoveSettleWait),
		poll:   cmp.Or(c.pollInterval, updateWait),
	}
	// Whether the evaluation could be read is not used, nor how it ended: what
	// counts is where the replacement is, and an evaluation that fails for another
	// group is no failure of the move.
	if jsonOutput {
		if err := f.waitForEval(); err != nil {
			c.Ui.Error(err.Error())
		}
	} else {
		// Its deployment is the one of the last update of the job.
		mon := newMonitor(c.Ui, client, shortId)
		mon.evalsOnly = true
		mon.monitor(res.EvalID)
	}
	out, err := f.follow()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("The move was written, but what became of it could not be read: %s\n"+
			"Check the allocation with \"norca alloc status %s\".", err, limit(res.AllocID, shortId)))
		return c.finish(jsonOutput, 1, res, out.replacement)
	}
	text, ok := formatAllocMoveOutcome(res, &out, f.wait)
	switch {
	case !ok:
		code = 1
		c.Ui.Error(text)
	case !jsonOutput:
		c.Ui.Output(text)
	case !out.linked:
		// The document does not tell that the data did not move.
		c.Ui.Error(text)
	}
	return c.finish(jsonOutput, code, res, out.replacement)
}

// finish prints the document of -json and returns the exit code.
func (c *AllocMoveCommand) finish(jsonOutput bool, code int, res *api.AllocMoveResult, replacement *allocMoveReplacement) int {
	if !jsonOutput {
		return code
	}
	out, err := Format(true, "", allocMoveOutput{Result: res, Replacement: replacement})
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}
	c.Ui.Output(out)
	return code
}

// checkMoveAnswer returns an error when an answer that is no refusal does not say
// that it did what was asked for.
func checkMoveAnswer(res *api.AllocMoveResult, dryRun bool) error {
	switch {
	case dryRun && !res.DryRun:
		return errors.New("The servers answered not as to a dry run: the allocation may have been moved.")
	case !dryRun && !res.Moved:
		return errors.New("The servers answered neither that the move was written nor that it was refused.")
	default:
		return nil
	}
}

// checkMoveTargets returns an error for two targets, and for a target flag
// without a value: with an empty variable of a script the allocation would move
// to a node the servers choose.
func checkMoveTargets(flags *flag.FlagSet) error {
	var err error
	targets := 0
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "node" && f.Name != "datacenter" {
			return
		}
		targets++
		if f.Value.String() == "" {
			err = fmt.Errorf("The -%s flag has no value", f.Name)
		}
	})
	if targets > 1 {
		return errors.New("-node and -datacenter cannot be used together")
	}
	return err
}

// lookupMovingAlloc returns the only allocation with the prefix. The error is
// suitable for displaying to users.
func lookupMovingAlloc(client *api.Client, prefix string) (*api.AllocationListStub, error) {
	if len(prefix) == 1 {
		return nil, errors.New("Alloc ID must contain at least two characters.")
	}
	allocs, _, err := client.Allocations().PrefixList(sanitizeUUIDPrefix(prefix))
	if err != nil {
		return nil, fmt.Errorf("Error querying allocation: %w", err)
	}
	// The servers get the prefix without its last character when its length is
	// odd: the allocation found must have that one too.
	allocs = slices.DeleteFunc(allocs, func(a *api.AllocationListStub) bool { return !hasIDPrefix(a.ID, prefix) })
	switch len(allocs) {
	case 0:
		return nil, fmt.Errorf("No allocation(s) with prefix or id %q found", prefix)
	case 1:
		return allocs[0], nil
	default:
		return nil, fmt.Errorf("Prefix matched multiple allocations\n\n%s", formatAllocListStubs(allocs, false, shortId))
	}
}

// lookupMoveTarget returns the full ID of the node. Only a prefix is looked up,
// so a full ID needs no node:read. The error is suitable for displaying to users.
func lookupMoveTarget(client *api.Client, nodeID string) (string, error) {
	if helper.IsUUID(nodeID) {
		return nodeID, nil
	}
	id, err := lookupNodeID(client.Nodes(), nodeID)
	if isPermissionDenied(err) {
		return "", fmt.Errorf("%w\nA prefix of a node ID needs the 'node:read' capability, a full node ID does not.", err)
	}
	if err != nil {
		return "", err
	}
	if !hasIDPrefix(id, nodeID) {
		return "", fmt.Errorf("No node(s) with prefix or id %q found", nodeID)
	}
	return id, nil
}

func hasIDPrefix(id, prefix string) bool {
	return strings.HasPrefix(strings.ToLower(id), strings.ToLower(prefix))
}

// isPermissionDenied returns whether the error is a 403 of the API.
func isPermissionDenied(err error) bool { return hasStatus(err, http.StatusForbidden) }

// isNotFound returns whether the error is a 404 of the API.
func isNotFound(err error) bool { return hasStatus(err, http.StatusNotFound) }

func hasStatus(err error, status int) bool {
	var respErr api.UnexpectedResponseError
	return errors.As(err, &respErr) && respErr.StatusCode() == status
}

// isClientError returns whether the error is a 4xx of the API. Such a request was
// refused. After any other error it may have been carried out: the servers may not
// know it themselves, and a leader that dies or a connection that breaks leaves
// only an error such as "rpc error: EOF".
func isClientError(err error) bool {
	var respErr api.UnexpectedResponseError
	return errors.As(err, &respErr) && respErr.StatusCode() >= 400 && respErr.StatusCode() < 500
}

// formatAllocMove renders the answer of the servers.
func formatAllocMove(res *api.AllocMoveResult) string {
	var b strings.Builder
	list := func(title string, lines []string) {
		if len(lines) > 0 {
			fmt.Fprintf(&b, "\n%s:\n  * %s", title, strings.Join(lines, "\n  * "))
		}
	}

	if res.RefusalKind != "" {
		fmt.Fprintf(&b, "Refused to move allocation %s: %s (%s)\nNothing was changed.",
			limit(res.AllocID, shortId), res.Refusal, res.RefusalKind)
		list("-force would accept", res.Warnings)
		list("Not checked", res.Unchecked)
		return b.String()
	}

	if res.DryRun {
		b.WriteString("Dry run, nothing was changed. The allocation can move:\n")
	}
	to := moveNodeName(res.TargetNodeName, res.TargetNodeID)
	if res.HintDatacenter != "" {
		to = fmt.Sprintf("datacenter %s, on a node the scheduler chooses (the best one now is %s)", res.HintDatacenter, to)
	} else {
		to = fmt.Sprintf("%s, datacenter %s", to, res.TargetDatacenter)
	}
	rows := []string{
		"Allocation|" + limit(res.AllocID, shortId),
		fmt.Sprintf("Job|%s, group %s, namespace %s", res.JobID, res.Group, res.Namespace),
		fmt.Sprintf("From|%s, datacenter %s", moveNodeName(res.NodeName, res.NodeID), res.Datacenter),
		"To|" + to,
	}
	if res.Scored {
		rows = append(rows, fmt.Sprintf("Score|%.2f -> %.2f", shownScore(res.ScoreBefore), shownScore(res.ScoreAfter)))
	}
	if res.EvalID != "" {
		rows = append(rows, "Evaluation|"+res.EvalID)
	}
	b.WriteString(formatKV(rows))
	list("Accepted with -force", res.Warnings)
	list("Not checked", res.Unchecked)
	return b.String()
}

// moveNodeName is the name of a node with its short ID.
func moveNodeName(name, id string) string {
	if name == "" {
		return limit(id, shortId)
	}
	return fmt.Sprintf("%s (%s)", name, limit(id, shortId))
}

// allocMoveOutput is the document of -json.
type allocMoveOutput struct {
	Result *api.AllocMoveResult

	// Replacement is nil when the command did not look for it or found none.
	Replacement *allocMoveReplacement
}

// allocMoveReplacement is the allocation that replaces the moved one.
type allocMoveReplacement struct {
	AllocID, NodeID, NodeName string
}

// allocMoveOutcome is what became of a move that was written.
type allocMoveOutcome struct {
	// stopped is whether the allocation stopped. While it is not, marked is
	// whether it is still marked to move, and behind whether the answer was older
	// than the move, so that it says nothing about the mark.
	stopped, marked, behind bool

	// replacement is nil when none was found. linked is whether the servers
	// know it as the replacement of the allocation, and onTarget whether it is
	// where the move was to bring it.
	replacement      *allocMoveReplacement
	linked, onTarget bool

	// blockedEval is the evaluation that waits for room for the replacement, ""
	// when there is none.
	blockedEval string
}

// allocMoveFollower finds out what became of a move that was written.
type allocMoveFollower struct {
	client *api.Client
	res    *api.AllocMoveResult

	// name is the name of the allocation, and index the index of the write of
	// the move.
	name  string
	index uint64

	// node is the node that was asked for, "" when only a datacenter counts.
	node string

	// wait is how long follow waits for an outcome, and poll the time between
	// two requests.
	wait, poll time.Duration
}

func (f *allocMoveFollower) query() *api.QueryOptions {
	return &api.QueryOptions{Namespace: f.res.Namespace}
}

// waitForEval waits until the evaluation of the move and those after it ended. It
// does what the monitor does, which writes to standard output.
func (f *allocMoveFollower) waitForEval() error {
	for id := f.res.EvalID; id != ""; {
		eval, _, err := f.client.Evaluations().Info(id, f.query())
		if err != nil {
			return fmt.Errorf("reading evaluation %s: %w", limit(id, shortId), err)
		}
		switch eval.Status {
		case api.EvalStatusComplete, api.EvalStatusFailed, api.EvalStatusCancelled:
			id = eval.NextEval
		default:
			time.Sleep(f.poll)
		}
	}
	return nil
}

// follow looks for the outcome until it is known or the wait is over. A read that
// fails is tried again, as the leader may change, but for a missing right.
func (f *allocMoveFollower) follow() (allocMoveOutcome, error) {
	deadline := time.Now().Add(f.wait)
	for {
		out, known, err := f.look()
		if known || isPermissionDenied(err) || time.Now().After(deadline) {
			return out, err
		}
		time.Sleep(f.poll)
	}
}

// look reads the outcome once, and returns whether it is known: if not, it may
// still change by itself.
func (f *allocMoveFollower) look() (out allocMoveOutcome, known bool, err error) {
	alloc, err := f.alloc(f.res.AllocID)
	if err != nil {
		return out, false, err
	}
	if alloc.DesiredStatus == api.AllocDesiredStatusRun && !clientTerminal(alloc.ClientStatus) {
		// An update of the job that was planned before the move writes the old
		// transition back. Nothing marks the allocation again then.
		out.marked = alloc.DesiredTransition.ShouldMigrate()
		out.behind = alloc.ModifyIndex <= f.index
		return out, !out.marked && !out.behind, nil
	}
	out.stopped = true

	replacement, err := f.newest(alloc.NextAllocation)
	out.linked = replacement != nil
	if err == nil && replacement == nil {
		replacement, out.linked, err = f.unlinkedReplacement()
	}
	if err != nil {
		return out, false, err
	}
	if replacement == nil {
		out.blockedEval, err = f.findBlockedEval()
		return out, out.blockedEval != "", err
	}
	out.replacement = &allocMoveReplacement{
		AllocID: replacement.ID, NodeID: replacement.NodeID, NodeName: replacement.NodeName,
	}
	out.onTarget, err = f.isOnTarget(out.replacement)
	return out, err == nil, err
}

func (f *allocMoveFollower) alloc(id string) (*api.Allocation, error) {
	alloc, _, err := f.client.Allocations().Info(id, f.query())
	if err != nil {
		return nil, fmt.Errorf("reading allocation %s: %w", limit(id, shortId), err)
	}
	return alloc, nil
}

// newest returns the last allocation of the chain of replacements that starts with
// the allocation id, nil when that is "" or older than the move. A running
// allocation can have a replacement from before the move: it was placed while its
// client was disconnected, and stopped when the client came back.
func (f *allocMoveFollower) newest(id string) (*api.Allocation, error) {
	var last *api.Allocation
	seen := map[string]bool{f.res.AllocID: true}
	for id != "" && !seen[id] {
		seen[id] = true
		alloc, err := f.alloc(id)
		if err != nil {
			return nil, err
		}
		if alloc.CreateIndex <= f.index {
			break
		}
		last, id = alloc, alloc.NextAllocation
	}
	return last, nil
}

// clientTerminal returns whether a client that reports the status runs the
// allocation no more.
func clientTerminal(status string) bool {
	switch status {
	case api.AllocClientStatusComplete, api.AllocClientStatusFailed, api.AllocClientStatusLost:
		return true
	default:
		return false
	}
}

// unlinkedReplacement returns the replacement when the allocation has no link to
// it, nil when there is none. The scheduler stops the allocation and places its
// replacement in one plan; when only the target was taken meanwhile, the stop is
// kept, and the next plan fills the free name of the group. So it is the newest
// allocation of the same name that was created after the move and replaces no other
// allocation. A canary can have the same name. linked is whether the replacement
// has the link after all, when the read of the allocation was older.
func (f *allocMoveFollower) unlinkedReplacement() (replacement *api.Allocation, linked bool, err error) {
	// The newest comes first.
	allocs, _, err := f.client.Jobs().Allocations(f.res.JobID, false, f.query())
	if err != nil {
		return nil, false, fmt.Errorf("reading the allocations of job %s: %w", f.res.JobID, err)
	}
	for _, a := range allocs {
		if a.CreateIndex <= f.index || a.TaskGroup != f.res.Group || a.Name != f.name ||
			a.DeploymentStatus != nil && a.DeploymentStatus.Canary {
			continue
		}
		ours, linked, err := f.origin(a.ID)
		if err != nil {
			return nil, false, err
		}
		if ours {
			replacement, err := f.newest(a.ID)
			return replacement, linked, err
		}
	}
	return nil, false, nil
}

// origin follows the links of an allocation back to the first one. ours is whether
// that is the moved allocation, and linked is true then, or one that was created
// after the move and replaces none.
func (f *allocMoveFollower) origin(id string) (ours, linked bool, err error) {
	seen := map[string]bool{}
	for !seen[id] {
		seen[id] = true
		alloc, err := f.alloc(id)
		switch {
		case isNotFound(err):
			// It was garbage collected, so it is older than the move.
			return false, false, nil
		case err != nil:
			return false, false, err
		case alloc.CreateIndex <= f.index:
			return false, false, nil
		case alloc.PreviousAllocation == "":
			return true, false, nil
		case alloc.PreviousAllocation == f.res.AllocID:
			return true, true, nil
		}
		id = alloc.PreviousAllocation
	}
	return false, false, nil
}

// findBlockedEval returns the ID of the blocked evaluation of the group, "" when
// there is none. One without failed groups ran out of tries for all of them.
func (f *allocMoveFollower) findBlockedEval() (string, error) {
	evals, _, err := f.client.Jobs().Evaluations(f.res.JobID, f.query())
	if err != nil {
		return "", fmt.Errorf("reading the evaluations of job %s: %w", f.res.JobID, err)
	}
	for _, e := range evals {
		if e.Status == api.EvalStatusBlocked && (len(e.FailedTGAllocs) == 0 || e.FailedTGAllocs[f.res.Group] != nil) {
			return e.ID, nil
		}
	}
	return "", nil
}

// isOnTarget returns whether the replacement is on the node that was asked for,
// or else on another node of the datacenter of the target. The node it came from
// is never the target.
func (f *allocMoveFollower) isOnTarget(r *allocMoveReplacement) (bool, error) {
	switch {
	case r.NodeID == f.res.NodeID:
		return false, nil
	case r.NodeID == f.res.TargetNodeID:
		return true, nil
	case f.node != "":
		return false, nil
	}

	node, _, err := f.client.Nodes().Info(r.NodeID, nil)
	if err == nil {
		return node.Datacenter == f.res.TargetDatacenter, nil
	}
	hint := ""
	if isPermissionDenied(err) {
		hint = " (this needs the 'node:read' capability)"
	}
	return false, fmt.Errorf("the replacement %s is placed on %s, but it is not known whether that is in datacenter %s%s: %w",
		limit(r.AllocID, shortId), moveNodeName(r.NodeName, r.NodeID), f.res.TargetDatacenter, hint, err)
}

// formatAllocMoveOutcome renders the outcome of a move that was written, and
// returns whether it is the one that was asked for. waited is how long the command
// waited for it.
func formatAllocMoveOutcome(res *api.AllocMoveResult, out *allocMoveOutcome, waited time.Duration) (string, bool) {
	name := "Allocation " + limit(res.AllocID, shortId)
	switch {
	case !out.stopped && out.marked:
		return fmt.Sprintf("%s still runs on %s: it is marked to move, but did not stop within %s.\n"+
			"Check its evaluation with \"norca eval status %s\".",
			name, moveNodeName(res.NodeName, res.NodeID), waited, limit(res.EvalID, shortId)), false
	case !out.stopped && out.behind:
		return fmt.Sprintf("%s: what became of the move is not known, because the server that answers is behind the move.\n"+
			"Check the allocation with \"norca alloc status %s\".", name, limit(res.AllocID, shortId)), false
	case !out.stopped:
		return fmt.Sprintf("%s still runs on %s and is not marked any more: "+
			"an update of its job that was planned before the move took the mark back.\nNothing was moved. Move it again.",
			name, moveNodeName(res.NodeName, res.NodeID)), false
	case out.blockedEval != "":
		return fmt.Sprintf("%s stopped, but not placed: evaluation %s is blocked", name, limit(out.blockedEval, shortId)), false
	case out.replacement == nil:
		return fmt.Sprintf("%s stopped, but no replacement was found within %s.\n"+
			"Check the job with \"norca job status -namespace %s %s\".", name, waited, res.Namespace, res.JobID), false
	}

	r := out.replacement
	node := moveNodeName(r.NodeName, r.NodeID)
	var text string
	if out.onTarget {
		text = fmt.Sprintf("%s moved: its replacement %s is placed on %s", name, limit(r.AllocID, shortId), node)
	} else {
		text = fmt.Sprintf("%s moved, but not to the target: placed on %s\nIts replacement is allocation %s.",
			name, node, limit(r.AllocID, shortId))
		if r.NodeID == res.NodeID {
			text += " It is back on the node it came from: the target could not take it any more."
		}
	}
	if !out.linked {
		text += "\nThe scheduler could not place it in the step that stopped the allocation: it has no link to the moved allocation, " +
			"so the data of its ephemeral disk did not move with it."
	}
	return text, out.onTarget
}
