// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	log "github.com/hashicorp/go-hclog"
	kms "github.com/hashicorp/go-kms-wrapping/v2"
	"github.com/hashicorp/go-kms-wrapping/v2/aead"
	"golang.org/x/time/rate"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/crypto"
	"github.com/bacanoo-io/norca/norca/norca/seal"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const nomadKeystoreExtension = ".nks.json"

type claimSigner interface {
	SignClaims(*structs.IdentityClaims) (string, string, error)
}

var _ claimSigner = &Encrypter{}

// Encrypter is the keyring for encrypting variables and signing workload
// identities.
type Encrypter struct {
	srv          *Server
	keystorePath string

	keyring map[string]*keyset
	lock    sync.RWMutex

	// sealedKeys (Norca) are the keystore files whose keys could not be
	// unwrapped because the server is sealed, by key ID; guarded by lock.
	sealedKeys map[string]*structs.KeyEncryptionKeyWrapper

	// storedWraps (Norca) are the seal wraps of every keystore file, by key
	// ID (see sealWrapTags); guarded by storeLock, which serializes the
	// writes of the keystore.
	storedWraps map[string][]string
	wrapsLock   sync.Mutex
	storeLock   sync.Mutex

	// closed (Norca) is set by Close: nothing is written to the keystore
	// any more; guarded by storeLock.
	closed bool
}

// errKeystoreClosed is the error of a write to the keystore of a server that
// was shut down.
var errKeystoreClosed = errors.New("the keystore is closed: the server was shut down")

// Close ends the writes to the keystore: one that is under way is waited
// for, a later one fails with errKeystoreClosed. Server.Shutdown calls it,
// so that nothing writes a key file once Shutdown returned. Routines of the
// leader that nothing waits for (initializeKeyring) could otherwise still
// leave a key file behind, of a key the state never heard of.
func (e *Encrypter) Close() {
	e.storeLock.Lock()
	defer e.storeLock.Unlock()
	e.closed = true
}

type keyset struct {
	rootKey    *structs.RootKey
	cipher     cipher.AEAD
	privateKey ed25519.PrivateKey
}

// NewEncrypter loads or creates a new local keystore and returns an
// encryption keyring with the keys it finds.
func NewEncrypter(srv *Server, keystorePath string) (*Encrypter, error) {

	encrypter := &Encrypter{
		srv:          srv,
		keystorePath: keystorePath,
		keyring:      make(map[string]*keyset),
		sealedKeys:   make(map[string]*structs.KeyEncryptionKeyWrapper),
		storedWraps:  make(map[string][]string),
	}

	err := encrypter.loadKeystore()
	if err != nil {
		return nil, err
	}
	return encrypter, nil
}

func (e *Encrypter) loadKeystore() error {

	if err := os.MkdirAll(e.keystorePath, 0o700); err != nil {
		return err
	}

	return filepath.Walk(e.keystorePath, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("could not read path %s from keystore: %v", path, err)
		}

		// skip over subdirectories and non-key files; they shouldn't
		// be here but there's no reason to fail startup for it if the
		// administrator has left something there
		if path != e.keystorePath && info.IsDir() {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(path, nomadKeystoreExtension) {
			return nil
		}
		id := strings.TrimSuffix(filepath.Base(path), nomadKeystoreExtension)
		if !helper.IsUUID(id) {
			return nil
		}

		kekWrapper, err := e.readKeyFile(path)
		if err != nil {
			return fmt.Errorf("could not load key file %s from keystore: %v", path, err)
		}
		if kekWrapper.Meta.KeyID != id {
			return fmt.Errorf("root key ID %s must match key file %s", kekWrapper.Meta.KeyID, path)
		}
		key, err := e.unwrapKeyFile(kekWrapper)
		if structs.IsErrSealed(err) {
			// Norca: the key stays wrapped until the server is unsealed
			e.lock.Lock()
			e.sealedKeys[id] = kekWrapper
			e.lock.Unlock()
			e.setStoredWraps(id, sealWrapTagsOfFile(kekWrapper))
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not load key file %s from keystore: %v", path, err)
		}

		// The key is already on disk: only add its cipher (Nomad wrote
		// the file again here).
		err = e.addCipher(key)
		if err != nil {
			return fmt.Errorf("could not add key file %s to keystore: %v", path, err)
		}
		e.setStoredWraps(id, sealWrapTagsOfFile(kekWrapper))
		return nil
	})
}

