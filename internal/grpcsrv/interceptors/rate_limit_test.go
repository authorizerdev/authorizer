package interceptors

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/rate_limit"
)

type rlBufconnAddr struct{}

func (rlBufconnAddr) Network() string { return "bufconn" }
func (rlBufconnAddr) String() string  { return "bufconn" }

// fakeLimiter allows the first `budget` calls per key, or fails with err.
type fakeLimiter struct {
	budget int
	err    error
	calls  map[string]int
}

func (f *fakeLimiter) Allow(_ context.Context, ip string) (bool, error) {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[ip]++
	if f.err != nil {
		return false, f.err
	}
	return f.calls[ip] <= f.budget, nil
}

func (f *fakeLimiter) Close() error { return nil }

func tcpPeer(ip string) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}})
}

const rlMethod = "/authorizer.v1.AuthorizerService/ForgotPassword"

func callUnary(t *testing.T, u grpc.UnaryServerInterceptor, ctx context.Context, method string) (bool, error) {
	t.Helper()
	ran := false
	_, err := u(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
		ran = true
		return "ok", nil
	})
	return ran, err
}

func rlCfg(rps int, failClosed bool) *config.Config {
	return &config.Config{RateLimitRPS: rps, RateLimitBurst: 1, RateLimitFailClosed: failClosed}
}

func TestRateLimitRejectsOverBudgetWithResourceExhausted(t *testing.T) {
	log := zerolog.Nop()
	lim := &fakeLimiter{budget: 2}
	u := RateLimit(lim, rlCfg(1, false), &log)
	ctx := tcpPeer("198.51.100.7")
	for i := 0; i < 2; i++ {
		ran, err := callUnary(t, u, ctx, rlMethod)
		require.NoError(t, err)
		require.True(t, ran)
	}
	ran, err := callUnary(t, u, ctx, rlMethod)
	assert.False(t, ran)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Equal(t, 3, lim.calls["198.51.100.7"], "keyed on the peer IP without the port")
}

func TestRateLimitBucketsDifferentIPsIndependently(t *testing.T) {
	log := zerolog.Nop()
	lim := &fakeLimiter{budget: 1}
	u := RateLimit(lim, rlCfg(1, false), &log)
	_, err := callUnary(t, u, tcpPeer("198.51.100.1"), rlMethod)
	require.NoError(t, err)
	_, err = callUnary(t, u, tcpPeer("198.51.100.1"), rlMethod)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	_, err = callUnary(t, u, tcpPeer("198.51.100.2"), rlMethod)
	require.NoError(t, err, "a second IP has its own budget")
}

// Forwarded metadata from an untrusted peer must not choose the bucket.
func TestRateLimitIgnoresForwardedMetadataFromUntrustedPeer(t *testing.T) {
	log := zerolog.Nop()
	lim := &fakeLimiter{budget: 100}
	u := RateLimit(lim, rlCfg(1, false), &log)
	ctx := metadata.NewIncomingContext(tcpPeer("198.51.100.9"), metadata.Pairs("x-forwarded-for", "203.0.113.50"))
	_, err := callUnary(t, u, ctx, rlMethod)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"198.51.100.9": 1}, lim.calls)
}

func TestRateLimitDisabledLikeHTTP(t *testing.T) {
	log := zerolog.Nop()
	t.Run("rps_zero", func(t *testing.T) {
		lim := &fakeLimiter{budget: 0}
		u := RateLimit(lim, rlCfg(0, true), &log)
		ran, err := callUnary(t, u, tcpPeer("198.51.100.3"), rlMethod)
		require.NoError(t, err)
		assert.True(t, ran)
		assert.Empty(t, lim.calls)
	})
	t.Run("nil_provider", func(t *testing.T) {
		u := RateLimit(nil, rlCfg(1, true), &log)
		ran, err := callUnary(t, u, tcpPeer("198.51.100.3"), rlMethod)
		require.NoError(t, err)
		assert.True(t, ran)
	})
}

func TestRateLimitBackendErrorHonoursFailClosed(t *testing.T) {
	log := zerolog.Nop()
	boom := errors.New("redis down")
	t.Run("fail_open", func(t *testing.T) {
		u := RateLimit(&fakeLimiter{err: boom}, rlCfg(1, false), &log)
		ran, err := callUnary(t, u, tcpPeer("198.51.100.4"), rlMethod)
		require.NoError(t, err)
		assert.True(t, ran)
	})
	t.Run("fail_closed", func(t *testing.T) {
		u := RateLimit(&fakeLimiter{err: boom}, rlCfg(1, true), &log)
		ran, err := callUnary(t, u, tcpPeer("198.51.100.4"), rlMethod)
		assert.False(t, ran)
		assert.Equal(t, codes.Unavailable, status.Code(err))
	})
}

// The REST gateway and MCP bridge were already charged by the HTTP middleware.
func TestRateLimitExemptsInProcessCalls(t *testing.T) {
	log := zerolog.Nop()
	lim := &fakeLimiter{budget: 0}
	u := RateLimit(lim, rlCfg(1, true), &log)
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: rlBufconnAddr{}})
	for i := 0; i < 5; i++ {
		ran, err := callUnary(t, u, ctx, rlMethod)
		require.NoError(t, err)
		require.True(t, ran)
	}
	assert.Empty(t, lim.calls)
}

