// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger/sign"
)

func pemOf(kind string, der []byte, err error) string {
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func publicPEM(key crypto.Signer) string {
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	return pemOf("PUBLIC KEY", der, err)
}

func pkcs8PEM(key crypto.Signer) string {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	return pemOf("PRIVATE KEY", der, err)
}

func keyFile(t *testing.T, content string) string {
	file := filepath.Join(t.TempDir(), "backup.key")
	must.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

// testKey returns the file of a new private key and its public key.
func testKey(t *testing.T) (file, public string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	return keyFile(t, pkcs8PEM(key)), publicPEM(key)
}

func TestSigningConfig_Keys(t *testing.T) {
	ci.Parallel(t)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	must.NoError(t, err)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	must.NoError(t, err)
	sec1, err := x509.MarshalECPrivateKey(ec)
	must.NoError(t, err)
	noPassword, err := sign.MarshalPrivateKey(ec, nil)
	must.NoError(t, err)
	password, err := sign.MarshalPrivateKey(ec, []byte("other"))
	must.NoError(t, err)

	for name, tc := range map[string]struct {
		key    string
		public crypto.Signer
		err    string
	}{
		"ecdsa":                 {key: pkcs8PEM(ec), public: ec},
		"ecdsa, sec 1":          {key: pemOf("EC PRIVATE KEY", sec1, nil), public: ec},
		"rsa":                   {key: pkcs8PEM(rsaKey), public: rsaKey},
		"ed25519":               {key: pkcs8PEM(edKey), public: edKey},
		"cosign, no password":   {key: string(noPassword), public: ec},
		"cosign, with password": {key: string(password), err: "the password in RIGGER_KEY_PASSWORD does not open the key"},
		"a public key":          {key: publicPEM(ec), err: "it must have a PEM encoded private key"},
		"no key":                {key: "s3cr3t", err: "it must have a PEM encoded private key"},
		"damaged":               {key: pemOf("PRIVATE KEY", []byte("s3cr3t"), nil), err: "it must have a PEM encoded private key"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, err := (&SigningConfig{KeyFile: keyFile(t, tc.key)}).load()
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				must.StrNotContains(t, err.Error(), "s3cr3t")
				return
			}
			must.NoError(t, err)
			trusted, err := ParseTrustedKeys(publicPEM(tc.public))
			must.NoError(t, err)
			must.Eq(t, trusted[0].ID, s.id)
		})
	}

	// The key itself instead of its file is not repeated.
	err = (&SigningConfig{KeyFile: pkcs8PEM(ec)}).Validate()
	must.ErrorContains(t, err, "the path of the file, not the key")
	must.StrNotContains(t, err.Error(), "BEGIN")

	must.ErrorContains(t, (&SigningConfig{KeyFile: filepath.Join(t.TempDir(), "none")}).Validate(), "key_file")
	must.ErrorContains(t, (&SigningConfig{TrustedKeys: []string{publicPEM(ec), "x"}}).Validate(), "trusted_keys[1]")
	must.ErrorContains(t, (&SigningConfig{TrustedKeys: []string{""}}).Validate(), "no PEM encoded public key")
	two, err := ParseTrustedKeys(publicPEM(ec) + "\n" + publicPEM(edKey))
	must.NoError(t, err)
	must.Len(t, 2, two)
	must.NoError(t, (*SigningConfig)(nil).Validate())
}

