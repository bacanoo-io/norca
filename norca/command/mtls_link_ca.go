// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"
	"github.com/mitchellh/cli"
	"github.com/posener/complete"
)

// File names of the link root that "norca mtls link-ca create-root" writes.
const (
	linkRootCertFile = "link-root.pem"
	linkRootKeyFile  = "link-root.key"
)

// MTLSLinkCACommand groups the commands of the link CA, the CA of region
// links.
type MTLSLinkCACommand struct {
	Meta
}

func (c *MTLSLinkCACommand) Name() string { return "mtls link-ca" }

func (c *MTLSLinkCACommand) Run(_ []string) int { return cli.RunResultHelp }

func (c *MTLSLinkCACommand) Synopsis() string {
	return "Manage the link CA of region links"
}

func (c *MTLSLinkCACommand) Help() string {
	helpText := `
Usage: norca mtls link-ca <subcommand> [options]

  This command groups subcommands for the link CA, the certificate authority
  of region links. One link root, kept outside the clusters, signs the link
  intermediate of every region. The intermediate of a region may only sign
  SPIFFE IDs under the link trust domain of the region: the lowered region
  name followed by ".link", for example "us-east.link". The region name must
  be one DNS label of letters, digits and "-" to use region links.

  Create the link root (no cluster needed):

      $ norca mtls link-ca create-root -out ./link-ca

  Request the intermediate of the region: the servers generate its key,
  which never leaves the region, and print its CSR:

      $ norca mtls link-ca request > csr.pem

  Sign the intermediate of a region for its CSR (no cluster needed):

      $ norca mtls link-ca sign -root-cert ./link-ca/link-root.pem \
          -root-key ./link-ca/link-root.key -region us-east csr.pem > intermediate.pem

  Install the intermediate in the region:

      $ norca mtls link-ca install intermediate.pem ./link-ca/link-root.pem

  Show the link CA of the region:

      $ norca mtls link-ca status

  Rotate the link root in two steps: trust the next root in every linked
  region, then, once every region trusts it, install the intermediates the
  next root signed. The previous root stays trusted until it is removed:

      $ norca mtls link-ca trust ./link-ca/next-root.pem
      $ norca mtls link-ca install intermediate.pem ./link-ca/next-root.pem
      $ norca mtls link-ca trust -remove-previous

  Please see the individual subcommand help for detailed usage information.
`
	return strings.TrimSpace(helpText)
}

// MTLSLinkCACreateRootCommand creates the link root.
type MTLSLinkCACreateRootCommand struct {
	Meta
}

func (c *MTLSLinkCACreateRootCommand) Name() string { return "mtls link-ca create-root" }

func (c *MTLSLinkCACreateRootCommand) Synopsis() string {
	return "Create the link root of region links"
}

