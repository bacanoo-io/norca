// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// CarriedStream is a stream of an account that CarryOverAccount carried
// over.
type CarriedStream struct {
	Name string

	// LastSeq is the last sequence of the stream in the target after the
	// carry-over: the one of the restored stream, or of the kept one.
	LastSeq uint64

	// Replaced is set when the target had the stream with a last sequence
	// below the store's: it was deleted and restored from the store.
	Replaced bool

	// Kept is set when the target had the stream at or above the last
	// sequence of the store: it was left as it is and nothing was restored.
	Kept bool
}

// StreamCarryError is the error of CarryOverAccount for the stream it failed
// on. When its restore request went unanswered, a clustered target may still
// have started the restore, which stalls without chunks and stays under the
// name (DeleteFailedRestore); every other failure leaves no stream of the
// carry-over behind.
type StreamCarryError struct {
	Account string
	Stream  string
	Err     error
}

func (e *StreamCarryError) Error() string {
	return fmt.Sprintf("bus: carrying the stream %s of the account %s over: %v", e.Stream, e.Account, e.Err)
}

func (e *StreamCarryError) Unwrap() error {
	return e.Err
}

const (
	// carryRequestTimeout bounds each request of a carry-over to the
	// JetStream API, each wait for a chunk of a snapshot and each write of
	// a chunk into a restore. The source stops a snapshot whose chunks are
	// not acknowledged within 5 seconds, and a restore stops when no chunk
	// arrives for 5 seconds (nats-server, jetstream_api.go).
	carryRequestTimeout = 30 * time.Second

	// restoreFinishWait bounds the wait for the answer to the end of a
	// restore, which comes once the stream is restored.
	restoreFinishWait = 2 * time.Minute

	// restoreCleanupWait bounds the cleanup of a failed restore, which runs
	// also after the context of the caller ended; restoreEndWait is the part
	// of it that waits for the end of the restore on the server.
	restoreCleanupWait = 30 * time.Second
	restoreEndWait     = 10 * time.Second

	// restoreInterestWait bounds the wait for the restore to take its first
	// chunk, tried again every restoreInterestRetry. A clustered restore runs
	// on the server that leads its stream, which subscribes to the chunks
	// and answers the request; the other servers learn the subscription over
	// their routes apart from the answer, so the first chunk sent from one of
	// them may find no responders for a moment. Nothing is delivered then, so
	// the chunk is sent again. It stays well below the 5 seconds the source
	// waits for the acknowledgment of a chunk.
	restoreInterestWait  = 2 * time.Second
	restoreInterestRetry = 20 * time.Millisecond
)

// statusHeader and descriptionHeader are the headers nats.go makes of the
// status line of a message ("NATS/1.0 408 No Interest").
const (
	statusHeader      = "Status"
	descriptionHeader = "Description"
)

