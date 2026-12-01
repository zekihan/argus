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

const (
	dnsHedgeDelay  = 500 * time.Millisecond
	maxDNSAttempts = 2 // Per record type.
)

type lookupAnswer struct {
	server     int
	addresses  []netip.Addr
	err        error
	definitive bool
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
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	deadline, _ := ctx.Deadline()
	answers := make(chan lookupAnswer, maxDNSAttempts)
	launch := func(index int) {
		// Leave time for later servers if all current attempts stall.
		waves := (len(r.servers) - index + maxDNSAttempts - 1) / maxDNSAttempts
		budget := time.Until(deadline) / time.Duration(waves)
		go func() {
			child, stop := context.WithTimeout(ctx, budget)
			defer stop()
			answers <- r.queryServer(child, q, index)
		}()
	}

	launch(0)
	timer := time.NewTimer(dnsHedgeDelay)
	defer timer.Stop()
	for next, active := 1, 1; active != 0; {
		var hedge <-chan time.Time
		if next < len(r.servers) && active < maxDNSAttempts {
			hedge = timer.C
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-hedge:
			launch(next)
			next++
			active++
		case answer := <-answers:
			// Stalled exchanges end with whatever their transport reports
			// (EOF, a closed connection, a read timeout); once the lookup's
			// own deadline has passed, every such ending is a timeout.
			if !time.Now().Before(deadline) {
				return nil, context.DeadlineExceeded
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if answer.definitive {
				return answer.addresses, answer.err
			}
			if answer.server == len(r.servers)-1 {
				err = answer.err
			}
			active--
			if next < len(r.servers) {
				launch(next)
				next++
				active++
				timer.Reset(dnsHedgeDelay)
			}
		}
	}
	return nil, err
}

func (r *publicResolver) queryServer(ctx context.Context, q dnsQuestion, index int) lookupAnswer {
	response, err := q.exchange(ctx, r.dialer, r.servers[index], dnsTCP, nil)
	answer := lookupAnswer{server: index, err: err}
	if err != nil {
		return answer
	}
	switch {
	case response.Truncated:
		answer.err = errInvalidDNS
	case response.RCode == 0:
		answer.addresses, answer.definitive = response.Addresses(true), true
	default:
		answer.err = errDNSRCode
		answer.definitive = response.RCode == 3 // NXDOMAIN is definitive.
	}
	return answer
}