// A backup that has no record is read when a trusted key signed it as it is.
func TestManager_LoadRecord_Signed(t *testing.T) {
	ci.Parallel(t)
	const bucket = "bucket-primary"
	keys := []string{"", ""}
	files := []string{"", ""}
	for i := range keys {
		files[i], keys[i] = testKey(t)
	}
	setup := func(t *testing.T) (*testEnv, *Manager, *structs.BackupRecord, string) {
		env := newTestEnv(t, 1024)
		cfg := env.config("primary")
		cfg.Signing = &SigningConfig{KeyFile: files[0], TrustedKeys: []string{keys[1], keys[0]}}
		must.NoError(t, cfg.Validate())
		m := lead(t, New(cfg, env.deps))
		record, err := m.Save(SaveOptions{Labels: map[string]string{"a": "b"}})
		must.NoError(t, err)
		return env, m, record, "norca/eu/" + record.Path + "/"
	}
	trust := func(t *testing.T, env *testEnv, trusted ...string) *Manager {
		cfg := env.config("primary")
		cfg.Signing = &SigningConfig{TrustedKeys: trusted}
		return New(cfg, env.deps)
	}

	t.Run("signed", func(t *testing.T) {
		ci.Parallel(t)
		_, m, record, _ := setup(t)
		trusted, err := ParseTrustedKeys(keys[0])
		must.NoError(t, err)
		must.Eq(t, trusted[0].ID, record.SignedBy)
		loaded, err := m.LoadRecord(t.Context(), record.ID, "")
		must.NoError(t, err)
		must.Eq(t, record.SignedBy, loaded.SignedBy)
		must.Eq(t, "", originUnchecked(loaded))

		// The labels and the pin may change.
		_, err = m.Update(record.ID, func(r *structs.BackupRecord) error { r.Pinned, r.Labels = true, nil; return nil })
		must.NoError(t, err)
		loaded, err = m.LoadRecord(t.Context(), record.ID, "")
		must.NoError(t, err)
		must.True(t, loaded.Pinned)
	})

	t.Run("another key", func(t *testing.T) {
		ci.Parallel(t)
		env, _, record, _ := setup(t)
		_, err := trust(t, env, keys[1]).LoadRecord(t.Context(), record.ID, "")
		must.ErrorContains(t, err, "no trusted key signed it")
	})

	t.Run("no trusted key", func(t *testing.T) {
		ci.Parallel(t)
		env, _, record, _ := setup(t)
		loaded, err := New(env.config("primary"), env.deps).LoadRecord(t.Context(), record.ID, "")
		must.NoError(t, err)
		must.Eq(t, "", loaded.SignedBy)
		must.StrContains(t, originUnchecked(loaded), "was not checked")
		must.Eq(t, "", originUnchecked(env.record(t, record.ID))) // it has a record
	})

	t.Run("not signed", func(t *testing.T) {
		ci.Parallel(t)
		env, m, record, folder := setup(t)
		dest, err := m.Destination("primary")
		must.NoError(t, err)
		must.NotNil(t, env.s3.Object(bucket, folder+SignatureKey))
		must.NoError(t, dest.DeletePrefix(t.Context(), record.Path+"/"+SignatureKey))
		_, err = m.LoadRecord(t.Context(), record.ID, "")
		must.ErrorContains(t, err, "it is not signed")
	})

	t.Run("the signature of another backup", func(t *testing.T) {
		ci.Parallel(t)
		env, m, record, folder := setup(t)
		time.Sleep(time.Second) // the time in the ID
		second, err := m.Save(SaveOptions{})
		must.NoError(t, err)
		env.s3.PutObject(bucket, folder+SignatureKey, env.s3.Object(bucket, "norca/eu/"+second.Path+"/"+SignatureKey))
		_, err = m.LoadRecord(t.Context(), record.ID, "")
		must.ErrorContains(t, err, "changed after it was signed")
	})

	for name, change := range map[string]func(*Manifest){
		"region":   func(m *Manifest) { m.Region = "us" },
		"version":  func(m *Manifest) { m.NorcaVersion = "0.1.0" },
		"index":    func(m *Manifest) { m.RaftIndex++ },
		"time":     func(m *Manifest) { m.StartedAt = m.StartedAt.Add(time.Second) },
		"checksum": func(m *Manifest) { m.Objects[structs.BackupObjectState].SHA256 = "00" },
		"size":     func(m *Manifest) { m.Objects[structs.BackupObjectState].Size++ },
		"no keyring": func(m *Manifest) {
			delete(m.Objects, structs.BackupObjectKeyring)
		},
	} {
		t.Run("changed "+name, func(t *testing.T) {
			ci.Parallel(t)
			env, m, record, folder := setup(t)
			var manifest Manifest
			must.NoError(t, json.Unmarshal(env.s3.Object(bucket, folder+ManifestKey), &manifest))
			change(&manifest)
			buf, err := json.Marshal(&manifest)
			must.NoError(t, err)
			env.s3.PutObject(bucket, folder+ManifestKey, buf)
			_, err = m.LoadRecord(t.Context(), record.ID, "")
			must.ErrorContains(t, err, "changed after it was signed")
		})
	}

	t.Run("signed for something else", func(t *testing.T) {
		ci.Parallel(t)
		env, m, record, folder := setup(t)
		signer, err := readSigner(files[0])
		must.NoError(t, err)
		payload := []byte(`{"type":"other","manifest":{}}`)
		signature, err := signer.sign(payload)
		must.NoError(t, err)
		buf, err := json.Marshal(&manifestSignature{KeyID: signer.id, Payload: payload, Signature: signature})
		must.NoError(t, err)
		env.s3.PutObject(bucket, folder+SignatureKey, buf)
		_, err = m.LoadRecord(t.Context(), record.ID, "")
		must.ErrorContains(t, err, "not one of a backup")
	})
}