func (c *MTLSLinkCACreateRootCommand) Help() string {
	helpText := `
Usage: norca mtls link-ca create-root -out <dir>

  Creates a new link root: an ECDSA P-256 key and a self-signed CA certificate
  valid for 10 years. It writes the certificate to <dir>/` + linkRootCertFile + ` and the
  key to <dir>/` + linkRootKeyFile + ` (readable by the owner only), and prints the
  SHA-256 fingerprint of the certificate. It never replaces existing files.

  The command needs no cluster. Keep the key outside the clusters: whoever
  holds it can sign the link CA of any region. Clusters set up by the
  deployer don't need this command, the deployer creates the root.

Create-root Options:

  -out=<dir>
    The directory to write the root to. It is created if it does not exist.
    Required.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSLinkCACreateRootCommand) AutocompleteFlags() complete.Flags {
	return complete.Flags{"-out": complete.PredictDirs("*")}
}

func (c *MTLSLinkCACreateRootCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSLinkCACreateRootCommand) Run(args []string) int {
	var outDir string
	flags := c.Meta.FlagSet(c.Name(), FlagSetNone)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&outDir, "out", "", "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	if outDir == "" {
		c.Ui.Error("Please provide the -out flag: the directory to write the root to")
		c.Ui.Error(commandErrorText(c))
		return 1
	}

	certPath := filepath.Join(outDir, linkRootCertFile)
	keyPath := filepath.Join(outDir, linkRootKeyFile)
	for _, path := range []string{certPath, keyPath} {
		if _, err := os.Lstat(path); err == nil {
			c.Ui.Error(fmt.Sprintf("Refusing to replace the link root: %s already exists", path))
			return 1
		} else if !errors.Is(err, fs.ErrNotExist) {
			c.Ui.Error(fmt.Sprintf("Error checking %s: %s", path, err))
			return 1
		}
	}

	certPEM, keyPEM, err := linkca.CreateRoot(time.Now())
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error creating the link root: %s", err))
		return 1
	}
	fingerprint, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error creating the link root: %s", err))
		return 1
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		c.Ui.Error(fmt.Sprintf("Error creating %s: %s", outDir, err))
		return 1
	}
	// Neither file is replaced: O_EXCL refuses a file created since the
	// check above. If the certificate can't be written, the key this run
	// wrote goes too, so a new run starts clean.
	if err := writeNewFile(keyPath, keyPEM, 0o600); err != nil {
		c.Ui.Error(fmt.Sprintf("Error writing the root key: %s", err))
		return 1
	}
	if err := writeNewFile(certPath, certPEM, 0o644); err != nil {
		_ = os.Remove(keyPath)
		c.Ui.Error(fmt.Sprintf("Error writing the root certificate: %s", err))
		return 1
	}
	// The entries of the two files are durable only once the directory is.
	if err := syncDir(outDir); err != nil {
		_ = os.Remove(certPath)
		_ = os.Remove(keyPath)
		c.Ui.Error(fmt.Sprintf("Error syncing %s: %s", outDir, err))
		return 1
	}
	c.Ui.Output("==> Link root certificate saved to: " + certPath)
	c.Ui.Output("==> Link root key saved to: " + keyPath)
	c.Ui.Output("==> Link root fingerprint (SHA-256): " + fingerprint)
	return 0
}

// writeNewFile writes data to a file that must not exist yet, with the given
// permissions, and syncs it to disk. A file it could not finish is removed.
func writeNewFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// syncDir syncs a directory, so the files created in it survive a crash.
// Go can't sync a directory on Windows (the handle it opens is read-only):
// there the error is ignored.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		if runtime.GOOS == "windows" {
			return nil
		}
		return err
	}
	err = d.Sync()
	if closeErr := d.Close(); err == nil {
		err = closeErr
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	return err
}

// MTLSLinkCASignCommand signs the link intermediate of a region.
type MTLSLinkCASignCommand struct {
	Meta
}

func (c *MTLSLinkCASignCommand) Name() string { return "mtls link-ca sign" }

func (c *MTLSLinkCASignCommand) Synopsis() string {
	return "Sign the link CA of a region with the link root"
}

func (c *MTLSLinkCASignCommand) Help() string {
	helpText := `
Usage: norca mtls link-ca sign -root-cert <file> -root-key <file> -region <region> <csr-file>

  Signs the link intermediate of a region for the CSR of the region's servers
  with the link root, and prints it in PEM. The intermediate is valid for 2
  years, or until the root expires if that is sooner. Its name constraint
  permits only SPIFFE IDs under the link trust domain of the region given
  with -region; the names of the CSR are ignored.

  The command needs no cluster. The region name must be one DNS label of
  letters, digits and "-".

Sign Options:

  -root-cert=<file>
    The certificate of the link root, in PEM. Required.

  -root-key=<file>
    The key of the link root, in PEM. Required.

  -region=<region>
    The region the intermediate is for. Required.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSLinkCASignCommand) AutocompleteFlags() complete.Flags {
	return complete.Flags{
		"-root-cert": complete.PredictFiles("*"),
		"-root-key":  complete.PredictFiles("*"),
		"-region":    complete.PredictAnything,
	}
}

func (c *MTLSLinkCASignCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictFiles("*")
}

