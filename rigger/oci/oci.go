// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package oci keeps modules in OCI registries (design 7.1: oci://), over
// the distribution API: a module version is an image manifest of the
// artifact type of Rigger, tagged with the version, with one layer, the tar.gz
// of the directories of the module and its children, signatures included.
// The manifest digest of a tag stands for its commit.
package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/rigger/internal/readlimit"
	"github.com/bacanoo-io/norca/rigger/internal/sameorigin"
	"github.com/bacanoo-io/norca/rigger/internal/targz"
	"github.com/bacanoo-io/norca/rigger/internal/userinfo"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// The media types of a module.
const (
	ArtifactType     = "application/vnd.norca.rigger.module.v1"
	LayerType        = "application/vnd.norca.rigger.module.layer.v1.tar+gzip"
	manifestType     = "application/vnd.oci.image.manifest.v1+json"
	emptyType        = "application/vnd.oci.empty.v1+json"
	emptyJSON        = "{}"
	annotationPath   = "rigger.path"
	annotationDigest = "rigger.digest"
	annotationModule = "rigger.module"
	annotationVer    = "org.opencontainers.image.version"
)

// Descriptor is an OCI descriptor.
type Descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Manifest is an OCI image manifest.
type Manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	ArtifactType  string            `json:"artifactType"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// Module is what a manifest says of a module version.
type Module struct {
	Name, Version string
	// Path is the directory of the module in the layer; Digest its tree
	// digest.
	Path, Digest string
}

// CredentialsFunc returns the credentials of a registry, by its host; ok
// is false for none.
type CredentialsFunc func(host string) (user, password string, ok bool, err error)

// Client talks to OCI registries.
type Client struct {
	http *http.Client

	credentials CredentialsFunc

	// proxies are the addresses of the proxies the client used, which it
	// dials without a check (newTransport).
	proxies sync.Map

	mu     sync.Mutex
	tokens map[string]string // by registry and scope
	// scopes are those of the addresses of the registries, by the address
	// the client dials (dialContext).
	scopes map[string]addrScope
}

// NewClient returns an anonymous client; SetCredentials gives it the
// credentials of registries. Those of a registry go to it when it asks, and
// to the token service it names over https, not to where an upload or a
// redirect leads. A registry that is not on this machine does not lead the
// client to it (checkRedirect, tokenService, do), by its names and by the
// addresses the client dials (dialContext), and the connections of one
// registry serve no other (registryTransports).
func NewClient() *Client {
	c := &Client{tokens: map[string]string{}, scopes: map[string]addrScope{}}
	c.http = &http.Client{CheckRedirect: checkRedirect, Transport: &registryTransports{c: c, m: map[string]*http.Transport{}}}

	return c
}

// errLocal is the error of a registry elsewhere that leads the client to
// this machine. A service there answers this machine and no one else: its
// answer to the token request would go back to the registry as the token.
var errLocal = errors.New("a registry elsewhere leads to this machine")

// errDowngrade is the error of a redirect from https to http.
var errDowngrade = errors.New("a redirect leads from https to http")

// checkRedirect is sameorigin.CheckRedirect, and refuses a redirect to this
// machine of a request that did not start there, and one from https to
// http.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 0 && mayBeLocal(req.URL.Hostname()) && !mayBeLocal(via[0].URL.Hostname()) {
		return errLocal
	}

	if len(via) > 0 && !strings.EqualFold(req.URL.Scheme, "https") &&
		slices.ContainsFunc(via, func(r *http.Request) bool { return strings.EqualFold(r.URL.Scheme, "https") }) {
		return errDowngrade
	}

	return sameorigin.CheckRedirect(req, via)
}

// SetCredentials sets where the credentials of a registry come from: asked
// by its host, so that a registry gets its own and no other's.
func (c *Client) SetCredentials(fn CredentialsFunc) { c.credentials = fn }

// maxTokenBytes bounds the answer of a token service.
const maxTokenBytes = 1 << 20

// What bounds the tokens a client keeps. A registry chooses the size of a
// token and a caller the repositories, so a client that lives as long as a
// server would grow by both. A token is only kept to save a request: a
// client at its bound starts again with none, and a token past the bound of
// its size is used and not kept.
const (
	maxCachedTokens     = 256
	maxCachedTokenBytes = 16 << 10
)

// remember keeps the authorization of a registry and a scope for the next
// request, within the bounds.
func (c *Client) remember(key, auth string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(auth) > maxCachedTokenBytes {
		delete(c.tokens, key)

		return
	}

	if _, kept := c.tokens[key]; !kept && len(c.tokens) >= maxCachedTokens {
		clear(c.tokens)
	}

	c.tokens[key] = auth
}

// maxResponseBytes bounds a response of a registry: a manifest or a blob.
const maxResponseBytes = 256 << 20

// ErrRegistry is the error of an answer of a registry.
var ErrRegistry = errors.New("OCI registry")

// ErrDenied is the error of a read the registry refused with what the
// client sent (401 or 403): a repository the credentials do not reach, or
// one that is not there and the registry does not say so.
var ErrDenied = errors.New("denied")

// ErrNotFound is the error of a manifest, a tag or a blob the registry does
// not have.
var ErrNotFound = errors.New("not found")

// ErrDigest is the error of what should be a digest and is none.
var ErrDigest = errors.New("not a sha256 digest")

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidDigest reports whether s is a digest of a manifest or a blob. One
// names a directory of a cache and a path of a registry, so nothing else
// may pass for one.
func ValidDigest(s string) bool {
	return digestPattern.MatchString(s)
}

// ref splits host/name.
func ref(repository string) (host, name string, err error) {
	host, name, ok := strings.Cut(repository, "/")
	if !ok {
		return "", "", fmt.Errorf("%w: %q is not <host>/<repository>", ErrRegistry, userinfo.Redact(repository))
	}

	// A host and nothing more: 127.0.0.1:1@example.com would read as
	// localhost, so http, and be example.com. What is before an at sign may
	// be a password: the error does not repeat it.
	if u, err := url.Parse("https://" + host); err != nil || host == "" || u.Host != host {
		return "", "", fmt.Errorf("%w: %q does not start with a host", ErrRegistry, userinfo.Redact(repository))
	}

	return host, name, nil
}

// baseURL is the URL of a registry: http for localhost, as docker does,
// https otherwise.
func baseURL(host string) string {
	if isLocalhost(hostname(host)) {
		return "http://" + host
	}

	return "https://" + host
}

// hostname is the name or the address of a host without its port and the
// brackets of IPv6.
func hostname(host string) string {
	if u, err := url.Parse("//" + host); err == nil {
		return u.Hostname()
	}

	return host
}

// isLocalhost reports whether a name or an address is this machine as a
// registry is named: localhost, or a loopback address.
func isLocalhost(name string) bool {
	if strings.EqualFold(name, "localhost") {
		return true
	}

	ip := net.ParseIP(name)

	return ip != nil && ip.IsLoopback()
}

// mayBeLocal reports whether a name or an address a registry gave may be
// this machine. It is wider than isLocalhost, for what is refused by it:
// a name of the localhost domain, the address of no host (0.0.0.0), and an
// address in a form net.ParseIP does not read and a resolver may (127.1,
// 2130706433, 0x7f.0.0.1; a name of the DNS does not end in a number).
func mayBeLocal(name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}

	if ip := net.ParseIP(name); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}

	last := name[strings.LastIndex(name, ".")+1:]

	return last != "" && (strings.HasPrefix(last, "0x") || strings.Trim(last, "0123456789") == "")
}

// do sends a request, and once more with a token or credentials when the
// registry asks for them.
func (c *Client) do(ctx context.Context, method, host, scope, target string, body []byte, header http.Header) (*http.Response, error) {
	ctx = withRegistry(ctx, registryAddr(host))

	send := func(auth string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrRegistry, host, errAddress)
		}

		maps.Copy(req.Header, header)

		if auth != "" {
			req.Header.Set("Authorization", auth)
		}

		return exchange(c.http, host, req)
	}

	own, err := ofRegistry(host, target)
	if err != nil {
		return nil, err
	}

	// An upload may lead to another origin: it gets no credentials, and
	// can't ask for them. It does not lead to this machine.
	if !own {
		if u, err := url.Parse(target); err == nil && mayBeLocal(u.Hostname()) && !mayBeLocal(hostname(host)) {
			return nil, fmt.Errorf("%w: %s: an upload: %w", ErrRegistry, host, errLocal)
		}

		return send("")
	}

	key := host + " " + scope

	c.mu.Lock()
	auth := c.tokens[key]
	c.mu.Unlock()

	resp, err := send(auth)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}

	// A challenge is the registry's own: one of where a redirect led is the
	// answer, not a question.
	if own, err := ofRegistry(host, resp.Request.URL.String()); err != nil || !own {
		return resp, err
	}

	challenge := resp.Header.Get("WWW-Authenticate")
	_ = resp.Body.Close()

	auth, err = c.authorize(ctx, host, challenge, scope)
	if err != nil {
		return nil, err
	}

	c.remember(key, auth)

	return send(auth)
}

// authorize answers a challenge of the registry host: Basic with its
// credentials, or Bearer with a token of the realm it names.
func (c *Client) authorize(ctx context.Context, host, challenge, scope string) (string, error) {
	var (
		user, password string
		ok             bool
	)

	if c.credentials != nil {
		var err error
		if user, password, ok, err = c.credentials(host); err != nil {
			return "", fmt.Errorf("%w: the credentials of %s: %w", ErrRegistry, host, err)
		}
	}

	if !ok {
		user, password = "", ""
	}

	scheme, params, _ := strings.Cut(challenge, " ")
	switch strings.ToLower(scheme) {
	case "basic":
		if !ok {
			return "", fmt.Errorf("%w: %s asks for credentials, and has none (rigger login %s)", ErrRegistry, host, host)
		}

		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password)), nil
	case "bearer":
		return c.token(ctx, host, parseChallenge(params), scope, user, password)
	default:
		return "", fmt.Errorf("%w: %s asks for a login of an unknown kind", ErrRegistry, host)
	}
}

// tokenService is the URL of the token service of a challenge of the
// registry host: https, or http on localhost; and on this machine only
// when the registry is.
func tokenService(host, address string) (*url.URL, error) {
	realm, err := url.Parse(address)
	if err != nil || address == "" {
		return nil, fmt.Errorf("%w: a bearer challenge without a realm", ErrRegistry)
	}

	if realm.Scheme != "https" && (realm.Scheme != "http" || !isLocalhost(realm.Hostname())) {
		return nil, fmt.Errorf("%w: the token service of %s is not https (http is for localhost only)", ErrRegistry, host)
	}

	if mayBeLocal(realm.Hostname()) && !mayBeLocal(hostname(host)) {
		return nil, fmt.Errorf("%w: %s: its token service: %w", ErrRegistry, host, errLocal)
	}

	return realm, nil
}

// ofRegistry reports whether a URL is of the origin of a registry.
func ofRegistry(host, target string) (bool, error) {
	base, err := url.Parse(baseURL(host))
	if err != nil {
		return false, err
	}

	u, err := url.Parse(target)
	if err != nil {
		return false, fmt.Errorf("%w: %s: %w", ErrRegistry, host, errAddress)
	}

	return sameorigin.Of(u) == sameorigin.Of(base), nil
}

// parseChallenge reads the parameters of a challenge: realm="...",service="...".
func parseChallenge(params string) map[string]string {
	out := map[string]string{}

	for p := range strings.SplitSeq(params, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok {
			out[strings.ToLower(k)] = strings.Trim(v, `"`)
		}
	}

	return out
}