// Without its key a server takes no backup at all, not one without a signature.
func TestManager_SigningKeyIsGone(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 1024)
	file, _ := testKey(t)
	cfg := env.config("primary")
	cfg.Signing = &SigningConfig{KeyFile: file}
	must.NoError(t, os.Remove(file))
	must.ErrorContains(t, cfg.Validate(), "signing: key_file")
	m := lead(t, New(cfg, env.deps))
	_, err := m.Save(SaveOptions{})
	must.ErrorContains(t, err, "signing: key_file")
	must.SliceEmpty(t, env.s3.Keys("bucket-primary"))
}

// An observer with another key does not take a backup for the leader.
func TestManager_TakeDelegated_OtherSigningKey(t *testing.T) {
	ci.Parallel(t)
	env := newTestEnv(t, 16)
	manager := func(file string) *Manager {
		cfg := env.config("primary")
		if file != "" {
			cfg.Signing = &SigningConfig{KeyFile: file}
		}
		return observerManager(env, cfg)
	}
	first, _ := testKey(t)
	second, _ := testKey(t)
	leader, observer := manager(first), manager(first)
	request := func() *DelegateRequest {
		return &DelegateRequest{ID: NewID(time.Now(), 1), Trigger: structs.BackupTriggerManual, Fingerprint: leader.fingerprint(leader.Config())}
	}
	record, err := observer.TakeDelegated(t.Context(), request())
	must.NoError(t, err)
	must.NotEq(t, "", record.SignedBy)
	for _, file := range []string{"", second} {
		_, err = manager(file).TakeDelegated(t.Context(), request())
		must.ErrorIs(t, err, ErrDelegateRefused)
	}
}

func TestScheduleStatus_SigningKeyMissing(t *testing.T) {
	ci.Parallel(t)
	now := time.Now()
	cfg := DefaultConfig()
	records := hourlyRecords(now.Add(-5*time.Hour), 4)
	must.False(t, cfg.ScheduleStatus(records, "eu", now).SigningKeyMissing)

	records[1].SignedBy = "sha256:a"
	status := cfg.ScheduleStatus(records, "eu", now)
	must.True(t, status.SigningKeyMissing)
	must.Eq(t, records[1].ID, status.LastSignedID)

	must.False(t, cfg.ScheduleStatus(records, "eu", now.AddDate(0, 2, 0)).SigningKeyMissing)
	cfg.Signing = &SigningConfig{KeyFile: "a"}
	must.False(t, cfg.ScheduleStatus(records, "eu", now).SigningKeyMissing)
}
