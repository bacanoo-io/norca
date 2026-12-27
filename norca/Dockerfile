# Copyright (c) HashiCorp, Inc.
# SPDX-License-Identifier: MPL-2.0
# SPDX-FileCopyrightText: 2026 Norca contributors

# docker.io/library/alpine:3.22, as in .github/workflows/release.yml. Only its
# CA bundle is used, the one of Mozilla (package ca-certificates-bundle): update
# the digest for a newer one.
FROM docker.io/library/alpine@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f AS certificates

# docker.io/library/busybox:1.36.0
# When pinning use the multi-arch manifest list, `docker buildx imagetools inspect ...`
FROM docker.io/library/busybox@sha256:9e2bbca079387d7965c3a9cee6d0c53f4f4e63ff7637877a83c4c05f2a666112 AS release

ARG PRODUCT_NAME=norca
ARG PRODUCT_VERSION
ARG PRODUCT_REVISION
# SOURCE_URL is the repository the image is built from; the release workflow
# passes the GitHub repository URL.
ARG SOURCE_URL
# TARGETARCH and TARGETOS are set automatically when --platform is provided.
ARG TARGETOS TARGETARCH

LABEL org.opencontainers.image.title="Norca"
LABEL org.opencontainers.image.version=${PRODUCT_VERSION}
LABEL org.opencontainers.image.revision=${PRODUCT_REVISION}
LABEL org.opencontainers.image.source=${SOURCE_URL}
LABEL org.opencontainers.image.licenses="MPL-2.0"
LABEL version=${PRODUCT_VERSION}
LABEL revision=${PRODUCT_REVISION}

# The license, the notice and the third-party notices accompany the binary
# (norca-doc content/docs/introduction/license.md, "Distribution"). The release workflow stages them in
# dist/doc/ from the repository root.
COPY dist/doc/LICENSE dist/doc/NOTICE dist/doc/THIRD_PARTY_NOTICES.md /usr/share/doc/norca/
# busybox has no CA certificates: without them no HTTPS server with a public
# certificate is trusted. The time zones are in the binary (timetzdata).
COPY --from=certificates /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY dist/$TARGETOS/$TARGETARCH/norca /bin/
COPY ./scripts/docker-entrypoint.sh /

ENTRYPOINT ["/docker-entrypoint.sh"]
CMD ["help"]