func (c *MTLSLinkCASignCommand) Run(args []string) int {
	var rootCertPath, rootKeyPath, region string
	flags := c.Meta.FlagSet(c.Name(), FlagSetNone)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&rootCertPath, "root-cert", "", "")
	flags.StringVar(&rootKeyPath, "root-key", "", "")
	flags.StringVar(&region, "region", "", "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 1 {
		c.Ui.Error("This command takes one argument: <csr-file>")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	for _, required := range []struct{ flag, value string }{
		{"-root-cert", rootCertPath},
		{"-root-key", rootKeyPath},
		{"-region", region},
	} {
		if required.value == "" {
			c.Ui.Error(fmt.Sprintf("Please provide the %s flag", required.flag))
			c.Ui.Error(commandErrorText(c))
			return 1
		}
	}
	// The region first: a region that can't use links needs no files.
	if _, err := linkca.TrustDomain(region); err != nil {
		c.Ui.Error(fmt.Sprintf("Error signing the link intermediate: %s", err))
		return 1
	}

	csrPEM, err := os.ReadFile(flags.Arg(0))
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error reading the CSR: %s", err))
		return 1
	}
	rootCertPEM, err := os.ReadFile(rootCertPath)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error reading the root certificate: %s", err))
		return 1
	}
	rootKeyPEM, err := os.ReadFile(rootKeyPath)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error reading the root key: %s", err))
		return 1
	}
	certPEM, err := linkca.SignIntermediate(csrPEM, rootCertPEM, rootKeyPEM, region, time.Now())
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error signing the link intermediate: %s", err))
		return 1
	}
	c.Ui.Output(strings.TrimSuffix(string(certPEM), "\n"))
	return 0
}

// MTLSLinkCARequestCommand requests the link intermediate of the region.
type MTLSLinkCARequestCommand struct {
	Meta
}

func (c *MTLSLinkCARequestCommand) Name() string { return "mtls link-ca request" }

func (c *MTLSLinkCARequestCommand) Synopsis() string {
	return "Request the link CA of the region and print its CSR"
}

func (c *MTLSLinkCARequestCommand) Help() string {
	helpText := `
Usage: norca mtls link-ca request [options]

  Has the servers of the region generate a new key pair for the link CA of
  the region and prints its certificate signing request in PEM, for the link
  root to sign ("norca mtls link-ca sign"). The key never leaves the region:
  it is stored encrypted in the state of the servers.

  A new request replaces a pending one. An installed intermediate keeps
  signing until the intermediate of the new request is installed, so a
  renewal never leaves the region without a link CA.

  An installed intermediate that can never sign again is dropped by the
  request: one of another region, or one whose key the keyring can't
  decrypt because its root key is gone from the keyring. The region then
  issues no link certificate until the intermediate of the new request is
  installed; the certificates already issued stay valid until they expire,
  and the tasks get new ones from the new intermediate when they renew
  them. The link root stays the same: sign the new request with the link
  root of the region.

  The region name must be one DNS label of letters, digits and "-" to use
  region links.

  If ACLs are enabled, this command requires a token with operator write.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Request Options:

  -force
    Also drop an installed intermediate whose key the leader can't decrypt
    while the keyring still lists the root key that encrypted it. This is the
    recovery after a restore that kept the root key in the keyring list but
    lost the key on every server: without -force such a request fails with
    "not loaded on this server yet", because the key may only not have
    reached the leader yet. Use it only when the root key is lost on every
    server. An intermediate whose key decrypts is kept either way.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSLinkCARequestCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-force": complete.PredictNothing,
		})
}

func (c *MTLSLinkCARequestCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSLinkCARequestCommand) Run(args []string) int {
	var force bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&force, "force", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	resp, err := client.MTLS().LinkCARequestOpts(&api.LinkCARequestOptions{Force: force}, nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error requesting the link CA: %s", err))
		return 1
	}
	if resp.DroppedIntermediate {
		// On stderr: the CSR on stdout is often written to a file.
		c.Ui.Warn("The installed link CA intermediate could never sign again and was dropped: the region " +
			"issues no link certificate until the intermediate of this request is installed. Sign it with " +
			"the link root of the region and install it (norca mtls link-ca install).")
	}
	c.Ui.Output(strings.TrimSuffix(resp.CSR, "\n"))
	return 0
}

// MTLSLinkCAInstallCommand installs the link intermediate of the region.
type MTLSLinkCAInstallCommand struct {
	Meta
}

func (c *MTLSLinkCAInstallCommand) Name() string { return "mtls link-ca install" }

func (c *MTLSLinkCAInstallCommand) Synopsis() string {
	return "Install the link CA of the region"
}

func (c *MTLSLinkCAInstallCommand) Help() string {
	helpText := `
Usage: norca mtls link-ca install [options] <intermediate-file> <root-file>

  Installs the link intermediate of the region, signed by the link root for
  the CSR of the pending request ("norca mtls link-ca request"). Both files
  hold one certificate in PEM. The servers check that the intermediate
  carries the key of the pending request, chains to the root and carries the
  name constraint of the region, and refuse it otherwise, naming the check.

  The installed intermediate replaces the previous one. Installing the
  installed intermediate again changes nothing.

  The root must be the link root of the region, or the next root the region
  trusts ("norca mtls link-ca trust"): an intermediate of the next root
  switches the region to it, and the old root stays trusted as the previous
  root, for the peers that have not switched yet. The first install of a
  region takes any link root.

  If ACLs are enabled, this command requires a token with operator write.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Install Options:

  -replace-root
    Install an intermediate of any link root and make that root the only one
    the region trusts: the old root, and a next or previous root, leave the
    link bundle at once. This is the one-step rotation of a compromised link
    root. The links with every region that still uses the old root fail
    until that region is moved to the new root too.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSLinkCAInstallCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{"-replace-root": complete.PredictNothing})
}

func (c *MTLSLinkCAInstallCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictFiles("*")
}

func (c *MTLSLinkCAInstallCommand) Run(args []string) int {
	var replaceRoot bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&replaceRoot, "replace-root", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 2 {
		c.Ui.Error("This command takes two arguments: <intermediate-file> <root-file>")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	certPEM, err := os.ReadFile(flags.Arg(0))
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error reading the intermediate: %s", err))
		return 1
	}
	rootPEM, err := os.ReadFile(flags.Arg(1))
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error reading the root certificate: %s", err))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	opts := &api.LinkCAInstallOptions{ReplaceRoot: replaceRoot}
	if err := client.MTLS().LinkCAInstallOpts(string(certPEM), string(rootPEM), opts, nil); err != nil {
		c.Ui.Error(fmt.Sprintf("Error installing the link CA: %s", err))
		return 1
	}
	c.Ui.Output("Installed the link CA intermediate of the region")
	if replaceRoot {
		c.Ui.Warn("The link root of the region was replaced: its links with every region that still uses the old root " +
			"fail until that region is moved to the new root")
	}
	return 0
}

// MTLSLinkCATrustCommand changes the link roots the region trusts besides
// its root.
type MTLSLinkCATrustCommand struct {
	Meta
}

func (c *MTLSLinkCATrustCommand) Name() string { return "mtls link-ca trust" }

func (c *MTLSLinkCATrustCommand) Synopsis() string {
	return "Trust the next link root, or remove the next or the previous one"
}