// token gets a bearer token of the realm that the registry host names.
func (c *Client) token(ctx context.Context, host string, params map[string]string, scope, user, password string) (string, error) {
	realm, err := tokenService(host, params["realm"])
	if err != nil {
		return "", err
	}

	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}

	q.Set("scope", scope)
	realm.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrRegistry, host, errAddress)
	}

	if user != "" || password != "" {
		req.SetBasicAuth(user, password)
	}

	// The token service is asked once: where a redirect leads is not the
	// service the registry named, and its answer would be the token.
	hc := *c.http
	hc.CheckRedirect = noRedirect

	resp, err := exchange(&hc, host, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck // read only

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: token: %w", ErrRegistry, statusError(resp.StatusCode))
	}

	data, err := readlimit.ReadAll(resp.Body, maxTokenBytes)
	if err != nil {
		return "", fmt.Errorf("%w: token: %w", ErrRegistry, err)
	}

	return bearer(data)
}

// bearer reads the token of the answer of a token service, by the exact
// names of the distribution API: token, or access_token. encoding/json
// matches names without regard to case, and another service answers with
// other names.
func bearer(data []byte) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", fmt.Errorf("%w: token: %w", ErrRegistry, errAnswer)
	}

	for _, name := range []string{"token", "access_token"} {
		raw, ok := fields[name]
		if !ok {
			continue
		}

		var token string
		if err := json.Unmarshal(raw, &token); err != nil {
			return "", fmt.Errorf("%w: token: %w", ErrRegistry, errAnswer)
		}

		if token != "" {
			return "Bearer " + token, nil
		}
	}

	return "", fmt.Errorf("%w: the token service gave no token", ErrRegistry)
}

