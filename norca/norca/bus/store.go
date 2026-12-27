// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package bus

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/go-hclog"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// KVEntry is a key of a key-value bucket, with its NATS key.
type KVEntry struct {
	Key   string
	Value []byte
}

// ReadStoreKV reads the keys of a key-value bucket from a JetStream store
// that no server uses, such as the store of a standalone bus kept aside
// (StandaloneStoreDir): it starts a temporary standalone server without
// listeners on the store. A missing store or bucket returns no keys. Opening
// the store takes as long as its streams need; the reading after it is
// bounded by storeReadTimeout.
func ReadStoreKV(ctx context.Context, storeDir, bucket string, maxStorage int64, logger hclog.Logger) ([]KVEntry, error) {
	ns, closeStore, err := openStore(ctx, storeDir, maxStorage, logger)
	if err != nil {
		return nil, err
	}
	defer closeStore()
	ctx, cancel := context.WithTimeout(ctx, storeReadTimeout)
	defer cancel()

	// The streams are in the bus account: the connection without
	// credentials lands in it.
	nc, err := nats.Connect("", nats.InProcessServer(ns), nats.Name("norca-bus-store-reader"))
	if err != nil {
		return nil, err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, err
	}
	kv, err := js.KeyValue(ctx, bucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		// A standalone server does not open a stream that a cluster
		// replicated, but creating the bucket takes over the messages on the
		// disk. Without it the keys would be taken for missing.
		if _, err := os.Stat(streamDir(storeDir, "KV_"+bucket)); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		kv, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, Storage: jetstream.FileStorage})
	}
	if err != nil {
		return nil, err
	}
	lister, err := kv.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	// Stopped also on an early return, so the watch of the lister ends.
	defer func() { _ = lister.Stop() }()
	var out []KVEntry
	for key := range lister.Keys() {
		e, err := kv.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("bus: reading %q: %w", key, err)
		}
		out = append(out, KVEntry{Key: key, Value: e.Value()})
	}
	return out, nil
}

// storeReadTimeout bounds the reading of the keys from an open store.
const storeReadTimeout = 5 * time.Minute

// streamDir is where the store in storeDir keeps a stream of the bus account.
func streamDir(storeDir, stream string) string {
	return filepath.Join(storeDir, natsserver.JetStreamStoreDir, AccountName, "streams", stream)
}

// openStore starts a temporary standalone server without listeners on a
// JetStream store that no server uses. It has the accounts of
// storeReaderConfig: a connection without credentials lands in the bus
// account. It waits until the streams of the store are open, or ctx ends.
// closeStore shuts the server down.
func openStore(ctx context.Context, storeDir string, maxStorage int64, logger hclog.Logger) (ns *natsserver.Server, closeStore func(), err error) {
	opts := &natsserver.Options{}
	if err := opts.ProcessConfigString(storeReaderConfig); err != nil {
		return nil, nil, fmt.Errorf("bus: configuring the store reader: %w", err)
	}
	opts.ServerName = "norca-bus-store-reader"
	opts.DontListen = true
	opts.JetStream = true
	opts.StoreDir = storeDir
	opts.JetStreamMaxMemory = 32 << 20
	opts.JetStreamMaxStore = maxStorage
	opts.NoSigs = true
	ns, err = natsserver.NewServer(opts)
	if err != nil {
		return nil, nil, fmt.Errorf("bus: opening the store %s: %w", storeDir, err)
	}
	ns.SetLoggerV2(&natsLogger{logger: logger.Named("store-reader")}, false, false, false)
	started := make(chan struct{})
	go func() {
		defer close(started)
		ns.Start()
	}()
	closeStore = func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	}
	select {
	case <-started:
	case <-ctx.Done():
		// A server cannot be stopped while it opens its streams.
		go func() {
			<-started
			closeStore()
		}()
		return nil, nil, ctx.Err()
	}
	if !ns.ReadyForConnections(startTimeout) {
		closeStore()
		return nil, nil, fmt.Errorf("bus: the store %s did not open within %s", storeDir, startTimeout)
	}
	return ns, closeStore, nil
}