// Authenticated methods are never charged, so server-to-server callers that
// present a token or the admin secret are unaffected; only the methods Auth
// lets through without a credential are limited.
func TestRateLimitAppliesOnlyToNoCredentialMethods(t *testing.T) {
	log := zerolog.Nop()
	limited := []string{
		"/authorizer.v1.AuthorizerService/Login",
		"/authorizer.v1.AuthorizerService/Signup",
		"/authorizer.v1.AuthorizerService/ForgotPassword",
		"/authorizer.v1.AuthorizerService/MagicLinkLogin",
		"/authorizer.v1.AuthorizerAdminService/AdminLogin",
		"/authorizer.v1.AuthorizerService/Revoke",
	}
	notLimited := []string{
		// public, but annotated (authorizer.v1.rate_limit_exempt)
		"/authorizer.v1.AuthorizerService/ValidateJwtToken",
		"/authorizer.v1.AuthorizerService/ValidateSession",
		"/authorizer.v1.AuthorizerService/Meta",
		// not public
		"/authorizer.v1.AuthorizerService/Profile",
		"/authorizer.v1.AuthorizerService/CheckPermissions",
		"/authorizer.v1.AuthorizerService/Session",
		"/authorizer.v1.AuthorizerAdminService/AdminMeta",
		"/authorizer.v1.AuthorizerAdminService/Users",
		"/grpc.health.v1.Health/Check",
		"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
		"/unknown.Service/Method",
	}
	for _, m := range limited {
		lim := &fakeLimiter{budget: 0}
		u := RateLimit(lim, rlCfg(1, false), &log)
		ran, err := callUnary(t, u, tcpPeer("198.51.100.20"), m)
		assert.False(t, ran, m)
		assert.Equal(t, codes.ResourceExhausted, status.Code(err), m)
	}
	for _, m := range notLimited {
		lim := &fakeLimiter{budget: 0}
		u := RateLimit(lim, rlCfg(1, true), &log)
		ran, err := callUnary(t, u, tcpPeer("198.51.100.21"), m)
		require.NoError(t, err, m)
		assert.True(t, ran, m)
		assert.Empty(t, lim.calls, m)
	}
}

// The real in-memory provider, end to end through the interceptor.
func TestRateLimitWithInMemoryProvider(t *testing.T) {
	log := zerolog.Nop()
	cfg := &config.Config{RateLimitRPS: 1, RateLimitBurst: 2}
	p, err := rate_limit.New(cfg, &rate_limit.Dependencies{Log: &log})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	u := RateLimit(p, cfg, &log)
	limited := 0
	for i := 0; i < 10; i++ {
		if _, err := callUnary(t, u, tcpPeer("198.51.100.8"), rlMethod); status.Code(err) == codes.ResourceExhausted {
			limited++
		}
	}
	assert.GreaterOrEqual(t, limited, 7)
}

// The exemption is read from each method's descriptor: across both services a
// method is limited exactly when it needs no credential and does not carry
// (authorizer.v1.rate_limit_exempt). The exempt set is pinned so annotating
// another RPC is a deliberate, reviewed change.
func TestRateLimitExemptionComesFromDescriptor(t *testing.T) {
	exempt := map[string]bool{}
	for _, svc := range []string{"authorizer.v1.AuthorizerService", "authorizer.v1.AuthorizerAdminService"} {
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(svc))
		require.NoError(t, err)
		methods := d.(protoreflect.ServiceDescriptor).Methods()
		for i := 0; i < methods.Len(); i++ {
			m := methods.Get(i)
			full := "/" + svc + "/" + string(m.Name())
			annotated := proto.GetExtension(m.Options(), authorizerv1.E_RateLimitExempt).(bool)
			assert.Equal(t, annotated, isRateLimitExempt(m), full)
			assert.Equal(t, isNoCredentialMethod(m) && !annotated, isRateLimitedRPC(full), full)
			if annotated {
				exempt[string(m.Name())] = true
			}
		}
	}
	assert.Equal(t, map[string]bool{"ValidateJwtToken": true, "ValidateSession": true, "Meta": true}, exempt)
}

// A method is exempt only through the annotation: the same public method
// descriptor is not exempt without it and is exempt with it.
func TestRateLimitExemptionRequiresAnnotation(t *testing.T) {
	build := func(name string, exempt bool) protoreflect.MethodDescriptor {
		opts := &descriptorpb.MethodOptions{}
		proto.SetExtension(opts, authorizerv1.E_Public, true)
		if exempt {
			proto.SetExtension(opts, authorizerv1.E_RateLimitExempt, true)
		}
		fd, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
			Name:        proto.String(name + ".proto"),
			Package:     proto.String(name),
			Syntax:      proto.String("proto3"),
			MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("Msg")}},
			Service: []*descriptorpb.ServiceDescriptorProto{{
				Name: proto.String("S"),
				Method: []*descriptorpb.MethodDescriptorProto{{
					Name:       proto.String("M"),
					InputType:  proto.String("." + name + ".Msg"),
					OutputType: proto.String("." + name + ".Msg"),
					Options:    opts,
				}},
			}},
		}, protoregistry.GlobalFiles)
		require.NoError(t, err)
		return fd.Services().Get(0).Methods().Get(0)
	}
	assert.False(t, isRateLimitExempt(build("rltest_plain", false)))
	assert.True(t, isRateLimitExempt(build("rltest_exempt", true)))
}