// get reads a resource of a repository.
func (c *Client) get(ctx context.Context, repository, path, accept, action string) ([]byte, http.Header, error) {
	host, name, err := ref(repository)
	if err != nil {
		return nil, nil, err
	}

	header := http.Header{}
	if accept != "" {
		header.Set("Accept", accept)
	}

	resp, err := c.do(ctx, http.MethodGet, host, "repository:"+name+":"+action, baseURL(host)+"/v2/"+name+path, nil, header)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // read only

	// The query of a next page is of the registry.
	path, _, _ = strings.Cut(path, "?")

	data, err := readlimit.ReadAll(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s%s: %w", ErrRegistry, repository, path, err)
	}

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, fmt.Errorf("%w: %s%s: %w", ErrRegistry, repository, path, ErrNotFound)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, nil, fmt.Errorf("%w: %s%s: %w: %w", ErrRegistry, repository, path, statusError(resp.StatusCode), ErrDenied)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%w: %s%s: %w", ErrRegistry, repository, path, statusError(resp.StatusCode))
	}

	return data, resp.Header, nil
}

// A registry gives a list of tags in pages. What bounds them: a registry
// that links without an end gets an error, never a list cut short (a
// version that is missing would resolve a constraint to an older one).
const (
	maxTagPages = 1000
	maxTags     = 100_000
	tagsList    = "/tags/list"
)

