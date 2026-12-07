// Package transport builds the mutual TLS 1.3 configurations and gRPC
// connections the controller and daemon use. Trust comes only from pins:
// certificates are self-signed and never chain-validated.
package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"

	"github.com/darchambault/workfarm/internal/identity"
)

// MaxMessage bounds a single gRPC message. Manifests of large projects run
// to tens of megabytes; blobs travel in small chunks regardless.
const MaxMessage = 512 << 20

// ErrUnknownPeer is returned when a handshake meets an unpinned certificate.
var ErrUnknownPeer = errors.New("unknown peer: certificate is not paired")

// ServerTLS is the daemon's configuration. allow decides, during the
// handshake, whether a client certificate may proceed; a refused peer is
// dropped before any request is read.
func ServerTLS(id *identity.Identity, allow func(fp string) bool) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{id.Cert},
		ClientAuth:   tls.RequireAnyClientCert,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return ErrUnknownPeer
			}
			if !allow(identity.Fingerprint(raw[0])) {
				return ErrUnknownPeer
			}
			return nil
		},
	}
}

// ClientTLS is the controller's configuration. With a pinned fingerprint the
// daemon must present exactly that certificate; with an empty one (pairing)
// any certificate is accepted and reported through seen.
func ClientTLS(id *identity.Identity, pinned string, seen func(fp string)) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{id.Cert},
		// Chain validation is replaced by the pin check below.
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return ErrUnknownPeer
			}
			fp := identity.Fingerprint(raw[0])
			if seen != nil {
				seen(fp)
			}
			if pinned != "" && !strings.EqualFold(fp, pinned) {
				return fmt.Errorf("worker presented certificate %s, but %s is pinned: re-pair if the worker was reinstalled",
					identity.Short(fp), identity.Short(pinned))
			}
			return nil
		},
	}
}

// Dial opens a client connection. gRPC connects lazily; callers see
// handshake failures on their first call.
func Dial(address string, cfg *tls.Config) (*grpc.ClientConn, error) {
	return grpc.NewClient(address,
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxMessage), grpc.MaxCallSendMsgSize(MaxMessage)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 20 * time.Second}),
	)
}

// ServerOptions are the options every daemon server uses.
func ServerOptions(cfg *tls.Config, opts ...grpc.ServerOption) []grpc.ServerOption {
	return append([]grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(cfg)),
		grpc.MaxRecvMsgSize(MaxMessage),
		grpc.MaxSendMsgSize(MaxMessage),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	}, opts...)
}

// PeerFingerprint is the fingerprint of the client certificate on ctx.
func PeerFingerprint(ctx context.Context) (string, bool) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", false
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 {
		return "", false
	}
	return identity.Fingerprint(info.State.PeerCertificates[0].Raw), true
}

// PeerAddr is the remote address on ctx, for logs.
func PeerAddr(ctx context.Context) string {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		return p.Addr.String()
	}
	return "?"
}
