// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"encoding/binary"
	"os"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// requestFilter leaves only what goes to the port of a DHCP server. The kernel runs it,
// so the traffic of a guest costs the client nothing.
var requestFilter = []unix.SockFilter{
	{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: 12}, // type of the frame
	{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 8, K: etherIPv4},
	{Code: unix.BPF_LD | unix.BPF_B | unix.BPF_ABS, K: etherLen + 9}, // protocol
	{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 6, K: protoUDP},
	{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: etherLen + 6}, // fragment
	{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, Jt: 4, K: 0x3fff},
	{Code: unix.BPF_LDX | unix.BPF_B | unix.BPF_MSH, K: etherLen},    // length of the IP header
	{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_IND, K: etherLen + 2}, // port
	{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jf: 1, K: serverPort},
	{Code: unix.BPF_RET | unix.BPF_K, K: maxRequest},
	{Code: unix.BPF_RET | unix.BPF_K, K: 0},
}

// openPacketSocket returns a socket for the requests at an interface of the network of
// this thread. Each Read is a frame, and each Write one too. It sees a frame before all
// rules, so no rule has to let DHCP pass.
func openPacketSocket(link netlink.Link) (*os.File, error) {
	// Without a protocol it gets nothing until the filter is there.
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	fail := func(call string, err error) (*os.File, error) {
		unix.Close(fd)
		return nil, os.NewSyscallError(call, err)
	}
	program := &unix.SockFprog{Len: uint16(len(requestFilter)), Filter: &requestFilter[0]}
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, program); err != nil {
		return fail("attach a filter", err)
	}
	// Not what the namespace sends itself.
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1); err != nil {
		return fail("ignore outgoing frames", err)
	}
	// All protocols: only so it comes before the rules at the interface.
	err = unix.Bind(fd, &unix.SockaddrLinklayer{
		Protocol: binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, unix.ETH_P_ALL)),
		Ifindex:  link.Attrs().Index,
	})
	if err != nil {
		return fail("bind", err)
	}
	return os.NewFile(uintptr(fd), "dhcp-"+link.Attrs().Name), nil
}

// serve begins to answer the requests of the guest, in the place of an earlier server.
func (k *card) serve() error {
	l, left := newLease(k.guest, gatewayMAC, guestAddr, gatewayAddr.Addr(), k.mtu, k.config)
	if len(left) > 0 {
		k.log.Warn("a VM does not get all settings of its network by DHCP", "vm", k.config.ID, "missing", left)
	}
	if old, ok := k.servers[k.tap]; ok {
		old.close()
		delete(k.servers, k.tap)
	}
	return k.inside(func(h *netlink.Handle) error {
		link, err := h.LinkByName(guestInterface)
		if err != nil {
			return err
		}
		conn, err := openPacketSocket(link)
		if err != nil {
			return err
		}
		k.servers[k.tap] = serve(k.log.With("vm", k.config.ID), conn, l)
		return nil
	})
}
