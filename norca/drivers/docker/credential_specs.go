// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// The forms of a credential spec that name one that the operator has put on the node: a file
// below a directory of Docker, or a value of a registry key. In a third form, raw://, the
// job brings the spec itself.
const (
	credentialSpecFile     = "file://"
	credentialSpecRegistry = "registry://"
)

// windowsDevice matches the names of devices. Some versions of Windows take them with an
// extension as well.
var windowsDevice = regexp.MustCompile(`(?i)^(con|prn|aux|nul|conin\$|conout\$|(com|lpt)[1-9\x{b9}\x{b2}\x{b3}]) *(\..*)?$`)

// validateAllowCredentialSpecs checks the entries of allow_credential_specs. Docker gets an
// entry as it is, so one that could lead anywhere else than to its plain name is refused. The
// error does not repeat the entry: a whole spec can have a password in it.
func validateAllowCredentialSpecs(specs []string) error {
	for i, spec := range specs {
		if err := validateCredentialSpec(spec); err != nil {
			return fmt.Errorf("allow_credential_specs: entry %d %w", i+1, err)
		}
	}
	return nil
}

func validateCredentialSpec(spec string) error {
	if strings.ContainsFunc(spec, unicode.IsControl) {
		return errors.New("has a control character")
	}
	if name, ok := strings.CutPrefix(spec, credentialSpecRegistry); ok {
		if name == "" || strings.TrimSpace(name) != name {
			return errors.New("is not the name of a value in the registry, such as registry://web")
		}
		return nil
	}
	path, ok := strings.CutPrefix(spec, credentialSpecFile)
	if !ok {
		return fmt.Errorf("does not start with %s or %s", credentialSpecFile, credentialSpecRegistry)
	}
	if strings.ContainsAny(path, `<>:"|?*`) {
		return errors.New("has a character that is not in the name of a file on Windows; there are no patterns")
	}
	for part := range strings.SplitSeq(strings.ReplaceAll(path, `\`, "/"), "/") {
		// Windows drops a dot and a space at the end of a name
		if part == "" || strings.TrimSpace(part) != part || strings.HasSuffix(part, ".") {
			return errors.New("is not the plain path of a file below the CredentialSpecs directory of Docker, such as file://web.json")
		}
		if windowsDevice.MatchString(part) {
			return errors.New("has a name that Windows keeps for a device")
		}
	}
	return nil
}

// cutCredentialSpec returns the value of a security option that names the domain account of a
// Windows container.
func cutCredentialSpec(opt string) (spec string, ok bool) {
	const key = "credentialspec"
	if len(opt) <= len(key) || !strings.EqualFold(opt[:len(key)], key) || (opt[len(key)] != '=' && opt[len(key)] != ':') {
		return "", false
	}
	return opt[len(key)+1:], true
}

// credentialSpec returns the credential spec that Docker gets for that of a job. Active
// Directory trusts the node and not the job, so the operator says which accounts the jobs may
// use. The entry of the operator is returned and not the spelling of the job: Docker then
// opens what the operator wrote, however Windows compares the names.
func (c *DriverConfig) credentialSpec(goos, spec string) (string, error) {
	if c.AllowPrivileged {
		return spec, nil
	}
	if goos != "windows" {
		return "", errors.New("credentialspec is for Windows; elsewhere the docker plugin passes it on only with allow_privileged = true")
	}
	name := comparableSpec(spec)
	for _, entry := range c.AllowCredentialSpecs {
		if comparableSpec(entry) == name {
			return entry, nil
		}
	}
	if !strings.HasPrefix(name, credentialSpecFile) && !strings.HasPrefix(name, credentialSpecRegistry) {
		// Not the spec itself: there can be a password in it
		return "", fmt.Errorf("credentialspec is not allowed: without allow_privileged = true in the docker plugin it is a %s or %s of allow_credential_specs", credentialSpecFile, credentialSpecRegistry)
	}
	return "", fmt.Errorf("credentialspec %q is not allowed: the docker plugin needs it in allow_credential_specs, or allow_privileged = true", spec)
}

// comparableSpec returns the spec in the form in which two that name the same are equal.
// Other letters than A to Z have to be the same: Windows has its own rules for them.
func comparableSpec(spec string) string {
	lower := strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, spec)
	if strings.HasPrefix(lower, credentialSpecFile) {
		return strings.ReplaceAll(lower, `\`, "/")
	}
	return lower
}
