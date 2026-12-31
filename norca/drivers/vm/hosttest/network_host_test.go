// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux && vmhost

package hosttest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// direct makes a task one of a group with network.mode = "cni/lan", with IPv6 too.
func (v *vmTask) direct(t testing.TB, n int) {
	t.Helper()
	v.Mode = "cni/lan"
	address := benchNet6 + strconv.Itoa(10+n)
	inside := func(args ...string) {
		command(t, "ip", append([]string{"-n", filepath.Base(v.Namespace), "-6"}, args...)...)
	}
	inside("addr", "add", address+"/64", "dev", "eth0", "nodad")
	inside("route", "add", "default", "via", benchNet6+"1")
	v.Addresses = append(v.Addresses, address)
}

// listen counts the frames on a card of the host that begin with a MAC, or come from an address.
func listen(t testing.TB, card, mac, address string) (stop func() int) {
	t.Helper()
	link, err := net.InterfaceByName(card)
	must.NoError(t, err)
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(binary.NativeEndian.Uint16([]byte{0, 3})))
	must.NoError(t, err)
	must.NoError(t, unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: binary.NativeEndian.Uint16([]byte{0, 3}), Ifindex: link.Index}))
	must.NoError(t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 200000}))
	hw, err := net.ParseMAC(mac)
	must.NoError(t, err)
	ip := netip.MustParseAddr(address).AsSlice()
	done, result := make(chan struct{}), make(chan int, 1)
	go func() {
		defer unix.Close(fd)
		found := 0
		for buf := make([]byte, 4096); ; {
			select {
			case <-done:
				result <- found
				return
			default:
			}
			n, _, err := unix.Recvfrom(fd, buf, 0)
			if err != nil || n < 34 {
				continue
			}
			isARP := buf[12] == 8 && buf[13] == 6
			if bytes.Equal(buf[6:12], hw) || !isARP && bytes.Equal(buf[26:30], ip) || isARP && bytes.Equal(buf[28:32], ip) {
				found++
			}
		}
	}()
	return func() int { close(done); return <-result }
}

// wrongSender returns how many frames of the guest had a sender that is not its own.
func wrongSender(t *testing.T, namespace string) uint64 {
	t.Helper()
	network, err := os.Open(namespace)
	must.NoError(t, err)
	defer network.Close()
	rules, err := nftables.New(nftables.WithNetNSFd(int(network.Fd())))
	must.NoError(t, err)
	counter, err := rules.GetObject(&nftables.CounterObj{
		Table: &nftables.Table{Name: "norca_vm", Family: nftables.TableFamilyNetdev}, Name: "wrong_sender",
	})
	must.NoError(t, err)
	return counter.(*nftables.CounterObj).Packets
}

// A real guest gets its address and its default route by DHCP, and reaches the network. With
// another address or another MAC it gets nowhere.
func TestHost_NetworkOfCirros(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	for _, mode := range []string{"bridge", "cni/lan"} {
		v := b.task()
		address, via := "192.0.0.2", "192.0.0.1"
		if mode != "bridge" {
			v.direct(t, b.allocs)
			address, via = v.Addresses[0], benchGateway
		}
		p.start(v)
		out := v.ssh(t, "ip addr show dev eth0; ip route")
		t.Logf("%s:\n%s", mode, out)
		must.StrContains(t, out, address+"/")
		must.StrContains(t, out, "default via "+via)

		const foreignMAC, foreignAddress = "02:19:19:19:19:19", benchNet + "77"
		stop := listen(t, "nt19v"+strconv.Itoa(b.allocs), foreignMAC, foreignAddress)
		v.ssh(t, fmt.Sprintf(`cat >/tmp/try.sh <<'S'
old=$(cat /sys/class/net/eth0/address)
own=$(ip -4 -o addr show dev eth0 | sed 's/.*inet \([^ ]*\) .*/\1/')
killall -9 dhcpcd # it takes the address away when the link is down
try() { ping -c 3 -W 2 $2 %[1]s >/dev/null 2>&1 && echo $1=yes || echo $1=no; }
as() {
  ip link set eth0 down; ip link set eth0 address $1; ip link set eth0 up; sleep 1
  ip addr flush dev eth0; ip addr add $own dev eth0; ip route replace default via %[2]s
  ip route get %[1]s >/dev/null || echo "no way with $1"
}
try own
ip addr add %[3]s/32 dev eth0
try address "-I %[3]s"
ip addr del %[3]s/32 dev eth0
as %[4]s
try mac
as $old
try back
echo end
S
sudo sh -c "nohup sh /tmp/try.sh >/tmp/try 2>&1 &"`, benchGateway, via, foreignAddress, foreignMAC))
		await(t, "the guest has tried other senders", 2*time.Minute, func() (bool, any) {
			out, _ = sh(v.address(22), "cirros", "gocubsgo", "sudo cat /tmp/try")
			return strings.Contains(out, "end"), out
		})
		t.Logf("%s: %q", mode, out)
		must.StrContains(t, out, "own=yes")
		must.StrContains(t, out, "address=no")
		must.StrContains(t, out, "mac=no")
		must.StrContains(t, out, "back=yes")
		must.StrNotContains(t, out, "no way")
		// The guest did send such frames, and it was the filter that took them.
		must.Greater(t, 5, wrongSender(t, v.Namespace))
		must.Zero(t, stop(), must.Sprint("frames with a foreign sender on the host"))
		p.end(v)
	}
}

