package redis

import (
	"context"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/config"
)

const (
	// dialTimeout is the client's own default, and the least AWS advises with TLS.
	// Requests for a node that is gone wait for it, and hold a pooled connection
	// that requests for healthy nodes then lack.
	dialTimeout = 5 * time.Second
	// startTimeout bounds the connection check at startup.
	startTimeout = 60 * time.Second
	// clusterReloadInterval is how often the client asks which node serves which
	// keys. It does not always ask again after a failed dial, so this bounds how
	// long it keeps calling a node that Redis has already replaced.
	clusterReloadInterval = 10 * time.Second
)

// Dependencies struct for redis provider
type Dependencies struct {
	Log *zerolog.Logger
}

// RedisClient is the interface for redis client & redis cluster client
type RedisClient interface {
	HMSet(ctx context.Context, key string, values ...interface{}) *redis.BoolCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	HDel(ctx context.Context, key string, fields ...string) *redis.IntCmd
	HMGet(ctx context.Context, key string, fields ...string) *redis.SliceCmd
	HSet(ctx context.Context, key string, values ...interface{}) *redis.IntCmd
	HGet(ctx context.Context, key, field string) *redis.StringCmd
	HGetAll(ctx context.Context, key string) *redis.MapStringStringCmd
	Set(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.StatusCmd
	SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.BoolCmd
	Get(ctx context.Context, key string) *redis.StringCmd
	Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd
	Keys(ctx context.Context, pattern string) *redis.StringSliceCmd
	Eval(ctx context.Context, script string, keys []string, args ...interface{}) *redis.Cmd
}

type provider struct {
	config       *config.Config
	dependencies *Dependencies

	ctx   context.Context
	store RedisClient
}

// Client returns the underlying Redis client
func (p *provider) Client() RedisClient {
	return p.store
}

// clusterOptions builds the options for a Redis Cluster from the comma-separated
// --redis-url: a full URL for the first node, then host:port for the others. The
// first URL's credentials and TLS setting (rediss://) apply to every node.
func clusterOptions(nodes []string) (*redis.ClusterOptions, error) {
	opt, err := redis.ParseURL(nodes[0])
	if err != nil {
		return nil, err
	}
	if opt.TLSConfig != nil {
		// ParseURL pins the first node's name. Left empty, each node's
		// certificate is checked against the address it is dialled at.
		opt.TLSConfig.ServerName = ""
	}
	return &redis.ClusterOptions{
		Addrs:       append([]string{opt.Addr}, nodes[1:]...),
		Username:    opt.Username,
		Password:    opt.Password,
		TLSConfig:   opt.TLSConfig,
		DialTimeout: dialTimeout,
		// One attempt: by default a dial that hangs is repeated five times before
		// the request can move on to the node that took over.
		DialerRetries:              1,
		ClusterStateReloadInterval: clusterReloadInterval,
	}, nil
}

// NewRedisProvider returns a new redis provider
func NewRedisProvider(cfg *config.Config, deps *Dependencies) (*provider, error) {
	redisURLHostPortsList := strings.Split(cfg.RedisURL, ",")
	if len(redisURLHostPortsList) > 1 {
		clusterOpt, err := clusterOptions(redisURLHostPortsList)
		if err != nil {
			deps.Log.Debug().Err(err).Msg("error parsing redis url")
			return nil, err
		}
		rdb := redis.NewClusterClient(clusterOpt)
		ctx := context.Background()
		// Bounded as a whole: retries across nodes otherwise add up,
		// and rediss:// against a plaintext cluster hangs until every one expires.
		pingCtx, cancel := context.WithTimeout(ctx, startTimeout)
		defer cancel()
		_, err = rdb.Ping(pingCtx).Result()
		if err != nil {
			deps.Log.Debug().Err(err).Msg("error connecting to redis")
			return nil, err
		}

		return &provider{
			config:       cfg,
			dependencies: deps,
			ctx:          ctx,
			store:        rdb,
		}, nil
	}

	opt, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		deps.Log.Debug().Err(err).Msg("error parsing redis url")
		return nil, err
	}
	opt.DialTimeout = dialTimeout
	rdb := redis.NewClient(opt)
	ctx := context.Background()
	_, err = rdb.Ping(ctx).Result()
	if err != nil {
		deps.Log.Debug().Err(err).Msg("error connecting to redis")
		return nil, err
	}
	return &provider{
		config:       cfg,
		dependencies: deps,
		ctx:          ctx,
		store:        rdb,
	}, nil
}