// CarryOverAccount carries the streams of an account over from a JetStream
// store that no server uses, such as the store of a standalone bus kept aside
// (StandaloneStoreDir), into dst, a connection into the same account of
// another bus. It opens the store like ReadStoreKV and moves each stream with
// the JetStream snapshot and restore, which keeps its sequences
// (streamSnapshotRestore). A stream that dst already has is replaced, deleted
// and restored, when its last sequence is below the store's, and kept
// otherwise. A missing store has no streams. Only the account
// FederationAccountName can be carried over.
//
// The stream to replace is deleted before its snapshot starts: when the
// stream of the store can't be snapshotted or restored, dst is left without
// it until it is made again (by another call, or by whoever owns it). The
// check of the last sequences and the delete are not guarded against a
// writer of dst: the caller holds off its own writers of the account during
// the call (a stream made in between is replaced or kept by the next call).
//
// The streams are carried over in the order of their names; each is logged.
// On an error, the streams carried over before it are returned with it, and
// an error of a stream is a *StreamCarryError naming it. The failed stream is
// not left in dst (streamSnapshotRestore), with one exception: after a
// restore request that went unanswered, a clustered dst may keep a failed
// restore under the name, which refuses the next restore of it until
// DeleteFailedRestore removes it. A call again carries over what is left: the
// streams already carried over are kept.
func CarryOverAccount(ctx context.Context, storeDir, account string, maxStorage int64, dst *nats.Conn, logger hclog.Logger) ([]CarriedStream, error) {
	if account != FederationAccountName {
		return nil, fmt.Errorf("bus: only the account %s can be carried over, not %s", FederationAccountName, account)
	}
	ns, closeStore, err := openStore(storeDir, maxStorage, logger)
	if err != nil {
		return nil, err
	}
	defer closeStore()

	src, err := nats.Connect("", nats.InProcessServer(ns), nats.Name("norca-bus-store-reader"),
		nats.UserInfo(StoreReaderFederationUser, ""))
	if err != nil {
		return nil, fmt.Errorf("bus: connecting to the store %s: %w", storeDir, err)
	}
	defer src.Close()
	srcJS, err := jetstream.New(src)
	if err != nil {
		return nil, fmt.Errorf("bus: opening JetStream on the store %s: %w", storeDir, err)
	}
	dstJS, err := jetstream.New(dst)
	if err != nil {
		return nil, fmt.Errorf("bus: opening JetStream on the target of the carry-over: %w", err)
	}

	names, err := sortedStreamNames(ctx, srcJS)
	if err != nil {
		return nil, fmt.Errorf("bus: listing the streams of the account %s in the store %s: %w", account, storeDir, err)
	}
	carried := make([]CarriedStream, 0, len(names))
	for _, name := range names {
		c, storeLastSeq, err := carryOverStream(ctx, src, dst, srcJS, dstJS, name)
		if err != nil {
			return carried, &StreamCarryError{Account: account, Stream: name, Err: err}
		}
		result := "new"
		switch {
		case c.Replaced:
			result = "replaced"
		case c.Kept:
			result = "kept"
		}
		logger.Info("carried a stream over from the store", "account", account, "stream", name,
			"last_seq", c.LastSeq, "store_last_seq", storeLastSeq, "result", result)
		carried = append(carried, c)
	}
	return carried, nil
}

// DeleteFailedRestore removes what a failed restore of the stream name left
// in a clustered target, and reports whether it deleted anything. Such a
// restore (one whose request went unanswered, then stalled without chunks)
// keeps its stream assignment: STREAM.INFO answers that the stream is not
// found while the list of the streams still names it, and another restore of
// the name is refused ("stream name already in use, cannot restore") until it
// is deleted by name (nats-server 2.15.3 leaves failed restore assignments
// for explicit cleanup).
//
// Only that case is deleted. A stream that is found is kept, whatever its
// state: it is a live stream, and CarryOverAccount replaces or keeps it by its
// last sequence. A name that is not listed has nothing to delete. Any other
// error of the reads is returned, and nothing is deleted.
func DeleteFailedRestore(ctx context.Context, js jetstream.JetStream, name string) (bool, error) {
	_, err := carriedStreamInfo(ctx, js, name)
	switch {
	case err == nil:
		return false, nil
	case !errors.Is(err, jetstream.ErrStreamNotFound):
		return false, fmt.Errorf("bus: reading the stream %s: %w", name, err)
	}
	listed, err := streamListed(ctx, js, name)
	if err != nil {
		return false, fmt.Errorf("bus: listing the streams to find a failed restore of %s: %w", name, err)
	}
	if !listed {
		return false, nil
	}
	if err := deleteStream(ctx, js, name); err != nil {
		return false, fmt.Errorf("bus: deleting the failed restore of %s: %w", name, err)
	}
	return true, nil
}

// streamListed reports whether the list of the streams names the stream.
func streamListed(ctx context.Context, js jetstream.JetStream, name string) (bool, error) {
	names, err := sortedStreamNames(ctx, js)
	if err != nil {
		return false, err
	}
	return slices.Contains(names, name), nil
}

// sortedStreamNames lists the streams js sees, sorted.
func sortedStreamNames(ctx context.Context, js jetstream.JetStream) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, carryRequestTimeout)
	defer cancel()
	lister := js.StreamNames(ctx)
	names := []string{}
	for name := range lister.Name() {
		names = append(names, name)
	}
	if err := lister.Err(); err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// carryOverStream carries one stream over and returns it with the last