// Encrypt encrypts the clear data with the cipher for the current
// root key, and returns the cipher text (including the nonce), and
// the key ID used to encrypt it
func (e *Encrypter) Encrypt(cleartext []byte) ([]byte, string, error) {

	if e.isSealed() {
		return nil, "", structs.ErrSealed
	}
	keyset, err := e.activeKeySet()
	if err != nil {
		return nil, "", err
	}

	nonce, err := crypto.Bytes(keyset.cipher.NonceSize())
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate key wrapper nonce: %v", err)
	}

	keyID := keyset.rootKey.Meta.KeyID
	additional := []byte(keyID) // include the keyID in the signature inputs

	// we use the nonce as the dst buffer so that the ciphertext is
	// appended to that buffer and we always keep the nonce and
	// ciphertext together, and so that we're not tempted to reuse
	// the cleartext buffer which the caller still owns
	ciphertext := keyset.cipher.Seal(nonce, nonce, cleartext, additional)
	return ciphertext, keyID, nil
}

// Decrypt takes an encrypted buffer and then root key ID. It extracts
// the nonce, decrypts the content, and returns the cleartext data.
func (e *Encrypter) Decrypt(ciphertext []byte, keyID string) ([]byte, error) {
	if e.isSealed() {
		return nil, structs.ErrSealed
	}
	e.lock.RLock()
	defer e.lock.RUnlock()

	keyset, err := e.keysetByIDLocked(keyID)
	if err != nil {
		return nil, err
	}

	nonceSize := keyset.cipher.NonceSize()
	nonce := ciphertext[:nonceSize] // nonce was stored alongside ciphertext
	additional := []byte(keyID)     // keyID was included in the signature inputs

	return keyset.cipher.Open(nil, nonce, ciphertext[nonceSize:], additional)
}

// keyIDHeader is the JWT header for the Nomad Key ID used to sign the
// claim. This name matches the common industry practice for this
// header name.
const keyIDHeader = "kid"

// SignClaims signs the identity claim for the task and returns an encoded JWT
// (including both the claim and its signature), the key ID of the key used to
// sign it, and any error.
func (e *Encrypter) SignClaims(claim *structs.IdentityClaims) (string, string, error) {

	if e.isSealed() {
		return "", "", structs.ErrSealed
	}

	// If a key is rotated immediately following a leader election, plans that
	// are in-flight may get signed before the new leader has the key. Allow for
	// a short timeout-and-retry to avoid rejecting plans
	keyset, err := e.activeKeySet()
	if err != nil {
		ctx, cancel := context.WithTimeout(e.srv.shutdownCtx, 5*time.Second)
		defer cancel()
	WAIT:
		for {
			select {
			case <-ctx.Done():
				return "", "", err
			default:
				time.Sleep(50 * time.Millisecond)
				keyset, err = e.activeKeySet()
				if keyset != nil {
					// A plain break would only leave the select and keep
					// waiting until the timeout, then return no token
					// and a nil error
					break WAIT
				}
			}
		}
	}

	token := jwt.NewWithClaims(&jwt.SigningMethodEd25519{}, claim)
	token.Header[keyIDHeader] = keyset.rootKey.Meta.KeyID

	tokenString, err := token.SignedString(keyset.privateKey)
	if err != nil {
		return "", "", err
	}

	return tokenString, keyset.rootKey.Meta.KeyID, nil
}

