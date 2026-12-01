package probe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

type publicResolver struct {
	servers []string
	dialer  Dialer
}

// NewResolver selects the probe resolver. Cluster uses the pod's resolver
// configuration with Go DNS unless the caller supplies a cluster resolver.
//
//nolint:ireturn // Resolver is the shared transport contract.
func NewResolver(
	mode string,
	publicServers []string,
	cluster Resolver,
) (Resolver, error) {
	switch mode {
	case "system":
		return net.DefaultResolver, nil
	case "cluster":
		if cluster == nil {
			cluster = &net.Resolver{PreferGo: true}
		}
		return cluster, nil
	case "", "public":
		if len(publicServers) == 0 {
			publicServers = []string{"1.1.1.1", "1.0.0.1"}
		}
		servers := make([]string, 0, len(publicServers))
		for _, address := range publicServers {
			server, err := dnsServer(address, "")
			if err != nil {
				return nil, err
			}
			servers = append(servers, server)
		}
		return &publicResolver{servers: servers, dialer: &net.Dialer{}}, nil
	default:
		return nil, errors.New("invalid probe resolver")
	}
}

func (r *publicResolver) LookupNetIP(
	ctx context.Context,
	network, host string,
) ([]netip.Addr, error) {
	switch network {
	case "ip4":
		return r.lookup(ctx, host, "A")
	case "ip6":
		return r.lookup(ctx, host, "AAAA")
	case "ip":
		type answer struct {
			addresses []netip.Addr
			err       error
		}
		v6 := make(chan answer, 1)
		go func() {
			addresses, err := r.lookup(ctx, host, "AAAA")
			v6 <- answer{addresses, err}
		}()
		addresses, err := r.lookup(ctx, host, "A")
		second := <-v6
		addresses = append(addresses, second.addresses...)
		if len(addresses) > 0 {
			return addresses, nil
		}
		return nil, errors.Join(err, second.err)
	default:
		return nil, errors.New("invalid resolver address family")
	}
}

func (r *publicResolver) lookup(
	ctx context.Context,
	host, recordType string,
) ([]netip.Addr, error) {
	q, err := newDNSQuestion(host, recordType)
	if err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Second)
	}
	for i, server := range r.servers {
		budget := time.Until(deadline) / time.Duration(len(r.servers)-i)
		child, cancel := context.WithTimeout(ctx, budget)
		response, exchangeErr := q.exchange(child, r.dialer, server, dnsTCP, nil)
		cancel()
		switch {
		case exchangeErr != nil:
			err = exchangeErr
		case response.Truncated:
			err = errInvalidDNS
		case response.RCode == 0:
			return response.Addresses(true), nil
		case response.RCode == 3: // NXDOMAIN is definitive.
			return nil, errDNSRCode
		default:
			err = errDNSRCode
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}