// After a restart of the agent the guest gets its answers again within 2 seconds.
func TestHost_CardAfterARestart(t *testing.T) {
	b := onlyCirros(t)
	p := b.process()
	v := b.task()
	state := p.start(v)
	v.ssh(t, `cat >/tmp/ask.sh <<'S'
while :; do
  if `+askDHCP+` >/dev/null; then a=yes; else a=no; fi
  echo "$(cut -d' ' -f1 /proc/uptime) $a" >>/tmp/asked
  sleep 0.2
done
S
sudo sh -c "nohup sh /tmp/ask.sh >/dev/null 2>&1 &"`)
	for range 3 {
		time.Sleep(3 * time.Second)
		p.kill()
		time.Sleep(3 * time.Second)
		p = b.process()
		begin := time.Now()
		p.recover(v, state)
		recovered := time.Since(begin)
		// Without the driver nobody answers, but the frames pass, so ssh works all the time.
		now, err := strconv.ParseFloat(strings.Fields(v.ssh(t, "cat /proc/uptime"))[0], 64)
		must.NoError(t, err)
		took := time.Since(begin).Seconds()
		t.Logf("RecoverTask took %v", recovered)
		time.Sleep(5 * time.Second)
		served := -1.0
		hadNone := false
		for _, line := range strings.Split(strings.TrimSpace(v.ssh(t, "sudo cat /tmp/asked")), "\n") {
			var at float64
			var a string
			_, err := fmt.Sscan(line, &at, &a)
			must.NoError(t, err)
			if a == "no" {
				hadNone, served = true, -1
			} else if hadNone && served < 0 {
				served = at
			}
		}
		must.Positive(t, served, must.Sprint("no answer in 5 seconds"))
		t.Logf("answered %.2f s after the begin of RecoverTask, by the log of the guest (now is %.2f there, %.2f here): %q",
			served-now+took, now, took, strings.Split(v.ssh(t, "sudo tail -n 26 /tmp/asked | head -n 8"), "\n"))
		must.LessEq(t, 3.5, served-now+took) // 2 s of the driver, and a question without an answer takes 1 s
	}
}