// VerifyClaim accepts a previously-signed encoded claim and validates
// it before returning the claim
func (e *Encrypter) VerifyClaim(tokenString string) (*structs.IdentityClaims, error) {

	var keyNotLoaded string
	token, err := jwt.ParseWithClaims(tokenString, &structs.IdentityClaims{}, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodEd25519); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Method.Alg())
		}
		// Anyone can write the header: the signature is not verified yet.
		keyID, ok := token.Header[keyIDHeader].(string)
		if !ok {
			return nil, fmt.Errorf("missing or malformed key ID header")
		}

		e.lock.RLock()
		defer e.lock.RUnlock()
		keyset, err := e.keysetByIDLocked(keyID)
		if err != nil {
			// Norca: a sealed server verifies with the public key stored
			// next to the wrapped key
			if pub := e.sealedPublicKeyLocked(keyID); pub != nil {
				return pub, nil
			}
			keyNotLoaded = keyID
			return nil, err
		}
		return keyset.privateKey.Public(), nil
	})

	if err != nil {
		// Norca: the token may be good when its key is one of the region that
		// this server does not hold (yet).
		if keyNotLoaded != "" {
			meta, metaErr := e.srv.fsm.State().RootKeyMetaByID(nil, keyNotLoaded)
			if meta != nil || metaErr != nil {
				return nil, fmt.Errorf("failed to verify token: %v", err)
			}
		}
		return nil, fmt.Errorf("failed to verify token: %v: %w", err, structs.ErrTokenInvalid)
	}

	claims, ok := token.Claims.(*structs.IdentityClaims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("failed to verify token: %w", structs.ErrTokenInvalid)
	}
	return claims, nil
}

// AddKey stores the key in the keystore and creates a new cipher for it.
func (e *Encrypter) AddKey(rootKey *structs.RootKey) error {

	// Norca: the key can only be stored if the seal can wrap it
	if m := e.sealMgr(); m != nil {
		if _, err := m.wrapSeals(); err != nil {
			return err
		}
	}

	// note: we don't lock the keyring here but inside addCipher
	// instead, so that we're not holding the lock while performing
	// local disk writes
	if err := e.addCipher(rootKey); err != nil {
		return err
	}
	if err := e.saveKeyToStore(rootKey); err != nil {
		return err
	}
	// Norca: a key file that was sealed is replaced
	e.lock.Lock()
	delete(e.sealedKeys, rootKey.Meta.KeyID)
	e.lock.Unlock()
	return nil
}

// addCipher stores the key in the keyring and creates a new cipher for it.
func (e *Encrypter) addCipher(rootKey *structs.RootKey) error {

	if rootKey == nil || rootKey.Meta == nil {
		return fmt.Errorf("missing metadata")
	}
	var aead cipher.AEAD

	switch rootKey.Meta.Algorithm {
	case structs.EncryptionAlgorithmAES256GCM:
		block, err := aes.NewCipher(rootKey.Key)
		if err != nil {
			return fmt.Errorf("could not create cipher: %v", err)
		}
		aead, err = cipher.NewGCM(block)
		if err != nil {
			return fmt.Errorf("could not create cipher: %v", err)
		}
	default:
		return fmt.Errorf("invalid algorithm %s", rootKey.Meta.Algorithm)
	}

	privateKey := ed25519.NewKeyFromSeed(rootKey.Key)

	e.lock.Lock()
	defer e.lock.Unlock()
	e.keyring[rootKey.Meta.KeyID] = &keyset{
		rootKey:    rootKey,
		cipher:     aead,
		privateKey: privateKey,
	}
	return nil
}

// GetKey retrieves the key material by ID from the keyring
func (e *Encrypter) GetKey(keyID string) ([]byte, error) {
	if e.isSealed() {
		return nil, structs.ErrSealed
	}
	e.lock.RLock()
	defer e.lock.RUnlock()

	keyset, err := e.keysetByIDLocked(keyID)
	if err != nil {
		return nil, err
	}
	return keyset.rootKey.Key, nil
}

// keyMeta returns a copy of the metadata that this server holds of a key, also
// of one that is still sealed; nil without the key.
func (e *Encrypter) keyMeta(keyID string) *structs.RootKeyMeta {
	e.lock.RLock()
	defer e.lock.RUnlock()
	if keyset, ok := e.keyring[keyID]; ok {
		return keyset.rootKey.Meta.Copy()
	}
	if sealed, ok := e.sealedKeys[keyID]; ok {
		return sealed.Meta.Copy()
	}
	return nil
}

// activeKeySetLocked returns the keyset that belongs to the key marked as
// active in the state store (so that it's consistent with raft). The
// called must read-lock the keyring
func (e *Encrypter) activeKeySet() (*keyset, error) {
	store := e.srv.fsm.State()
	keyMeta, err := store.GetActiveRootKeyMeta(nil)
	if err != nil {
		return nil, err
	}
	if keyMeta == nil {
		return nil, fmt.Errorf("keyring has not been initialized yet")
	}
	e.lock.RLock()
	defer e.lock.RUnlock()
	return e.keysetByIDLocked(keyMeta.KeyID)
}

