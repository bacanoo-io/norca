#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Builds the host tests of the VM driver and runs them on a host with libvirt, as root over ssh.
#
#   run.sh ADDRESS [TEST]
#
# TEST is the pattern of go test -run. Without it, all tests run.
#
# Take a host without other work: the tests stop, kill and freeze the daemon of libvirt and
# need all processors. They refuse a host that has VMs, unless NORCA_VM_TEST_OTHER_VMS=yes.
# README.md has the other variables.
set -euo pipefail

case ${1:-} in '' | -*) sed -n '/^# Builds/,/^# README/s/^# \{0,1\}//p' "$0" >&2; exit 2 ;; esac
address=$1 pattern=${2:-.}
here=$(cd "$(dirname "$0")" && pwd)
module=$(cd "$here/../../.." && pwd)
[ -f "${NORCA_VM_TEST_IMAGE:-}" ] || { echo "NORCA_VM_TEST_IMAGE has to be the file of a cirros image" >&2; exit 2; }

# The ssh options of the caller, for example "-i KEY".
read -ra options <<<"${NORCA_VM_TEST_SSH:-}"
on() { ssh "${options[@]}" "root@$address" "$@"; }

out=$(mktemp -d)
dir=''
# back waits until the host is put back. start.sh does that, and deletes its directory.
back() {
  trap '' INT TERM
  rm -rf "$out"
  [ -z "$dir" ] || on "if [ -e $dir/pid ]; then kill -TERM \$(cat $dir/pid); while [ -e $dir ]; do sleep 1; done; else rm -rf $dir; fi"
}
trap back EXIT
trap 'exit 130' INT TERM

for package in qemu hosttest; do
  (cd "$module" && GOOS=linux CGO_ENABLED=0 go test -c -tags vmhost -o "$out/$package.test" "./drivers/vm/$package")
done
# Each variable of a file names the copy on the host.
{
  echo "NORCA_VM_TEST_OTHER_VMS='${NORCA_VM_TEST_OTHER_VMS:-}'"
  echo "export NORCA_VM_TEST_CHANGE_CONFIG='${NORCA_VM_TEST_CHANGE_CONFIG:-}'"
  echo "export NORCA_VM_TEST_LOGS='${NORCA_VM_TEST_LOGS:-}'"
  echo 'export NORCA_VM_TEST_IMAGE="$PWD/cirros.img"'
  [ -z "${NORCA_VM_TEST_AGENT_IMAGE:-}" ] || echo 'export NORCA_VM_TEST_AGENT_IMAGE="$PWD/cloud.img"'
  [ -z "${NORCA_VM_TEST_AGENT:-}" ] || echo 'export NORCA_VM_TEST_AGENT="$PWD/norca"'
  [ -z "${NORCA_VM_TEST_CNI:-}" ] || echo 'export NORCA_VM_TEST_CNI="$PWD/cni"'
} >"$out/settings"

made=$(on 'dir=$(mktemp -d /var/lib/norca-vmtest-XXXXXX) && chmod 711 "$dir" && echo "$dir"')
case $made in /var/lib/norca-vmtest-??????) dir=$made ;; *) echo "no directory on $address" >&2; exit 1 ;; esac
send() { gzip -1 -c "$1" | on "gunzip >$dir/$2 && chmod 755 $dir/$2"; }
send "$out/qemu.test" qemu.test
send "$out/hosttest.test" hosttest.test
send "$here/start.sh" start.sh
send "$NORCA_VM_TEST_IMAGE" cirros.img
[ -z "${NORCA_VM_TEST_AGENT_IMAGE:-}" ] || send "$NORCA_VM_TEST_AGENT_IMAGE" cloud.img
[ -z "${NORCA_VM_TEST_AGENT:-}" ] || send "$NORCA_VM_TEST_AGENT" norca
[ -z "${NORCA_VM_TEST_CNI:-}" ] || tar -C "$NORCA_VM_TEST_CNI" -czf - . | on "mkdir $dir/cni && tar -C $dir/cni -xzf - && chmod -R 755 $dir/cni"
tar -C "$module/drivers/vm/qemu" -czf - testdata | on "tar -C $dir -xzf -" # for its unit tests, which run too
send "$out/settings" settings

# In the background, so that a signal to this script counts at once.
on "$dir/start.sh $(printf %q "$pattern")" </dev/null &
wait $!