// Tags lists the tags of a repository: every page of the list, following
// the Link header of each to the next (the distribution API).
func (c *Client) Tags(ctx context.Context, repository string) ([]string, error) {
	var tags []string

	query := ""

	for range maxTagPages {
		data, header, err := c.get(ctx, repository, tagsList+query, "", "pull")
		if err != nil {
			return nil, err
		}

		var list struct {
			Tags []string `json:"tags"`
		}

		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("%w: %s: the list of tags can't be read", ErrRegistry, repository)
		}

		if tags = append(tags, list.Tags...); len(tags) > maxTags {
			return nil, fmt.Errorf("%w: %s has more than %d tags", ErrRegistry, repository, maxTags)
		}

		next, err := nextTags(repository, strings.Join(header.Values("Link"), ", "))
		if err != nil {
			return nil, err
		}

		switch next {
		case "":
			return tags, nil
		case query:
			return nil, fmt.Errorf("%w: %s: a page of tags links to itself", ErrRegistry, repository)
		}

		query = next
	}

	return nil, fmt.Errorf("%w: %s lists its tags in more than %d pages", ErrRegistry, repository, maxTagPages)
}

// nextTags returns the query of the next page of the tags of a repository
// that a Link header names, with its question mark; "" for the last page.
// The next page is the same list of the same registry: a link to anything
// else is an error, and is not followed.
func nextTags(repository, link string) (string, error) {
	target := nextLink(link)
	if target == "" {
		return "", nil
	}

	host, name, err := ref(repository)
	if err != nil {
		return "", err
	}

	list, err := url.Parse(baseURL(host) + "/v2/" + name + tagsList)
	if err != nil {
		return "", err
	}

	next, err := list.Parse(target)
	if err != nil || sameorigin.Of(next) != sameorigin.Of(list) || next.Path != list.Path || next.RawQuery == "" {
		return "", fmt.Errorf("%w: %s: the next page of tags is not of its list", ErrRegistry, repository)
	}

	return "?" + next.RawQuery, nil
}