func (c *MTLSLinkCATrustCommand) Help() string {
	helpText := `
Usage: norca mtls link-ca trust [options] [<next-root-file>]

  Changes the link roots the region trusts besides its link root, the steps
  of a link root rotation without an interruption:

  1. With a file, the region trusts the link root in it as its next root: it
     enters the link bundle of the region (link-bundle.pem of every task
     with a link certificate) at once and signs nothing yet. Do this in
     every linked region.
  2. Once every linked region trusts the next root, install in each region an
     intermediate the next root signed ("norca mtls link-ca install"): the
     region switches to it, and its old root stays trusted as the previous
     root, so the peers that have not switched yet keep their links.
  3. Once every region switched and the link certificates of the old root
     can have expired (a link certificate lasts at most 24 hours), remove
     the previous root with -remove-previous.

  A next root replaces an earlier one. The file holds one self-signed PEM CA
  certificate; the region must have a link root already.

  If ACLs are enabled, this command requires a token with operator write.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Trust Options:

  -remove-next
    Remove the next root: the rotation is given up before the switch.

  -remove-previous
    Remove the previous root after the switch.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSLinkCATrustCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{"-remove-next": complete.PredictNothing, "-remove-previous": complete.PredictNothing})
}

func (c *MTLSLinkCATrustCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictFiles("*")
}

func (c *MTLSLinkCATrustCommand) Run(args []string) int {
	var req api.LinkCATrustRequest
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&req.RemoveNext, "remove-next", false, "")
	flags.BoolVar(&req.RemovePrevious, "remove-previous", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	given := len(flags.Args())
	if req.RemoveNext {
		given++
	}
	if req.RemovePrevious {
		given++
	}
	if len(flags.Args()) > 1 || given != 1 {
		c.Ui.Error("This command takes the file of the next root, or -remove-next, or -remove-previous: exactly one of them")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	what := "Removed the next link root of the region"
	if req.RemovePrevious {
		what = "Removed the previous link root of the region"
	}
	if len(flags.Args()) == 1 {
		rootPEM, err := os.ReadFile(flags.Arg(0))
		if err != nil {
			c.Ui.Error(fmt.Sprintf("Error reading the next root: %s", err))
			return 1
		}
		req.NextRootPEM = string(rootPEM)
		what = "The region trusts the next link root"
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	if err := client.MTLS().LinkCATrust(&req, nil); err != nil {
		c.Ui.Error(fmt.Sprintf("Error changing the link roots the region trusts: %s", err))
		return 1
	}
	c.Ui.Output(what)
	return 0
}

// MTLSLinkCAStatusCommand shows the link CA of the region.
type MTLSLinkCAStatusCommand struct {
	Meta
}

func (c *MTLSLinkCAStatusCommand) Name() string { return "mtls link-ca status" }

func (c *MTLSLinkCAStatusCommand) Synopsis() string {
	return "Show the link CA of the region"
}

func (c *MTLSLinkCAStatusCommand) Help() string {
	helpText := `
Usage: norca mtls link-ca status [options]

  Shows the link CA of the region: its link trust domain, whether an
  intermediate is installed, when its validity starts and ends, the SHA-256
  fingerprint of the link root it chains to, the fingerprints of the next and
  the previous link root during a link root rotation, and whether a request
  waits for its intermediate. Renew the intermediate once less than a third
  of its validity is left.

  If ACLs are enabled, this command requires a token with operator read.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Status Options:

  -json
    Output the status in JSON format.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSLinkCAStatusCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{"-json": complete.PredictNothing})
}

func (c *MTLSLinkCAStatusCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSLinkCAStatusCommand) Run(args []string) int {
	var jsonOutput bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&jsonOutput, "json", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	status, err := client.MTLS().LinkCAStatus(nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error querying the link CA: %s", err))
		return 1
	}
	if jsonOutput {
		out, err := Format(true, "", status)
		if err != nil {
			c.Ui.Error(err.Error())
			return 1
		}
		c.Ui.Output(out)
		return 0
	}

	trustDomain := status.TrustDomain
	if trustDomain == "" {
		trustDomain = "<none: the region name must be one DNS label of letters, digits and \"-\" to use region links>"
	}
	rows := []string{
		fmt.Sprintf("Trust Domain|%s", trustDomain),
		fmt.Sprintf("Installed|%t", status.Installed),
	}
	if status.Installed {
		rows = append(rows,
			fmt.Sprintf("Not Before|%s", formatTime(status.NotBefore)),
			fmt.Sprintf("Not After|%s", formatTime(status.NotAfter)))
	}
	if status.RootFingerprint != "" {
		rows = append(rows, fmt.Sprintf("Root Fingerprint|%s", status.RootFingerprint))
	}
	if status.NextRootFingerprint != "" {
		rows = append(rows, fmt.Sprintf("Next Root Fingerprint|%s", status.NextRootFingerprint))
	}
	if status.PreviousRootFingerprint != "" {
		rows = append(rows, fmt.Sprintf("Previous Root Fingerprint|%s", status.PreviousRootFingerprint))
	}
	rows = append(rows, fmt.Sprintf("Pending Request|%t", status.Pending))
	c.Ui.Output(formatKV(rows))
	return 0
}
