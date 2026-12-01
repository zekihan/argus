package probe

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/zekihan/argus/internal/result"
)

const dimHostKey = "host_key"

var errHostKeyVerified = errors.New("probe host key verified")

type SSHConfig struct {
	Address        string // host:port, or a bare host or IP for port 22.
	KnownHostsFile string
	IPFamily       string
	ConnectTo      string
	MaxLatencyMs   int
}

func NewSSH(config SSHConfig, resolver Resolver, dialer Dialer) (Probe, error) {
	if config.KnownHostsFile == "" || !validLatencyLimit(config.MaxLatencyMs) {
		return nil, errors.New("invalid SSH probe options")
	}
	address := config.Address
	if _, _, err := net.SplitHostPort(address); err != nil {
		if address != "" && !strings.ContainsAny(address, ":[]") || literalHost(address) {
			address = net.JoinHostPort(address, "22")
		}
	}
	target, err := networkTarget(address, config.IPFamily, config.ConnectTo, resolver, dialer)
	if err != nil {
		return nil, err
	}
	if _, err := loadKnownHosts(config.KnownHostsFile); err != nil {
		return nil, err
	}
	return func(ctx context.Context, attempt Attempt) map[string]string {
		values := dimensions(dimResolve, dimConnect, dimHostKey, dimLatency)
		known, err := loadKnownHosts(config.KnownHostsFile)
		if err != nil {
			values[dimHostKey] = "known_hosts_unavailable"
			return values
		}
		conn, err := openTarget(ctx, attempt, target, values)
		if err != nil {
			return values
		}
		defer func() { _ = conn.Close() }()
		start := attempt.now()
		values[dimHostKey] = sshKeyExchange(ctx, conn, address, known)
		attempt.recordPhase(phaseResponse, start)
		if values[dimHostKey] == result.OK {
			latency(attempt, config.MaxLatencyMs, values)
		}
		return values
	}, nil
}

func loadKnownHosts(file string) (ssh.HostKeyCallback, error) {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("SSH known_hosts must be a nonempty regular file")
	}
	known, err := knownhosts.New(file)
	if err != nil {
		return nil, errors.New("SSH known_hosts cannot be read or parsed")
	}
	return known, nil
}

func sshKeyExchange(
	ctx context.Context,
	conn net.Conn,
	address string,
	known ssh.HostKeyCallback,
) string {
	stop, err := bindConn(ctx, conn)
	if err != nil {
		return failureCode(ctx, err, handshakeFailed)
	}
	defer stop()
	callback := func(host string, remote net.Addr, key ssh.PublicKey) error {
		if err := known(host, remote, key); err != nil {
			return err
		}
		// Abort key exchange before the SSH client requests the userauth service.
		return errHostKeyVerified
	}
	config := &ssh.ClientConfig{
		HostKeyCallback:   callback,
		HostKeyAlgorithms: pinnedAlgorithms(known, address, conn.RemoteAddr()),
	}
	_, _, _, err = ssh.NewClientConn( //nolint:dogsled // The callback prevents a client connection.
		conn,
		address,
		config,
	)
	var revoked *knownhosts.RevokedError
	var keyErr *knownhosts.KeyError
	switch {
	case errors.Is(err, errHostKeyVerified):
		return result.OK
	case errors.As(err, &revoked):
		return "host_key_revoked"
	case errors.As(err, &keyErr):
		if len(keyErr.Want) == 0 {
			return "host_key_unknown"
		}
		return "host_key_mismatch"
	default:
		return failureCode(ctx, err, handshakeFailed)
	}
}

func pinnedAlgorithms(known ssh.HostKeyCallback, address string, remote net.Addr) []string {
	var keys *knownhosts.KeyError
	if err := known(address, remote, lookupKey{}); !errors.As(err, &keys) {
		return nil
	}
	var algorithms []string
	for _, candidate := range keys.Want {
		kind := candidate.Key.Type()
		if kind == ssh.KeyAlgoRSA {
			algorithms = append(algorithms, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		} else if !slices.Contains(algorithms, kind) {
			algorithms = append(algorithms, kind)
		}
	}
	return algorithms
}

// lookupKey elicits the expected keys without matching any pin.
type lookupKey struct{}

func (lookupKey) Type() string                        { return "argus-host-key-lookup" }
func (lookupKey) Marshal() []byte                     { return []byte("argus-host-key-lookup") }
func (lookupKey) Verify([]byte, *ssh.Signature) error { return errors.New("not a host key") }
