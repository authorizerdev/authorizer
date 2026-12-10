package transport

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"github.com/authorizerdev/authorizer/internal/constants"
)

// A direct gRPC caller chooses every metadata key it sends, so the protocol an
// audit event records must come from the connection, not from metadata.
func TestDirectGRPCCallerCannotClaimRESTProtocol(t *testing.T) {
	md := metadata.Pairs("x-authorizer-transport", constants.ProtocolREST)
	ctx := metadata.NewIncomingContext(context.Background(), md)
	ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("203.0.113.9"), Port: 40000}})
	assert.Equal(t, constants.ProtocolGRPC, MetaFromGRPC(ctx).Protocol)
	assert.Equal(t, constants.ProtocolGRPC, Protocol(ctx))
}

// A bufconn peer that is not the REST gateway (the MCP bridge, or a test
// harness dialing bufconn directly) is not REST either, marker or not.
func TestNonGatewayBufconnPeerIsNotREST(t *testing.T) {
	md := metadata.Pairs("x-authorizer-transport", constants.ProtocolREST)
	ctx := metadata.NewIncomingContext(context.Background(), md)
	ctx = peer.NewContext(ctx, &peer.Peer{Addr: bufconnAddr{}})
	assert.Equal(t, constants.ProtocolGRPC, MetaFromGRPC(ctx).Protocol)
}

// No peer at all (a handler invoked outside a gRPC server) defaults to gRPC.
func TestProtocolWithoutPeerIsGRPC(t *testing.T) {
	assert.Equal(t, constants.ProtocolGRPC, Protocol(context.Background()))
}
