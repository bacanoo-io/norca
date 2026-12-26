// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestSecretMeta_ValidateRotate(t *testing.T) {
	ci.Parallel(t)

	ok := &SecretMeta{RotateEvery: time.Hour, Rotate: &SecretRotate{Job: "rotate-db"}}
	must.NoError(t, ok.Validate())

	// A rotation job without an interval would never be dispatched.
	err := (&SecretMeta{Rotate: &SecretRotate{Job: "rotate-db"}}).Validate()
	must.ErrorContains(t, err, "requires rotate_every")

	for _, job := range []string{"", "with space", "a/b", "nul\000", strings.Repeat("j", 129)} {
		err := (&SecretMeta{RotateEvery: time.Hour, Rotate: &SecretRotate{Job: job}}).Validate()
		must.Error(t, err, must.Sprintf("job %q", job))
	}

	// The copy is deep.
	cp := ok.Copy()
	cp.Rotate.Job = "other"
	must.Eq(t, "rotate-db", ok.Rotate.Job)
	must.Eq(t, "rotate-db", (&Secret{SecretMeta: *ok}).Stub().Rotate.Job)
}

// The value is stored as JSON, which has no place for bytes that are not
// UTF-8: they would be replaced without an error.
func TestSecretItems_Validate_Text(t *testing.T) {
	ci.Parallel(t)

	for name, value := range map[string]string{
		"ascii":                 "pa$$word",
		"unicode":               "p\u00e4ss \u4e16\u754c \U0001f511",
		"control characters":    "a\x00b\r\n\t\x7f",
		"replacement character": "a\ufffdb",
		"empty":                 "",
	} {
		must.NoError(t, SecretItems{"k": value}.Validate(), must.Sprint(name))
	}

	for name, value := range map[string]string{
		"der":           "0\x82\xff\xfe\x00key",
		"latin 1":       "p\xe4ss",
		"cut character": "a\xe4\xb8",
		"surrogate":     "\xed\xa0\x80",
	} {
		err := SecretItems{"ok": "v", "keytab": value}.Validate()
		must.ErrorContains(t, err, `item "keytab"`, must.Sprint(name))
		must.ErrorContains(t, err, "base64", must.Sprint(name))
		must.StrNotContains(t, err.Error(), value)
	}

	must.ErrorContains(t, SecretItems{"k\xff": "v"}.Validate(), `invalid item key "k\xff"`)
}
