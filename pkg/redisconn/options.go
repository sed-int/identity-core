// Package redisconn supports local Redis addresses and authenticated TLS URLs.
package redisconn

import (
	"crypto/tls"
	"github.com/redis/go-redis/v9"
)

func Options(addr, rawURL string) (*redis.Options, error) {
	if rawURL == "" {
		return &redis.Options{Addr: addr}, nil
	}
	opts, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, err
	}
	if opts.TLSConfig != nil {
		opts.TLSConfig.MinVersion = tls.VersionTLS12
	}
	return opts, nil
}
