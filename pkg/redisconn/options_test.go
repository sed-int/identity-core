package redisconn

import (
	"crypto/tls"
	"testing"
)

func TestTLSConnectionKeepsCertificateVerification(t *testing.T) {
	opts, err := Options("ignored:6379", "rediss://default:secret@cache.example.com:6379/0")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Addr != "cache.example.com:6379" || opts.Username != "default" || opts.Password != "secret" {
		t.Fatal("URL connection settings were not used")
	}
	if opts.TLSConfig == nil || opts.TLSConfig.InsecureSkipVerify || opts.TLSConfig.MinVersion < tls.VersionTLS12 {
		t.Fatal("TLS must verify the server and require TLS 1.2 or newer")
	}
}

func TestLocalConnectionAndMalformedURL(t *testing.T) {
	opts, err := Options("localhost:6380", "")
	if err != nil || opts.Addr != "localhost:6380" || opts.TLSConfig != nil {
		t.Fatal("local configuration changed")
	}
	if _, err := Options("localhost:6380", "not-a-redis-url"); err == nil {
		t.Fatal("invalid URL accepted")
	}
}
