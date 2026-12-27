// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package getter

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/hashicorp/go-getter"
)

// present reports whether the file of the artifact is at p.Present with the right
// checksum. Then nothing has to be downloaded, for example for a new allocation that
// has the local directory of the one before it.
//
// go-getter makes this check itself, but only at the path that it downloads to. So it
// runs here with that path and with getters that download no artifact.
func (p *parameters) present(ctx context.Context) bool {
	if p.Present == "" || !strings.Contains(p.Source, "checksum=") {
		return false
	}
	c := p.client(ctx)
	c.Dst = p.Present
	for name, g := range c.Getters {
		c.Getters[name] = &checksumGetter{Getter: g, artifact: c}
	}
	return c.Get() == nil
}

var errNotPresent = errors.New("the artifact is not present")

// checksumGetter downloads the file that a checksum of the form file:<url> names, and
// nothing else.
type checksumGetter struct {
	getter.Getter

	// artifact is the client of the artifact, and current the one that go-getter set
	// last: it makes another client for the file of the checksum, before it asks for
	// the artifact.
	artifact, current *getter.Client
}

func (g *checksumGetter) SetClient(c *getter.Client) {
	g.current = c
	g.Getter.SetClient(c)
}

func (g *checksumGetter) Get(string, *url.URL) error { return errNotPresent }

func (g *checksumGetter) GetFile(dst string, u *url.URL) error {
	if g.current == g.artifact || dst != g.current.Dst {
		return errNotPresent
	}
	return g.Getter.GetFile(dst, u)
}

// message returns the text of an error of the download with the destination of the job
// in place of the directory that the artifact is downloaded to first.
func (p *parameters) message(err error) string {
	if p.Present == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), p.Destination, p.Present)
}