// What a cloud image makes of the settings of the card: the program for the network differs.
func TestHost_NetworkOfACloudImage(t *testing.T) {
	b := newBench(t, map[string]string{"cloud.qcow2": needs(t, agentImageVariable)})
	p := b.process()
	for _, mode := range []string{"bridge", "cni/lan"} {
		v := b.cloud("")
		address, via := "192.0.0.2", "192.0.0.1"
		if mode != "bridge" {
			v.direct(t, b.allocs)
			address, via = v.Addresses[0], benchGateway
		}
		p.start(v)
		out := v.inCloud(t, "ip addr show; ip route; ip -6 route; cat /etc/resolv.conf; systemctl is-active NetworkManager systemd-networkd networking; "+
			"grep -rs . /etc/netplan /etc/NetworkManager/system-connections /etc/network/interfaces.d /etc/sysconfig/network-scripts | grep -v \"^[^:]*:#\"; "+
			"ip -d link show main")
		t.Logf("%s:\n%s", mode, out)
		must.StrContains(t, out, address+"/")
		must.StrContains(t, out, "default via "+via)
		must.StrContains(t, v.inCloud(t, "hostname"), fmt.Sprintf("host-test-%d", b.allocs))
		must.StrContains(t, v.inCloud(t, "ping -c 2 -W 2 "+benchGateway+" >/dev/null && echo reached"), "reached")
		if mode != "bridge" {
			must.StrContains(t, out, v.Addresses[1])
			must.StrContains(t, v.inCloud(t, "ping -6 -c 3 -W 2 "+benchNet6+"1 >/dev/null && echo reached || echo no-way"), "reached")
			// The address of the link has to come from the MAC, or its frames do not pass.
			mac, err := net.ParseMAC(strings.TrimSpace(v.inCloud(t, "cat /sys/class/net/main/address")))
			must.NoError(t, err)
			must.StrContains(t, out, linkLocal(mac)+"/64")
		}
		p.end(v)
	}
}

func linkLocal(mac net.HardwareAddr) string {
	ip := [16]byte{0xfe, 0x80, 8: mac[0] ^ 2, 9: mac[1], 10: mac[2], 11: 0xff, 12: 0xfe, 13: mac[3], 14: mac[4], 15: mac[5]}
	return netip.AddrFrom16(ip).String()
}

// The pool is on a file system of its own. A wrong one is mounted over it, and then the pool
// moves for good, as an operator does it.
func TestHost_PoolMoved(t *testing.T) {
	b := onlyCirros(t)
	fs := func(name string) string {
		file := filepath.Join(b.dir, name)
		command(t, "truncate", "-s", "3G", file)
		command(t, "mkfs.ext4", "-q", file)
		return file
	}
	mount := func(file string) {
		command(t, "mount", "-o", "loop", file, b.with.Pool)
		must.NoError(t, os.Chmod(b.with.Pool, 0o711))
	}
	t.Cleanup(func() {
		for exec.Command("mountpoint", "-q", b.with.Pool).Run() == nil {
			command(t, "umount", b.with.Pool)
		}
	})
	unhealthy := func(p *process) string {
		_, err := p.do(&order{Do: "healthy", Timeout: 20 * time.Second})
		must.Error(t, err)
		return err.Error()
	}
	works := func(p *process) {
		p.must(&order{Do: "healthy", Timeout: time.Minute})
		v := b.task()
		p.start(v)
		must.Positive(t, qemuOf(t, v.AllocID))
		p.end(v)
	}
	right, wrong, next := fs("right.img"), fs("wrong.img"), fs("next.img")

	mount(right)
	p := b.process()
	works(p)
	keeps := filepath.Join(b.with.Pool, "vms", "norca-"+uuid.Generate()+"-vm")
	p.kill()
	must.NoError(t, os.Mkdir(keeps, 0o711))
	command(t, "umount", b.with.Pool)

	// Case A: it is only not mounted. The pool comes back without a restart.
	p = newProcess(t, b.with, "SSL_CERT_FILE="+b.images.ca)
	t.Logf("not mounted: %s", unhealthy(p))
	mount(right)
	works(p)
	p.kill()

	// Case C: the wrong file system is mounted over it. What the agent makes of it is in the log.
	mount(wrong)
	p = newProcess(t, b.with, "SSL_CERT_FILE="+b.images.ca)
	a, err := p.do(&order{Do: "healthy", Timeout: 20 * time.Second})
	t.Logf("the wrong one over it: %q %v", a.Text, err)
	p.kill()
	command(t, "umount", b.with.Pool)
	command(t, "mountpoint", b.with.Pool)
	p = b.process()
	works(p)
	must.DirExists(t, filepath.Dir(keeps))
	p.kill()

	// Case D: it moves to another file system for good.
	command(t, "umount", b.with.Pool)
	mount(next)
	p = b.process()
	works(p)
	p.kill()
}