// errKeyNotLoaded (Norca) is wrapped by the error of a key the keyring of
// this server does not hold: one not replicated yet, one still wrapped by a
// seal (in sealedKeys), or one that is lost.
var errKeyNotLoaded = errors.New("no such key")

// keysetByIDLocked returns the keyset for the specified keyID. The
// caller must read-lock the keyring
func (e *Encrypter) keysetByIDLocked(keyID string) (*keyset, error) {
	keyset, ok := e.keyring[keyID]
	if !ok {
		return nil, fmt.Errorf("%w %q in keyring", errKeyNotLoaded, keyID)
	}
	return keyset, nil
}

// RemoveKey removes a key by ID from the keyring
func (e *Encrypter) RemoveKey(keyID string) error {
	e.lock.Lock()
	defer e.lock.Unlock()
	delete(e.keyring, keyID)
	return nil
}

// saveKeyToStore serializes a root key to the on-disk keystore. The root
// key is encrypted with a new key-encrypting key (KEK), which is wrapped by
// the seals of the region (Norca, see norca/seal): the aead seal stores it in
// the clear in Nomad's format, the other seals wrap it.
func (e *Encrypter) saveKeyToStore(rootKey *structs.RootKey) error {
	e.storeLock.Lock()
	defer e.storeLock.Unlock()
	if e.closed {
		return errKeystoreClosed
	}

	seals, err := e.keystoreSeals()
	if err != nil {
		return err
	}
	return e.saveKeyLocked(rootKey, seals)
}

// saveKeyLocked writes a key file wrapped by the given seals. The caller
// holds storeLock.
func (e *Encrypter) saveKeyLocked(rootKey *structs.RootKey, seals []seal.Seal) error {

	kekWrapper, err := e.newKeyFile(rootKey, seals)
	if err != nil {
		return err
	}

	buf, err := json.Marshal(kekWrapper)
	if err != nil {
		return err
	}

	// Norca: write a temporary file and rename it, so a rewrap never leaves
	// a partly written key behind
	path := filepath.Join(e.keystorePath, rootKey.Meta.KeyID+nomadKeystoreExtension)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	e.setStoredWraps(rootKey.Meta.KeyID, sealWrapTagsOfFile(kekWrapper))
	return nil
}

// newKeyFile returns a root key encrypted with a new key-encrypting key
// that is wrapped by the given seals: the content of a key file, also sent
// to other servers in a region with a real seal (Norca).
func (e *Encrypter) newKeyFile(rootKey *structs.RootKey, seals []seal.Seal) (*structs.KeyEncryptionKeyWrapper, error) {
	kek, err := crypto.Bytes(32)
	if err != nil {
		return nil, fmt.Errorf("failed to generate key wrapper key: %v", err)
	}
	wrapper, err := e.newKMSWrapper(rootKey.Meta.KeyID, kek)
	if err != nil {
		return nil, fmt.Errorf("failed to create encryption wrapper: %v", err)
	}
	blob, err := wrapper.Encrypt(e.shutdownCtx(), rootKey.Key)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt root key: %v", err)
	}

	kekWrapper := &structs.KeyEncryptionKeyWrapper{
		Meta:                       rootKey.Meta,
		EncryptedDataEncryptionKey: blob.Ciphertext,
		PublicKey:                  ed25519.NewKeyFromSeed(rootKey.Key).Public().(ed25519.PublicKey),
	}
	for _, s := range seals {
		if s.Type() == structs.SealTypeAEAD {
			kekWrapper.KeyEncryptionKey = kek
			continue
		}
		w, err := s.Wrap(e.shutdownCtx(), kek, keystoreAAD(rootKey.Meta.KeyID))
		if err != nil {
			return nil, fmt.Errorf("failed to wrap root key with the %s seal: %w", s.Type(), err)
		}
		kekWrapper.SealedKEKs = append(kekWrapper.SealedKEKs, w)
	}
	return kekWrapper, nil
}

