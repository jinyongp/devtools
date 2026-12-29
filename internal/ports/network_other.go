//go:build !darwin && !windows

package ports

import (
	"context"
	"net"
)

func availabilityProbeAddresses(_ int) ([]probeAddress, error) {
	return []probeAddress{{"tcp4", "0.0.0.0"}, {"tcp6", "::"}}, nil
}

func listenAvailability(target probeAddress, port string) (net.Listener, error) {
	return net.Listen(target.network, net.JoinHostPort(target.host, port))
}

// ListenTCP uses the platform's normal listener policy.
func ListenTCP(ctx context.Context, network, address string) (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(ctx, network, address)
}