// nextLink returns the target of the link of the relation next in a Link
// header (RFC 8288), "" for none.
func nextLink(header string) string {
	for header != "" {
		_, rest, ok := strings.Cut(header, "<")
		if !ok {
			break
		}

		target, params, ok := strings.Cut(rest, ">")
		if !ok {
			break
		}

		// The parameters of a link end at the next one.
		if i := strings.Index(params, "<"); i >= 0 {
			params, header = params[:i], params[i:]
		} else {
			header = ""
		}

		for p := range strings.SplitSeq(params, ";") {
			k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
			if strings.EqualFold(strings.TrimSpace(k), "rel") &&
				slices.Contains(strings.Fields(strings.ToLower(strings.Trim(strings.TrimRight(strings.TrimSpace(v), ","), `"`))), "next") {
				return target
			}
		}
	}

	return ""
}

// Resolve reads the manifest of a tag: the module it holds and the digest
// of the manifest.
func (c *Client) Resolve(ctx context.Context, repository, tag string) (Manifest, string, error) {
	data, _, err := c.get(ctx, repository, "/manifests/"+url.PathEscape(tag), manifestType, "pull")
	if err != nil {
		return Manifest{}, "", err
	}

	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("%w: %s:%s has no manifest that can be read", ErrRegistry, repository, tag)
	}

	if m.ArtifactType != ArtifactType || len(m.Layers) != 1 || m.Layers[0].MediaType != LayerType {
		return Manifest{}, "", fmt.Errorf("%w: %s:%s is not a module of Rigger", ErrRegistry, repository, tag)
	}

	return m, digestOf(data), nil
}

// Blob reads a blob and checks its digest.
func (c *Client) Blob(ctx context.Context, repository, digest string) ([]byte, error) {
	if !ValidDigest(digest) {
		return nil, fmt.Errorf("%w: blob %q: %w", ErrRegistry, digest, ErrDigest)
	}

	data, _, err := c.get(ctx, repository, "/blobs/"+digest, "", "pull")
	if err != nil {
		return nil, err
	}

	if digestOf(data) != digest {
		return nil, fmt.Errorf("%w: blob %s has another digest", ErrRegistry, digest)
	}

	return data, nil
}

// ModuleOf reads what a manifest says of its module.
func ModuleOf(m Manifest) Module {
	a := m.Annotations

	return Module{Name: a[annotationModule], Version: a[annotationVer], Path: a[annotationPath], Digest: a[annotationDigest]}
}

// Push pushes a module version: its layer, the empty config and the
// manifest, tagged with the version. It returns the digest of the manifest.
func (c *Client) Push(ctx context.Context, repository string, mod Module, layer []byte) (string, error) {
	if err := c.pushBlob(ctx, repository, []byte(emptyJSON)); err != nil {
		return "", err
	}

	if err := c.pushBlob(ctx, repository, layer); err != nil {
		return "", err
	}

	m := Manifest{
		SchemaVersion: 2, MediaType: manifestType, ArtifactType: ArtifactType,
		Config: Descriptor{MediaType: emptyType, Digest: digestOf([]byte(emptyJSON)), Size: int64(len(emptyJSON))},
		Layers: []Descriptor{{MediaType: LayerType, Digest: digestOf(layer), Size: int64(len(layer))}},
		Annotations: map[string]string{
			annotationModule: mod.Name, annotationVer: mod.Version, annotationPath: mod.Path, annotationDigest: mod.Digest,
		},
	}

	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}

	host, name, err := ref(repository)
	if err != nil {
		return "", err
	}

	resp, err := c.do(ctx, http.MethodPut, host, "repository:"+name+":pull,push",
		baseURL(host)+"/v2/"+name+"/manifests/"+url.PathEscape(mod.Version), data, http.Header{"Content-Type": {manifestType}})
	if err != nil {
		return "", err
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: manifest: %w", ErrRegistry, statusError(resp.StatusCode))
	}

	return digestOf(data), nil
}