// loadKeyFromStore deserializes a root key from disk. It returns an error
// wrapping structs.ErrSealed if the key is wrapped by a seal that is not
// unsealed.
func (e *Encrypter) loadKeyFromStore(path string) (*structs.RootKey, error) {
	kekWrapper, err := e.readKeyFile(path)
	if err != nil {
		return nil, err
	}
	return e.unwrapKeyFile(kekWrapper)
}

// readKeyFile reads a keystore file without unwrapping it.
func (e *Encrypter) readKeyFile(path string) (*structs.KeyEncryptionKeyWrapper, error) {

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	kekWrapper := &structs.KeyEncryptionKeyWrapper{}
	if err := json.Unmarshal(raw, kekWrapper); err != nil {
		return nil, err
	}

	if err = kekWrapper.Meta.Validate(); err != nil {
		return nil, err
	}
	return kekWrapper, nil
}

// unwrapKeyFile unwraps the root key of a keystore file: with the KEK in
// the clear (aead), or with a KEK unwrapped by a seal.
func (e *Encrypter) unwrapKeyFile(kekWrapper *structs.KeyEncryptionKeyWrapper) (*structs.RootKey, error) {
	meta := kekWrapper.Meta
	kek := kekWrapper.KeyEncryptionKey
	if len(kek) == 0 && len(kekWrapper.SealedKEKs) > 0 {
		m := e.sealMgr()
		if m == nil {
			return nil, fmt.Errorf("%w: root key %s is wrapped by a seal", structs.ErrSealed, meta.KeyID)
		}
		var err error
		kek, err = m.UnwrapKey(e.shutdownCtx(), kekWrapper.SealedKEKs, keystoreAAD(meta.KeyID))
		if err != nil {
			return nil, fmt.Errorf("unable to unwrap root key %s: %w", meta.KeyID, err)
		}
	}

	// the errors that bubble up from this library can be a bit opaque, so make
	// sure we wrap them with as much context as possible
	wrapper, err := e.newKMSWrapper(meta.KeyID, kek)
	if err != nil {
		return nil, fmt.Errorf("unable to create key wrapper cipher: %v", err)
	}
	key, err := wrapper.Decrypt(e.shutdownCtx(), &kms.BlobInfo{
		Ciphertext: kekWrapper.EncryptedDataEncryptionKey,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to decrypt wrapped root key: %v", err)
	}

	return &structs.RootKey{
		Meta: meta,
		Key:  key,
	}, nil
}

// newKMSWrapper returns a go-kms-wrapping interface the caller can use to
// encrypt the RootKey with a key encryption key (KEK). This is a bit of
// security theatre for local on-disk key material, but gives us a shim for
// external KMS providers in the future.
func (e *Encrypter) newKMSWrapper(keyID string, kek []byte) (kms.Wrapper, error) {
	wrapper := aead.NewWrapper()
	wrapper.SetConfig(context.Background(),
		aead.WithAeadType(kms.AeadTypeAesGcm),
		aead.WithHashType(kms.HashTypeSha256),
		kms.WithKeyId(keyID),
	)
	err := wrapper.SetAesGcmKeyBytes(kek)
	if err != nil {
		return nil, err
	}
	return wrapper, nil
}

type KeyringReplicator struct {
	srv       *Server
	encrypter *Encrypter
	logger    log.Logger
	stopFn    context.CancelFunc
}

func NewKeyringReplicator(srv *Server, e *Encrypter) *KeyringReplicator {
	ctx, cancel := context.WithCancel(context.Background())
	repl := &KeyringReplicator{
		srv:       srv,
		encrypter: e,
		logger:    srv.logger.Named("keyring.replicator"),
		stopFn:    cancel,
	}
	go repl.run(ctx)
	return repl
}

// stop is provided for testing
func (krr *KeyringReplicator) stop() {
	krr.stopFn()
}

const keyringReplicationRate = 5

func (krr *KeyringReplicator) run(ctx context.Context) {
	krr.logger.Debug("starting encryption key replication")
	defer krr.logger.Debug("exiting key replication")

	limiter := rate.NewLimiter(keyringReplicationRate, keyringReplicationRate)

	for {
		select {
		case <-krr.srv.shutdownCtx.Done():
			return
		case <-ctx.Done():
			return
		default:
			// Norca: a sealed server can neither store replicated keys nor
			// should it hold them; it replicates once it is unsealed
			if m := krr.encrypter.sealMgr(); m != nil && m.sealed() {
				select {
				case <-ctx.Done():
				case <-krr.srv.shutdownCtx.Done():
				case <-m.changedCh():
				case <-time.After(5 * time.Second):
				}
				continue
			}
			err := limiter.Wait(ctx)
			if err != nil {
				continue // rate limit exceeded
			}

			store := krr.srv.fsm.State()
			iter, err := store.RootKeyMetas(nil)
			if err != nil {
				krr.logger.Error("failed to fetch keyring", "error", err)
				continue
			}
			for {
				raw := iter.Next()
				if raw == nil {
					break
				}

				keyMeta := raw.(*structs.RootKeyMeta)
				if key, err := krr.encrypter.GetKey(keyMeta.KeyID); err == nil && len(key) > 0 {
					// the key material is immutable so if we've already got it
					// we can move on to the next key
					continue
				}

				err := krr.replicateKey(ctx, keyMeta)
				if err != nil {
					// don't break the loop on an error, as we want to make sure
					// we've replicated any keys we can. the rate limiter will
					// prevent this case from sending excessive RPCs
					krr.logger.Error("failed to replicate key", "key_id", keyMeta.KeyID, "error", err)
				}
			}
		}
	}

}

// replicateKey replicates a single key from peer servers that was present in
// the state store but missing from the keyring. Returns an error only if no
// peers have this key.
func (krr *KeyringReplicator) replicateKey(ctx context.Context, keyMeta *structs.RootKeyMeta) error {
	keyID := keyMeta.KeyID
	krr.logger.Debug("replicating new key", "key_id", keyID)

	getReq := &structs.KeyringGetRootKeyRequest{
		KeyID: keyID,
		QueryOptions: structs.QueryOptions{
			Region:        krr.srv.config.Region,
			MinQueryIndex: keyMeta.ModifyIndex - 1,
		},
	}
	getResp := &structs.KeyringGetRootKeyResponse{}
	err := krr.srv.RPC("Keyring.Get", getReq, getResp)
	var key *structs.RootKey
	if err == nil {
		key, err = krr.receivedKey(keyID, getResp)
	}

	if err != nil || key == nil {
		// Key replication needs to tolerate leadership flapping. If a key is
		// rotated during a leadership transition, it's possible that the new
		// leader has not yet replicated the key from the old leader before the
		// transition. Ask all the other servers if they have it.
		krr.logger.Warn("failed to fetch key from current leader, trying peers",
			"key_id", keyID, "error", err)
		getReq.AllowStale = true
		for _, peer := range krr.getAllPeers() {
			getResp = &structs.KeyringGetRootKeyResponse{}
			err = krr.srv.forwardServer(peer, "Keyring.Get", getReq, getResp)
			if err == nil {
				key, err = krr.receivedKey(keyID, getResp)
			}
			if err == nil && key != nil {
				break
			}
		}
		if key == nil {
			krr.logger.Error("failed to fetch key from any peer",
				"key_id", keyID, "error", err)
			return fmt.Errorf("failed to fetch key from any peer: %v", err)
		}
	}

	err = krr.encrypter.AddKey(key)
	if err != nil {
		return fmt.Errorf("failed to add key to keyring: %v", err)
	}

	krr.logger.Debug("added key", "key_id", keyID)
	return nil
}

// receivedKey returns the root key of a Keyring.Get response: the key
// itself (aead seal), or (Norca) the wrapped key unwrapped with this
// server's seal. It returns nil if the response has neither.
func (krr *KeyringReplicator) receivedKey(keyID string, resp *structs.KeyringGetRootKeyResponse) (*structs.RootKey, error) {
	switch {
	case resp.WrappedKey != nil:
		return krr.encrypter.unwrapTransferredKey(keyID, resp.WrappedKey)
	case resp.Key != nil && len(resp.Key.Key) > 0:
		return resp.Key, nil
	}
	return nil, nil
}

// TODO: move this method into Server?
func (krr *KeyringReplicator) getAllPeers() []*serverParts {
	krr.srv.peerLock.RLock()
	defer krr.srv.peerLock.RUnlock()
	peers := make([]*serverParts, 0, len(krr.srv.localPeers))
	for _, peer := range krr.srv.localPeers {
		peers = append(peers, peer.Copy())
	}
	return peers
}
