package vip

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/mdlayher/arp"
	"github.com/mdlayher/packet"
)

// ErrServiceIPv4Probe identifies a Service address that cannot yet be activated.
var ErrServiceIPv4Probe = errors.New("Service IPv4 probe failed")

// checkServiceIPv4 probes before an absent address is installed on Ethernet.
// A competing sender may already own the address or be probing for it too.
func checkServiceIPv4(index int, ip net.IP) error {
	iface, err := net.InterfaceByIndex(index)
	if err != nil {
		return err
	}
	if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 || len(iface.HardwareAddr) != 6 {
		return fmt.Errorf("%s is not an active Ethernet broadcast interface", iface.Name)
	}
	target, ok := netip.AddrFromSlice(ip.To4())
	if !ok {
		return fmt.Errorf("invalid IPv4 target %v", ip)
	}
	conn, err := packet.Listen(iface, packet.Datagram, 0x0806, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	request, err := arp.NewPacket(arp.OperationRequest, iface.HardwareAddr, netip.IPv4Unspecified(), make(net.HardwareAddr, 6), target)
	if err != nil {
		return err
	}
	payload, err := request.MarshalBinary()
	if err != nil {
		return err
	}
	buf := make([]byte, 1500)
	broadcast := &packet.Addr{HardwareAddr: net.HardwareAddr{255, 255, 255, 255, 255, 255}}
	for range 3 {
		if err := conn.SetDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
			return err
		}
		if _, err := conn.WriteTo(payload, broadcast); err != nil {
			return err
		}
		for {
			n, _, err := conn.ReadFrom(buf)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}
			if err != nil {
				return err
			}
			var msg arp.Packet
			if msg.UnmarshalBinary(buf[:n]) != nil {
				continue
			}
			if competingProbe(&msg, iface.HardwareAddr, target) {
				return fmt.Errorf("%s claimed or probed by %s", target, msg.SenderHardwareAddr)
			}
		}
	}
	return nil
}

func competingProbe(msg *arp.Packet, own net.HardwareAddr, target netip.Addr) bool {
	if bytes.Equal(msg.SenderHardwareAddr, own) || msg.HardwareType != 1 || msg.ProtocolType != 0x0800 {
		return false
	}
	switch msg.Operation {
	case arp.OperationRequest:
		return msg.SenderIP == target || (msg.SenderIP.IsUnspecified() && msg.TargetIP == target)
	case arp.OperationReply:
		return msg.SenderIP == target
	}
	return false
}