// sequence it has in the store.
func carryOverStream(ctx context.Context, src, dst *nats.Conn, srcJS, dstJS jetstream.JetStream, name string) (CarriedStream, uint64, error) {
	info, err := carriedStreamInfo(ctx, srcJS, name)
	if err != nil {
		return CarriedStream{}, 0, fmt.Errorf("reading the stream in the store: %w", err)
	}
	storeLastSeq := info.State.LastSeq

	carried := CarriedStream{Name: name}
	existing, err := carriedStreamInfo(ctx, dstJS, name)
	switch {
	case errors.Is(err, jetstream.ErrStreamNotFound):
	case err != nil:
		return CarriedStream{}, storeLastSeq, fmt.Errorf("reading the stream in the target: %w", err)
	case existing.State.LastSeq >= storeLastSeq:
		carried.LastSeq, carried.Kept = existing.State.LastSeq, true
		return carried, storeLastSeq, nil
	default:
		if err := deleteStream(ctx, dstJS, name); err != nil {
			return CarriedStream{}, storeLastSeq, fmt.Errorf("deleting the stream behind the store in the target: %w", err)
		}
		carried.Replaced = true
	}

	carried.LastSeq, err = streamSnapshotRestore(ctx, src, dst, name)
	if err != nil {
		return CarriedStream{}, storeLastSeq, err
	}
	return carried, storeLastSeq, nil
}

func carriedStreamInfo(ctx context.Context, js jetstream.JetStream, name string) (*jetstream.StreamInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, carryRequestTimeout)
	defer cancel()
	stream, err := js.Stream(ctx, name)
	if err != nil {
		return nil, err
	}
	return stream.CachedInfo(), nil
}

// deleteStream deletes a stream; a missing one is no error.
func deleteStream(ctx context.Context, js jetstream.JetStream, name string) error {
	ctx, cancel := context.WithTimeout(ctx, carryRequestTimeout)
	defer cancel()
	if err := js.DeleteStream(ctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return err
	}
	return nil
}

// snapshotAnswer is the answer to a snapshot request
// (natsserver.JSApiStreamSnapshotResponse); the configuration and the state
// go unchanged into the restore request.
type snapshotAnswer struct {
	natsserver.ApiResponse
	Config json.RawMessage `json:"config"`
	State  json.RawMessage `json:"state"`
}

// restoreRequest is natsserver.JSApiStreamRestoreRequest with the
// configuration and the state of the snapshot as they came.
type restoreRequest struct {
	Config json.RawMessage `json:"config"`
	State  json.RawMessage `json:"state"`
}

// restoredStream is the part of the answer to the end of a restore
// (natsserver.JSApiStreamCreateResponse) that is used.
type restoredStream struct {
	natsserver.ApiResponse
	State *struct {
		LastSeq uint64 `json:"last_seq"`
	} `json:"state"`
}

