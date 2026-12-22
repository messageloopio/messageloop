package redisbroker

import "github.com/redis/go-redis/v9"

func newRedisClient(opts *Options) redis.UniversalClient {
	if opts.Cluster {
		addrs := opts.Addrs
		if len(addrs) == 0 && opts.Addr != "" {
			addrs = []string{opts.Addr}
		}
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:        addrs,
			Password:     opts.Password,
			PoolSize:     opts.PoolSize,
			MinIdleConns: opts.MinIdleConns,
			MaxRetries:   opts.MaxRetries,
			DialTimeout:  opts.DialTimeout,
			ReadTimeout:  opts.ReadTimeout,
			WriteTimeout: opts.WriteTimeout,
		})
	}
	return redis.NewClient(&redis.Options{
		Addr:         opts.Addr,
		Password:     opts.Password,
		DB:           opts.DB,
		PoolSize:     opts.PoolSize,
		MinIdleConns: opts.MinIdleConns,
		MaxRetries:   opts.MaxRetries,
		DialTimeout:  opts.DialTimeout,
		ReadTimeout:  opts.ReadTimeout,
		WriteTimeout: opts.WriteTimeout,
	})
}
