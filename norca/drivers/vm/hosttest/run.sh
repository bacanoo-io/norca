#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Builds the host tests of the VM driver and runs them. README.md says what they need.
#
#   run.sh container [TEST]            in a container with libvirt on this computer
#   run.sh machine ADDRESS [TEST]      on a host with libvirt, as root over ssh
#
# TEST is the pattern of go test -run. Without it, all tests of the place run.
set -euo pipefail

usage() { sed -n '/^# Builds/,/^# TEST/s/^# \{0,1\}//p' "$0" >&2; exit 2; }

here=$(cd "$(dirname "$0")" && pwd)
module=$(cd "$here/../../.." && pwd)
place=${1:-}
case $place in
container) shift ;;
machine) address=${2:-}; [ -n "$address" ] || usage; shift 2 ;;
*) usage ;;
esac
pattern=${1:-.}
[ -f "${NORCA_VM_TEST_IMAGE:-}" ] || { echo "NORCA_VM_TEST_IMAGE has to be the file of a cirros image" >&2; exit 2; }

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
for package in qemu hosttest; do
  (cd "$module" && GOOS=linux CGO_ENABLED=0 go test -c -tags vmhost -o "$out/$package.test" "./drivers/vm/$package")
done

# start.sh runs next to the programs. Each variable of a file names the copy there.
{
  echo '#!/bin/sh'
  echo 'cd "$(dirname "$0")" || exit 1'
  echo "export NORCA_VM_TEST_CHANGE_CONFIG='${NORCA_VM_TEST_CHANGE_CONFIG:-}'"
  echo "export NORCA_VM_TEST_LOGS='${NORCA_VM_TEST_LOGS:-}'"
  echo 'export NORCA_VM_TEST_IMAGE="$PWD/cirros.img"'
  [ -z "${NORCA_VM_TEST_AGENT_IMAGE:-}" ] || echo 'export NORCA_VM_TEST_AGENT_IMAGE="$PWD/cloud.img"'
  [ -z "${NORCA_VM_TEST_AGENT:-}" ] || echo 'export NORCA_VM_TEST_AGENT="$PWD/norca"'
  [ -z "${NORCA_VM_TEST_CNI:-}" ] || echo 'export NORCA_VM_TEST_CNI="$PWD/cni"'
  echo 'failed=0'
  echo 'for package in qemu hosttest; do'
  echo '  "./$package.test" -test.v -test.timeout 60m -test.run "$1" || failed=1'
  echo 'done'
  echo 'exit $failed'
} >"$out/start.sh"
chmod 755 "$out/start.sh"

files() {
  echo "$NORCA_VM_TEST_IMAGE cirros.img"
  [ -z "${NORCA_VM_TEST_AGENT_IMAGE:-}" ] || echo "$NORCA_VM_TEST_AGENT_IMAGE cloud.img"
  [ -z "${NORCA_VM_TEST_AGENT:-}" ] || echo "$NORCA_VM_TEST_AGENT norca"
}

case $place in
container)
  version=$(docker info --format '{{.CgroupVersion}}')
  [ "$version" = 2 ] || { echo "the container host has control groups v$version, and VMs need v2: use run.sh machine" >&2; exit 1; }
  while read -r from to; do cp "$from" "$out/$to"; done < <(files)
  [ -z "${NORCA_VM_TEST_CNI:-}" ] || cp -r "$NORCA_VM_TEST_CNI" "$out/cni"
  docker build -q -t norca-vm-hosttest "$here"
  docker run --rm --privileged --device /dev/kvm --sysctl net.ipv6.conf.all.disable_ipv6=0 --tmpfs /run:exec -v "$out:/tests:ro" norca-vm-hosttest /tests/start.sh "$pattern"
  ;;
machine)
  # The ssh options of the caller, for example "-i KEY".
  read -ra options <<<"${NORCA_VM_TEST_SSH:-}"
  on() { ssh "${options[@]}" "root@$address" "$@"; }
  dir=$(on 'dir=$(mktemp -d /var/lib/norca-vmtest-XXXXXX) && chmod 711 "$dir" && echo "$dir"')
  case $dir in /var/lib/norca-vmtest-??????) ;; *) echo "no directory on $address" >&2; exit 1 ;; esac
  trap 'rm -rf "$out"; on "rm -rf $dir"' EXIT
  for name in qemu.test hosttest.test start.sh; do
    gzip -1 -c "$out/$name" | on "gunzip >$dir/$name && chmod 755 $dir/$name"
  done
  while read -r from to; do on "cat >$dir/$to && chmod 755 $dir/$to" <"$from"; done < <(files)
  [ -z "${NORCA_VM_TEST_CNI:-}" ] || tar -C "$NORCA_VM_TEST_CNI" -czf - . | on "mkdir $dir/cni && tar -C $dir/cni -xzf -"
  on "$dir/start.sh $(printf %q "$pattern")"
  ;;
esac