// streamSnapshotRestore copies a stream from the account of src into the
// account of dst with the JetStream snapshot and restore protocol, passing
// the chunks from one connection to the other without a file in between. The
// stream keeps its configuration (a mirror its Mirror), its first and last
// sequences and its messages, without its consumers. dst must not have the
// stream. It returns the last sequence of the restored stream.
//
// The protocol (nats-server 2.15.3, jetstream_api.go):
//   - $JS.API.STREAM.SNAPSHOT.<stream> on src with a deliver subject: the
//     answer holds the configuration and the state, then the chunks follow on
//     the deliver subject. A chunk with a reply subject is acknowledged there
//     once it is written, which opens the window of the source; the last chunk
//     has no reply subject. A message without a body ends the snapshot: the
//     status 204, or no header when the snapshot was smaller than one chunk, is
//     its success, any other status (408, 500) its failure.
//   - $JS.API.STREAM.RESTORE.<stream> on dst with the configuration and the
//     state: the answer names the subject the chunks are requested on. A
//     chunk is answered with an empty message once written, or with the error
//     of the restore. An empty request ends the restore; it is answered once
//     the stream is restored, with the stream or the error.
//
// The restore makes the stream with its first s2 block (RestoreStreamV2), and
// a failed restore can leave the stream with part of its messages. So on any
// failure after the restore request was answered, the restore is ended on
// the server and the stream is deleted from dst by name, also after ctx ended
// (restoreCleanupWait). A clustered dst holds the name for the restore from
// its request on, so the deleted stream is the restore's. A standalone dst
// holds it only from the first block on: a stream of the name made in
// between fails the restore and is deleted with it.
//
// A restore request that is refused, or not answered, is not cleaned up: a
// stream of the name in dst may be another's. An unanswered request may still
// start a restore on a clustered dst; without chunks it fails as stalled
// after 5 seconds without making data, and nats-server keeps its stream
// assignment until it is deleted.
func streamSnapshotRestore(ctx context.Context, src, dst *nats.Conn, stream string) (lastSeq uint64, err error) {
	inbox := src.NewInbox()
	sub, err := src.SubscribeSync(inbox)
	if err != nil {
		return 0, fmt.Errorf("subscribing to the snapshot: %w", err)
	}
	// A deliver subject without interest stops the snapshot on the source
	// (408 No Interest), also when the restore fails.
	defer func() { _ = sub.Unsubscribe() }()

	answer, err := apiRequest(ctx, src, "$JS.API.STREAM.SNAPSHOT."+stream,
		natsserver.JSApiStreamSnapshotRequest{DeliverSubject: inbox, NoConsumers: true})
	if err != nil {
		return 0, fmt.Errorf("starting the snapshot: %w", err)
	}
	var snapshot snapshotAnswer
	if err := json.Unmarshal(answer.Data, &snapshot); err != nil {
		return 0, fmt.Errorf("decoding the answer to the snapshot request: %w", err)
	}
	if snapshot.Error != nil {
		return 0, fmt.Errorf("starting the snapshot: %w", snapshot.Error)
	}
	var state struct {
		LastSeq uint64 `json:"last_seq"`
	}
	if err := json.Unmarshal(snapshot.State, &state); err != nil {
		return 0, fmt.Errorf("reading the state of the snapshot: %w", err)
	}

	answer, err = apiRequest(ctx, dst, "$JS.API.STREAM.RESTORE."+stream,
		restoreRequest{Config: snapshot.Config, State: snapshot.State})
	if err != nil {
		// Unanswered: nothing is deleted, see above.
		return 0, fmt.Errorf("starting the restore: %w", err)
	}
	// An answer that can't be read, or an error, started no restore; a
	// stream of the name is not ours.
	var restore natsserver.JSApiStreamRestoreResponse
	if err := json.Unmarshal(answer.Data, &restore); err != nil {
		return 0, fmt.Errorf("decoding the answer to the restore request: %w", err)
	}
	if restore.Error != nil {
		return 0, fmt.Errorf("starting the restore: %w", restore.Error)
	}

	if err := forwardSnapshot(ctx, src, dst, sub, restore.DeliverSubject); err != nil {
		return 0, errors.Join(err, cleanupRestore(ctx, dst, restore.DeliverSubject, stream))
	}
	lastSeq, err = finishRestore(ctx, dst, restore.DeliverSubject, state.LastSeq)
	if err != nil {
		// The restore ended with the answer, or does not answer: the end is
		// not requested again.
		return 0, errors.Join(err, cleanupRestore(ctx, dst, "", stream))
	}
	return lastSeq, nil
}

// apiRequest sends a request to the JetStream API and returns the answer.
func apiRequest(ctx context.Context, nc *nats.Conn, subject string, req any) (*nats.Msg, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, carryRequestTimeout)
	defer cancel()
	return nc.RequestWithContext(ctx, subject, body)
}

// forwardSnapshot passes the chunks of the snapshot arriving on sub to the
// restore at deliver, acknowledging each to the source once the restore
// wrote it, until the snapshot ends.
func forwardSnapshot(ctx context.Context, src, dst *nats.Conn, sub *nats.Subscription, deliver string) error {
	write := restoreFirstChunk
	for {
		msg, err := nextChunk(ctx, sub)
		if err != nil {
			return fmt.Errorf("waiting for a chunk of the snapshot: %w", err)
		}
		if len(msg.Data) == 0 {
			switch status := msg.Header.Get(statusHeader); status {
			case "", "204":
				return nil
			default:
				return fmt.Errorf("the snapshot failed: %s",
					strings.TrimSpace(status+" "+msg.Header.Get(descriptionHeader)))
			}
		}
		if err := write(ctx, dst, deliver, msg.Data); err != nil {
			return err
		}
		write = restoreChunk
		if msg.Reply != "" {
			if err := src.Publish(msg.Reply, nil); err != nil {
				return fmt.Errorf("acknowledging a chunk of the snapshot: %w", err)
			}
		}
	}
}