// pushBlob uploads a blob in one request, unless the registry has it.
func (c *Client) pushBlob(ctx context.Context, repository string, data []byte) error {
	host, name, err := ref(repository)
	if err != nil {
		return err
	}

	scope := "repository:" + name + ":pull,push"
	digest := digestOf(data)
	base := baseURL(host) + "/v2/" + name

	head, err := c.do(ctx, http.MethodHead, host, scope, base+"/blobs/"+digest, nil, nil)
	if err != nil {
		return err
	}

	_ = head.Body.Close()

	if head.StatusCode == http.StatusOK {
		return nil
	}

	start, err := c.do(ctx, http.MethodPost, host, scope, base+"/blobs/uploads/", nil, nil)
	if err != nil {
		return err
	}

	_ = start.Body.Close()

	if start.StatusCode != http.StatusAccepted {
		return fmt.Errorf("%w: upload: %w", ErrRegistry, statusError(start.StatusCode))
	}

	target, err := uploadLocation(base+"/blobs/uploads/", start)
	if err != nil {
		return err
	}

	q := target.Query()
	q.Set("digest", digest)
	target.RawQuery = q.Encode()

	put, err := c.do(ctx, http.MethodPut, host, scope, target.String(), data, http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return err
	}

	_ = put.Body.Close()

	if put.StatusCode != http.StatusCreated {
		return fmt.Errorf("%w: blob: %w", ErrRegistry, statusError(put.StatusCode))
	}

	return nil
}

// uploadLocation returns where the blob of an upload is put: the Location
// of the answer that started it, a URL or a reference from the request of
// that answer (requested, unless a redirect moved it).
func uploadLocation(requested string, start *http.Response) (*url.URL, error) {
	location := start.Header.Get("Location")
	if location == "" {
		return nil, fmt.Errorf("%w: upload: no Location", ErrRegistry)
	}

	loc, err := url.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("%w: upload: %w", ErrRegistry, errAddress)
	}

	from, err := url.Parse(requested)
	if err != nil {
		return nil, err
	}

	if start.Request != nil && start.Request.URL != nil {
		from = start.Request.URL
	}

	return from.ResolveReference(loc), nil
}

// digestOf is the OCI digest of data.
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)

	return "sha256:" + hex.EncodeToString(sum[:])
}

// Layer writes the layer of a module: the files of the directories of root
// in a tar.gz, sorted, with no time, owner or mode of the machine.
func Layer(root fs.FS, dirs []string) ([]byte, error) {
	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	if err := targz.Close(tw, gz, writeLayer(tw, root, dirs)); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// writeLayer writes the files of the directories of root into tw, sorted.
// It leaves out what the digest of a module leaves out, names that start
// with a dot (a .git of a module at the root of its repository, a .env),
// but keeps the signatures.
func writeLayer(tw *tar.Writer, root fs.FS, dirs []string) error {
	var files []string

	for _, dir := range dirs {
		err := fs.WalkDir(root, dir, func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case p != dir && hidden(d.Name()):
				if d.IsDir() {
					return fs.SkipDir
				}

				return nil
			case !d.IsDir():
				files = append(files, p)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	slices.Sort(files)

	for _, p := range slices.Compact(files) {
		data, err := fs.ReadFile(root, p)
		if err != nil {
			return err
		}

		h := &tar.Header{Name: p, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}

		if _, err := tw.Write(data); err != nil {
			return err
		}
	}

	return nil
}

// hidden reports whether a file or directory of a module stays out of its
// layer: a name that starts with a dot, but for the signatures.
func hidden(name string) bool {
	return strings.HasPrefix(name, ".") && name != sign.SignatureDir
}
