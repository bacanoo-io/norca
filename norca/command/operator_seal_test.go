// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

func TestOperatorSeal_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &OperatorSealStatusCommand{}
	var _ cli.Command = &OperatorUnsealCommand{}
	var _ cli.Command = &OperatorKeyringRewrapCommand{}
}

func TestOperatorSeal_RewrapStatusUnseal(t *testing.T) {
	ci.Parallel(t)
	srv, _, addr := testServer(t, false, nil)
	defer srv.Shutdown()

	// seal-status of a dev agent: implicit aead
	ui := cli.NewMockUi()
	code := (&OperatorSealStatusCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + addr})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "aead (implicit")

	// rewrap prints the shares once
	ui = cli.NewMockUi()
	code = (&OperatorKeyringRewrapCommand{Meta: Meta{Ui: ui}}).Run([]string{
		"-address=" + addr, "-to=shares", "-shares=3", "-threshold=2"})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	shares := regexp.MustCompile(`Unseal share \d: (\S+)`).FindAllStringSubmatch(ui.OutputWriter.String(), -1)
	must.Len(t, 3, shares)
	must.StrContains(t, ui.ErrorWriter.String(), "shown only this once")
	must.StrContains(t, ui.OutputWriter.String(), "started")

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		ui = cli.NewMockUi()
		code := (&OperatorSealStatusCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + addr})
		return code == 0 && strings.Contains(ui.OutputWriter.String(), "shares (2 of 3") &&
			!strings.Contains(ui.OutputWriter.String(), "Rewrap ")
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))

	// the share is never accepted as an argument
	ui = cli.NewMockUi()
	code = (&OperatorUnsealCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + addr, shares[0][1]})
	must.One(t, code)

	// from standard input
	ui = cli.NewMockUi()
	cmd := &OperatorUnsealCommand{Meta: Meta{Ui: ui}, testStdin: strings.NewReader(shares[0][1] + "\n")}
	code = cmd.Run([]string{"-address=" + addr})
	must.Zero(t, code, must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "is unsealed")

	// -recover: an old share for a restored secret store, never as an
	// argument; this store needs no recovery
	ui = cli.NewMockUi()
	code = (&OperatorUnsealCommand{Meta: Meta{Ui: ui}}).Run([]string{"-address=" + addr, "-recover", shares[1][1]})
	must.One(t, code)
	ui = cli.NewMockUi()
	cmd = &OperatorUnsealCommand{Meta: Meta{Ui: ui}, testStdin: strings.NewReader(shares[1][1] + "\n")}
	code = cmd.Run([]string{"-address=" + addr, "-recover"})
	out := ui.OutputWriter.String() + ui.ErrorWriter.String()
	must.True(t, strings.Contains(out, "is recovered") || strings.Contains(out, "nothing to recover"), must.Sprint(out))
}

// Nobody can say whether more old shares are needed or one of them is wrong, so the
// command says what to do then.
func TestOperatorUnsealCommand_RecoverSharesDoNotFit(t *testing.T) {
	ci.Parallel(t)
	progress := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		progress++
		_ = json.NewEncoder(w).Encode(api.SealRecoverResponse{Progress: progress})
	}))
	t.Cleanup(srv.Close)
	for _, hint := range []bool{false, true} {
		ui := cli.NewMockUi()
		cmd := &OperatorUnsealCommand{Meta: Meta{Ui: ui}, testStdin: strings.NewReader("share\n")}
		must.Zero(t, cmd.Run([]string{"-address=" + srv.URL, "-recover"}))
		must.StrContains(t, ui.OutputWriter.String(), "enter the next one")
		must.Eq(t, hint, strings.Contains(ui.OutputWriter.String(), "-recover -reset"))
	}
}

// fakeRewrapAPI answers a rewrap with three shares, and the confirmations with the status codes in
// turn, the last one again and again. It returns the number of confirmations.
func fakeRewrapAPI(t *testing.T, codes ...int) (addr string, confirmed func() int) {
	t.Helper()
	var lock sync.Mutex
	var ids []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/keyring/rewrap", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.KeyringRewrapResponse{RewrapID: "rw1", Shares: []string{"s1", "s2", "s3"}})
	})
	mux.HandleFunc("/v1/operator/keyring/rewrap/confirm", func(w http.ResponseWriter, r *http.Request) {
		var body api.KeyringRewrapConfirmRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		lock.Lock()
		defer lock.Unlock()
		code := codes[min(len(ids), len(codes)-1)]
		ids = append(ids, body.RewrapID)
		if code != http.StatusOK {
			http.Error(w, "the reason", code)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, func() int {
		lock.Lock()
		defer lock.Unlock()
		for _, id := range ids {
			must.Eq(t, "rw1", id)
		}
		return len(ids)
	}
}

// A rewrap has started only when its confirmation has arrived. One whose result is not known is
// sent again, one that is refused is not.
func TestOperatorKeyringRewrap_Confirm(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name     string
		codes    []int
		exit     int
		attempts int
	}{
		{"confirmed", []int{200}, 0, 1},
		{"leader lost", []int{500, 503, 200}, 0, 3},
		{"no leader", []int{500}, 1, rewrapConfirmAttempts},
		{"refused", []int{409}, 1, 1},
		{"token without the right", []int{403}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			addr, confirmed := fakeRewrapAPI(t, tc.codes...)
			ui := cli.NewMockUi()
			cmd := &OperatorKeyringRewrapCommand{Meta: Meta{Ui: ui}, testConfirmWait: time.Millisecond}
			must.Eq(t, tc.exit, cmd.Run([]string{"-address=" + addr, "-to=shares"}))
			must.Eq(t, tc.attempts, confirmed())
			out, errs := ui.OutputWriter.String(), ui.ErrorWriter.String()
			must.StrContains(t, out, "Unseal share 3: s3")
			must.Eq(t, tc.exit == 0, strings.Contains(out, "started"))
			must.Eq(t, tc.exit != 0, strings.Contains(errs, "not in force yet"))
			must.Eq(t, tc.exit != 0, strings.Contains(errs, "Run this command again"))
		})
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// Shares that could not be written did not arrive.
func TestOperatorKeyringRewrap_OutputLost(t *testing.T) {
	ci.Parallel(t)
	addr, confirmed := fakeRewrapAPI(t, 200)
	errs := new(strings.Builder)
	stdout := &errWriter{w: fullDisk{}}
	cmd := &OperatorKeyringRewrapCommand{Meta: Meta{Ui: &cli.BasicUi{Writer: stdout, ErrorWriter: errs}, stdout: stdout}}
	must.One(t, cmd.Run([]string{"-address=" + addr, "-to=shares"}))
	must.Zero(t, confirmed())
	must.StrContains(t, errs.String(), "no space left on device")
	must.StrContains(t, errs.String(), "not in force yet")

	// The commands get this writer from SetupUi.
	var meta Meta
	meta.SetupUi(nil)
	must.NotNil(t, meta.stdout)
}

func TestFormatSealStatus_Unconfirmed(t *testing.T) {
	ci.Parallel(t)
	status := &api.SealStatusResponse{Config: &api.SealConfig{Rewrap: &api.SealRewrap{
		ID: "rw1", To: []*api.SealInfo{{Type: api.SealTypeShares}}, Unconfirmed: true,
	}}}
	out := formatSealStatus(status)
	must.StrContains(t, out, "for its confirmation since")
	must.StrNotContains(t, out, "Servers done")
	status.Config.Rewrap.Unconfirmed = false
	out = formatSealStatus(status)
	must.StrNotContains(t, out, "for its confirmation since")
	must.StrContains(t, out, "Servers done")
}
