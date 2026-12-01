// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package userinfo finds the user and the password in an address by its
// text, as net/url splits an authority: an address that does not parse is
// printed too, and the error of a parser repeats it.
package userinfo

import (
	"regexp"
	"strings"
)

// Mask stands for a user and a password in an address that is printed.
const Mask = "xxxxx"

var (
	schemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
	drivePattern  = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// Find returns the user and password of the authority of an address (what
// is before its last at sign), where they start, and the scheme in lower
// case ("" without one: a host and a path). ok is false when the address
// has none; a path of the file system has none.
func Find(address string) (scheme, info string, start int, ok bool) {
	rest := address

	if m := schemePattern.FindString(address); m != "" {
		scheme, start, rest = strings.ToLower(strings.TrimSuffix(m, "://")), len(m), address[len(m):]
	}

	if scheme == "file" || scheme == "dir" || strings.HasPrefix(address, "/") || drivePattern.MatchString(address) {
		return scheme, "", 0, false
	}

	authority := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority = rest[:i]

		if info, ok := slashedPassword(rest, i); ok {
			return scheme, info, start, true
		}
	}

	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return scheme, "", 0, false
	}

	return scheme, authority[:at], start, true
}

// slashedPassword finds a user and a password with a slash, written as
// it is (user:pa/ss@host): net/url does not read it, and the address would
// be printed and kept with it. rest is the address after its scheme and i
// where its first slash, question mark or hash is.
func slashedPassword(rest string, i int) (string, bool) {
	authority := rest[:i]
	if rest[i] != '/' || strings.Contains(authority, "@") || !passwordBefore(authority) {
		return "", false
	}

	end := len(rest)
	if j := strings.IndexAny(rest, "?#"); j >= 0 {
		end = j
	}

	if at := strings.LastIndex(rest[:end], "@"); at > i {
		return rest[:at], true
	}

	return "", false
}

// passwordBefore reports whether what an address has before its first
// slash reads as a user and the start of a password (bob:pa), not as a
// host and a port (example.com:8443) or an address of IPv6.
func passwordBefore(s string) bool {
	user, rest, ok := strings.Cut(s, ":")

	return ok && !strings.HasPrefix(s, "[") && strings.Trim(rest, "0123456789") != "" || ok && user == ""
}

// Query returns where the query of an address starts (its question mark),
// -1 when it has none. A path of the file system has none: a name of a
// file may hold a question mark.
func Query(address string) int {
	scheme := ""
	if m := schemePattern.FindString(address); m != "" {
		scheme = strings.ToLower(strings.TrimSuffix(m, "://"))
	}

	if scheme == "file" || scheme == "dir" || strings.HasPrefix(address, "/") || drivePattern.MatchString(address) {
		return -1
	}

	return strings.Index(address, "?")
}

// Redact returns an address with Mask in the place of its user and
// password, and of its query.
func Redact(address string) string {
	if q := Query(address); q >= 0 {
		address = address[:q+1] + Mask
	}

	_, info, start, ok := Find(address)
	if !ok {
		return address
	}

	return address[:start] + Mask + address[start+len(info):]
}
