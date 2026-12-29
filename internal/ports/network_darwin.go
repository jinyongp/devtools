//go:build darwin

package ports

import (
	"context"
	"net"
	"os"
	"strconv"
	"syscall"
)

func availabilityProbeAddresses(port int) ([]probeAddress, error) {
	targets := []probeAddress{{"tcp4", "0.0.0.0"}, {"tcp6", "::"}}
	if port < 1024 {
		return targets, nil
	}
	local, err := localProbeAddresses()
	if err != nil {
		return nil, err
	}
	return append(targets, local...), nil
}

// Darwin permits unprivileged low-port wildcard binds, but address-specific
// low-port binds require privilege. Disable SO_REUSEADDR on the wildcard probe
// so an existing specific listener still makes the globally reserved port busy.
func listenAvailability(target probeAddress, port string) (net.Listener, error) {
	number, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	if number >= 1024 {
		return net.Listen(target.network, net.JoinHostPort(target.host, port))
	}
	return listenExclusiveAvailability(target, port)
}

func listenExclusiveAvailability(target probeAddress, port string) (net.Listener, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		if err := raw.Control(func(fd uintptr) {
			optionErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 0)
		}); err != nil {
			return err
		}
		return optionErr
	}}
	return config.Listen(context.Background(), target.network, net.JoinHostPort(target.host, port))
}

// High-port probes retain Darwin's address-specific checks and reuse behavior.
func localProbeAddresses() ([]probeAddress, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var targets []probeAddress
	seen := map[probeAddress]bool{}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err != nil || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			target := probeAddress{"tcp6", ip.String()}
			if ip.To4() != nil {
				target.network = "tcp4"
			} else if ip.IsLinkLocalUnicast() {
				target.host += "%" + iface.Name
			}
			if !seen[target] {
				seen[target] = true
				targets = append(targets, target)
			}
		}
	}
	return targets, nil
}

// ListenTCP refuses a wildcard address that another program already serves.
// Darwin would open it next to an IPv4 wildcard or loopback listener, which
// keeps receiving the requests while this one looks ready.
func ListenTCP(ctx context.Context, network, address string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(address)
	if ip := net.ParseIP(host); err == nil && port != "0" && (host == "" || ip != nil && ip.IsUnspecified()) && servedElsewhere(ctx, port) {
		return nil, &net.OpError{Op: "listen", Net: network, Err: os.NewSyscallError("bind", syscall.EADDRINUSE)}
	}
	return (&net.ListenConfig{}).Listen(ctx, network, address)
}

// servedElsewhere requires an answer as well as an occupied port: connections
// that a stopped listener leaves behind also occupy it for a while.
func servedElsewhere(ctx context.Context, port string) bool {
	number, err := strconv.Atoi(port)
	if err != nil {
		return false
	}
	for _, target := range []probeAddress{{"tcp4", "0.0.0.0"}, {"tcp6", "::"}} {
		probe, err := listenExclusiveAvailability(target, port)
		if err == nil {
			probe.Close()
		} else if BindAddressInUse(err) {
			return Reachable(ctx, number)
		}
	}
	return false
}
