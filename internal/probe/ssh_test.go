package probe

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/zekihan/argus/internal/result"
)

//nolint:ireturn // The fixture creates a host key using the SSH signer API.
func testSSHSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestSSHProbe(t *testing.T) {
	listener := probeListener(t)
	signer, other := testSSHSigner(t), testSSHSigner(t)
	var authRequests atomic.Int32
	server := &ssh.ServerConfig{
		NoClientAuth: true,
		AuthLogCallback: func(ssh.ConnMetadata, string, error) {
			authRequests.Add(1)
		},
	}
	server.AddHostKey(signer)
	const host = "reviewed.example"
	hostIP, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	authority := net.JoinHostPort(host, port)
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	otherPort := strconv.Itoa(portNumber%65535 + 1)
	portPin := knownhosts.Line([]string{knownhosts.Normalize(authority)}, signer.PublicKey())
	otherAuthority := knownhosts.Line(
		[]string{"[" + host + "]:" + otherPort, host},
		other.PublicKey(),
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serveSSHFixture(conn, server)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	for _, tc := range []struct{ name, pins, want string }{
		{"match-port", otherAuthority + "\n" + portPin, result.OK},
		{"missing-port", otherAuthority, "host_key_unknown"},
		{"wrong-key", knownhosts.Line([]string{knownhosts.Normalize(authority)}, other.PublicKey()), "host_key_mismatch"},
		{"revoked", portPin + "\n@revoked " + portPin, "host_key_revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := writeProbeFile(t, "known_hosts", []byte(tc.pins+"\n"))
			p, err := NewSSH(
				SSHConfig{Address: authority, ConnectTo: hostIP, KnownHostsFile: file},
				nil,
				nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			attempt := Attempt{StartedAt: time.Now(), details: &Details{}}
			expectDimensions(
				t,
				p(t.Context(), attempt),
				map[string]string{dimHostKey: tc.want, dimLatency: result.NA},
			)
			timings := attempt.details.Timings
			if timings.ConnectMS == nil || timings.ResponseMS == nil ||
				timings.ResolveMS != nil || timings.TLSMS != nil {
				t.Fatalf("SSH timings: %+v", timings)
			}
		})
	}
	file := writeProbeFile(t, "known_hosts", []byte(portPin+"\n"))
	p, err := NewSSH(
		SSHConfig{Address: authority, ConnectTo: hostIP, KnownHostsFile: file},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	replaceProbeFile(t, file, []byte("ssh-fixture-private-input"))
	expectDimensions(
		t,
		executeProbe(t, p),
		map[string]string{dimHostKey: "known_hosts_unavailable"},
	)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	expectDimensions(
		t,
		executeProbe(t, p),
		map[string]string{dimHostKey: "known_hosts_unavailable"},
	)
	if authRequests.Load() != 0 {
		t.Fatalf("server received %d user authentication requests", authRequests.Load())
	}
}

func serveSSHFixture(wire net.Conn, config *ssh.ServerConfig) {
	defer wire.Close()
	_ = wire.SetDeadline(time.Now().Add(2 * time.Second))
	conn, _, _, err := ssh.NewServerConn(
		wire,
		config,
	)
	if err == nil {
		_ = conn.Close()
	}
}

func TestSSHHandshakeFailureIsSanitized(t *testing.T) {
	listener := probeListener(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err == nil {
			_, _ = conn.Write([]byte("SSH-2.0-secret-banner\r\n"))
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	address := listener.Addr().String()
	pins := knownhosts.Line([]string{knownhosts.Normalize(address)}, testSSHSigner(t).PublicKey())
	p, err := NewSSH(SSHConfig{
		Address: address, KnownHostsFile: writeProbeFile(t, "known_hosts", []byte(pins+"\n")),
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := executeProbe(t, p)[dimHostKey]
	if got != handshakeFailed && got != "reset" || strings.Contains(got, "secret") {
		t.Errorf("host key result = %s", got)
	}
}
