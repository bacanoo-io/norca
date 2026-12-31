# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# libvirt and QEMU for the host tests of the VM driver, see README.md.
FROM debian:12-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates e2fsprogs iproute2 libvirt-clients libvirt-daemon-system nftables ovmf \
        qemu-system-x86 qemu-utils \
    && rm -rf /var/lib/apt/lists/*

# The container has no systemd, so libvirt puts QEMU in a cgroup itself, or in none.
ENTRYPOINT ["/bin/sh", "-c", "virtlogd -d && libvirtd -d && exec \"$@\"", "sh"]
