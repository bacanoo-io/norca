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
	return "Create the link root and sign the link CA of a region"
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

  Sign the intermediate of a region for its CSR (no cluster needed):

      $ norca mtls link-ca sign -root-cert ./link-ca/link-root.pem \
          -root-key ./link-ca/link-root.key -region us-east csr.pem > intermediate.pem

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
