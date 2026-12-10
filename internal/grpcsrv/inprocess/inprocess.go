// Package inprocess identifies gRPC calls that never crossed the network.
//
// Two in-process bridges reach a gRPC server over google.golang.org/grpc/test/bufconn:
// the REST gateway (package gateway) and the MCP bridge (package mcp). Both are
// reached only through the HTTP router, so the HTTP middleware (rate limit,
// CORS, logging) has already run for them, and their bytes never leave the
// process.
//
// The answers here come from the connection, never from metadata. A remote
// client chooses every metadata key it sends, but it cannot make the server's
// transport report a bufconn peer, nor an address of a type only this package
// can construct.
package inprocess

import (
	"context"
	"net"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/test/bufconn"
)

// network is the Network() bufconn reports for both ends of its connections.
const network = "bufconn"

// IsInProcessAddr reports whether addr belongs to an in-process bufconn
// connection (REST gateway or MCP bridge) rather than a network peer.
func IsInProcessAddr(addr net.Addr) bool {
	return addr != nil && addr.Network() == network
}

// IsInProcess reports whether the call in ctx arrived over an in-process
// connection.
func IsInProcess(ctx context.Context) bool {
	p, ok := peer.FromContext(ctx)
	return ok && IsInProcessAddr(p.Addr)
}

// IsGateway reports whether the call in ctx arrived over the REST gateway's
// connection (see GatewayListener). Calls from the MCP bridge and from network
// clients report false.
func IsGateway(ctx context.Context) bool {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return false
	}
	_, gw := p.Addr.(gatewayAddr)
	return gw
}

// gatewayAddr is the peer address the gRPC server sees for a connection
// accepted by a GatewayListener. Unexported, so nothing outside this package
// can produce one. Network() stays "bufconn" so code that only asks "is this
// in-process?" treats the gateway like any other bufconn peer.
type gatewayAddr struct{}

func (gatewayAddr) Network() string { return network }
func (gatewayAddr) String() string  { return network }

// GatewayListener is the in-process listener the REST gateway serves the gRPC
// server on. Connections it accepts report a gatewayAddr as their remote
// address, which is how IsGateway recognises them.
type GatewayListener struct {
	*bufconn.Listener
}

// ListenGateway returns a GatewayListener with a buffer of size bytes.
func ListenGateway(size int) *GatewayListener {
	return &GatewayListener{Listener: bufconn.Listen(size)}
}

// Accept waits for the gateway to dial and returns the server end of the
// connection, labelled as a gateway connection.
func (l *GatewayListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return gatewayConn{Conn: c}, nil
}

type gatewayConn struct {
	net.Conn
}

func (gatewayConn) RemoteAddr() net.Addr { return gatewayAddr{} }

// ServerCredentials wraps a server's network transport credentials (TLS) so
// in-process connections skip the handshake.
//
// grpc.Creds applies to every listener a *grpc.Server serves, including the
// bufconn listeners of the REST gateway and the MCP bridge. Those bytes never
// leave the process, so encrypting them protects nothing, and making the
// gateway dial with TLS would mean trusting the operator's certificate for a
// name it may not carry. Every network connection still goes through tlsCreds.
func ServerCredentials(tlsCreds credentials.TransportCredentials) credentials.TransportCredentials {
	return serverCreds{TransportCredentials: tlsCreds}
}

type serverCreds struct {
	credentials.TransportCredentials
}

func (c serverCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	if IsInProcessAddr(conn.RemoteAddr()) {
		return conn, authInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.NoSecurity}}, nil
	}
	return c.TransportCredentials.ServerHandshake(conn)
}

func (c serverCreds) Clone() credentials.TransportCredentials {
	return serverCreds{TransportCredentials: c.TransportCredentials.Clone()}
}

// authInfo is reported for an in-process connection that skipped the handshake.
type authInfo struct {
	credentials.CommonAuthInfo
}

func (authInfo) AuthType() string { return "inprocess" }
