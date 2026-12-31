#!/bin/sh
# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Runs the host tests on this host, and puts the host back at the end, also if somebody stops
# it or if a test program is killed. run.sh copies it into a directory of its own, with the test
# programs and the file "settings". The directory goes away at the end.
#
#   start.sh PATTERN
cd "$(dirname "$0")" || exit 1
here=$PWD
. ./settings
config=/etc/libvirt/qemu.conf
kept=$config.norca-t19

refuse() { echo "$1" >&2; rm -rf "$here"; exit 1; }

[ ! -e "$kept" ] || refuse "An earlier run could not put $config back. The old file is $kept: write it back, restart the daemon of libvirt, and delete $kept."
on='' off=''
for daemon in libvirtd virtqemud; do
  for unit in $daemon.socket $daemon-ro.socket $daemon-admin.socket $daemon.service; do
    if systemctl -q is-active $unit; then on="$on $unit"; else off="$off $unit"; fi
  done
done
others=$(virsh -q list --all --name) || refuse "libvirt does not answer on this host"
[ -z "$others" ] || [ "$NORCA_VM_TEST_OTHER_VMS" = yes ] ||
  refuse "This host has VMs, and the tests stop, kill and freeze the daemon of libvirt. NORCA_VM_TEST_OTHER_VMS=yes runs them all the same. The VMs:
$others"

# processes prints the numbers of all that runs from this directory: the test programs, the
# drivers, and the agents with what they started.
processes() {
  for process in /proc/[0-9]*; do
    case $(readlink "$process/exe") in "$here"/*) echo "${process#/proc/}" ;; esac
  done
}

# clean_with_agent takes the allocations of a killed agent away. Only an agent knows all that
# belongs to them.
clean_with_agent() {
  export NORCA_ADDR=http://127.0.0.1:14646
  ./norca agent -config "$1/agent.hcl" >>"$1/agent.log" 2>&1 &
  agent=$!
  for try in $(seq 60); do ./norca node status 2>/dev/null | grep -q ready && break; sleep 1; done
  for job in $(./norca job status 2>/dev/null | awk '$4 ~ /pending|running|dead/ {print $1}'); do ./norca job stop -purge -detach "$job" >/dev/null; done
  for try in $(seq 180); do
    [ -n "$(ls "$1/data/alloc")" ] || break
    ./norca system gc
    sleep 1
  done
  kill -INT $agent
  for try in $(seq 30); do kill -0 $agent 2>/dev/null || break; sleep 1; done
}

finish() {
  code=$?
  trap '' HUP INT TERM
  trap - EXIT
  while [ -n "$(processes)" ]; do
    stopped=yes
    kill -KILL $(processes) 2>/dev/null
    sleep 1
  done
  if [ -n "$stopped" ]; then echo "The run was stopped. Now the host is put back."; fi

  systemctl kill -s CONT libvirtd.service virtqemud.service 2>/dev/null
  if [ -e "$kept" ]; then
    if [ -n "$stopped" ] || ! cmp -s "$kept" "$config"; then
      cat "$kept" >"$config"
      systemctl reset-failed $on 2>/dev/null
      systemctl try-restart libvirtd.service virtqemud.service
    fi
    if cmp -s "$kept" "$config"; then rm "$kept"; else echo "$config could NOT be put back. The old file is $kept."; fi
  fi
  # A socket does not start beside its service, so then the service goes first.
  for unit in $on; do
    systemctl -q is-active $unit || { systemctl stop libvirtd.service virtqemud.service 2>/dev/null; break; }
  done
  systemctl reset-failed $on 2>/dev/null
  systemctl start $on
  # Of the units that were off, only a socket stays on by itself.
  for unit in $off; do case $unit in *.socket) systemctl -q is-active $unit && systemctl stop $unit ;; esac; done

  for dir in /var/lib/norca-t19-* /var/lib/libvirt/images/norca-t13-* /run/norca-t13-*; do
    [ "$dir" -nt settings ] || continue # of another run
    [ ! -d "$dir/data/alloc" ] || clean_with_agent "$dir"
    for name in $(virsh -q list --all --name); do
      virsh dumpxml "$name" | grep -q "$dir/" || continue
      id=$(virsh domuuid "$name")
      virsh destroy "$name"
      virsh undefine --nvram "$name"
      rm -f "/etc/apparmor.d/libvirt/libvirt-$id" "/etc/apparmor.d/libvirt/libvirt-$id.files" "/var/log/libvirt/qemu/$name".log*
    done
    for alloc in "$dir"/allocs/*; do
      [ -d "$alloc" ] || continue
      id=${alloc##*/}
      rm -rf "/run/norca/vm/$id" /run/norca/vm/qemu/norca-"$id"-*
      grep -l "$id" /run/norca/vm/network/*.json 2>/dev/null | while read -r card; do
        link=${card##*/}
        ip link del "${link%.json}"
        rm "$card"
      done
    done
    awk -v dir="$dir/" 'index($2, dir) == 1 {print $2}' /proc/mounts | sort -r | while read -r mount; do umount "$mount"; done
    rm -rf --one-file-system "$dir"
  done
  if [ -n "$stopped" ]; then
    for name in /run/netns/norca-t19-*; do [ ! -e "$name" ] || ip netns del "${name##*/}"; done
    for link in /sys/class/net/nt19*; do [ ! -e "$link" ] || ip link del "${link##*/}" 2>/dev/null; done
    iptables -D NOMAD-ADMIN -d 172.31.219.0/24 -o nt19br0 -j ACCEPT 2>/dev/null
    [ ! -d /sys/fs/cgroup/nt19.slice ] || find /sys/fs/cgroup/nt19.slice -depth -type d -exec rmdir {} \;
  fi
  echo "The way back is at its end. README.md says what stays."
  rm -rf "$here"
  exit $code
}

# The output goes to a file, so the tests and the way back do not end with the caller.
echo $$ >pid
: >log
tail -n +1 -f --pid=$$ log &
exec >>log 2>&1
stopped=''
trap 'stopped=yes; exit 130' HUP INT TERM
trap finish EXIT
[ "$NORCA_VM_TEST_CHANGE_CONFIG" != yes ] || cp -p "$config" "$kept" || exit 1

failed=0
for package in qemu hosttest; do
  "./$package.test" -test.v -test.timeout 120m -test.run "$1" &
  wait $!
  case $? in
  0) ;;
  1) failed=1 ;; # a test has failed
  *) stopped=yes; exit 1 ;; # somebody killed the program, or its time was over
  esac
done
exit $failed