func nextChunk(ctx context.Context, sub *nats.Subscription) (*nats.Msg, error) {
	ctx, cancel := context.WithTimeout(ctx, carryRequestTimeout)
	defer cancel()
	return sub.NextMsgWithContext(ctx)
}

// restoreChunk writes a chunk into the restore; a non-empty answer is the
// error of the restore.
func restoreChunk(ctx context.Context, dst *nats.Conn, deliver string, chunk []byte) error {
	ctx, cancel := context.WithTimeout(ctx, carryRequestTimeout)
	defer cancel()
	answer, err := dst.RequestWithContext(ctx, deliver, chunk)
	if err != nil {
		return fmt.Errorf("writing a chunk of the restore: %w", err)
	}
	if len(answer.Data) == 0 {
		return nil
	}
	var failed natsserver.ApiResponse
	if err := json.Unmarshal(answer.Data, &failed); err != nil || failed.Error == nil {
		return fmt.Errorf("the restore refused a chunk: %q", answer.Data)
	}
	return fmt.Errorf("the restore refused a chunk: %w", failed.Error)
}

// restoreFirstChunk writes the first chunk into the restore like
// restoreChunk, sending it again while nobody takes it, up to
// restoreInterestWait (see there).
func restoreFirstChunk(ctx context.Context, dst *nats.Conn, deliver string, chunk []byte) error {
	deadline := time.Now().Add(restoreInterestWait)
	retry := time.NewTimer(restoreInterestRetry)
	defer retry.Stop()
	for {
		err := restoreChunk(ctx, dst, deliver, chunk)
		if !errors.Is(err, nats.ErrNoResponders) || time.Now().After(deadline) {
			return err
		}
		retry.Reset(restoreInterestRetry)
		select {
		case <-ctx.Done():
			return err
		case <-retry.C:
		}
	}
}

// finishRestore ends the restore and returns the last sequence of the
// restored stream, which must reach the one of the snapshot. It may be
// higher: a restored mirror may follow its source at once.
func finishRestore(ctx context.Context, dst *nats.Conn, deliver string, snapshotLastSeq uint64) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, restoreFinishWait)
	defer cancel()
	answer, err := dst.RequestWithContext(ctx, deliver, nil)
	if err != nil {
		return 0, fmt.Errorf("ending the restore: %w", err)
	}
	var restored restoredStream
	if err := json.Unmarshal(answer.Data, &restored); err != nil {
		return 0, fmt.Errorf("decoding the end of the restore: %w", err)
	}
	if restored.Error != nil {
		return 0, fmt.Errorf("the restore failed: %w", restored.Error)
	}
	if restored.State == nil {
		return 0, errors.New("the end of the restore has no stream state")
	}
	if restored.State.LastSeq < snapshotLastSeq {
		return 0, fmt.Errorf("the restore ended at sequence %d, the snapshot at %d", restored.State.LastSeq, snapshotLastSeq)
	}
	return restored.State.LastSeq, nil
}

// cleanupRestore removes what a failed restore left in dst. With deliver set,
// it ends the restore first and waits for its answer, so that the server is
// done with the stream before it is deleted: a restore that misses chunks
// fails on the end, and one that got them all has made the stream already.
// It runs within restoreCleanupWait, also after ctx ended.
func cleanupRestore(ctx context.Context, dst *nats.Conn, deliver, stream string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restoreCleanupWait)
	defer cancel()
	if deliver != "" {
		endCtx, endCancel := context.WithTimeout(ctx, restoreEndWait)
		// The answer is not needed, only that the restore is over: it may
		// have ended already (no responders) or fail on the missing chunks.
		_, _ = dst.RequestWithContext(endCtx, deliver, nil)
		endCancel()
	}
	js, err := jetstream.New(dst)
	if err != nil {
		return fmt.Errorf("opening JetStream to delete the stream of the failed restore: %w", err)
	}
	if err := js.DeleteStream(ctx, stream); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		return fmt.Errorf("deleting the stream of the failed restore: %w", err)
	}
	return nil
}
