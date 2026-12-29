package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

type objectStore interface {
	put(key string, body []byte) error
	get(key string) ([]byte, error)
	list(prefix string) ([]storedObject, error)
	presignGet(key string, expire time.Duration) (string, error)
}

type storedObject struct {
	Key  string
	Size int64
}

var errObjectMissing = errors.New("object not found")

// Storage never borrows the CLI, HTTP operator or database grants. Resolve an
// absolute name once per connection; only literal loopback can be non-public.
func objectIPs(ctx context.Context, host string, lookup func(context.Context, string, string) ([]netip.Addr, error)) ([]netip.Addr, error) {
	ips, err := serviceIPs(ctx, host, lookup)
	if err != nil {
		return nil, err
	}
	if loopback(host) {
		return ips, nil
	}
	for _, ip := range ips {
		if !config.PublicAddress(ip) {
			return nil, errors.New("non-public object storage address")
		}
	}
	return ips, nil
}

var objectHTTP = &http.Client{
	Transport: &http.Transport{
		DisableCompression:  true, // archive and log bytes may themselves be gzip
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := objectIPs(ctx, host, net.DefaultResolver.LookupNetIP)
			if err != nil {
				return nil, err
			}
			return dialIPs(ctx, ips, port)
		},
	},
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func openObjectStore(cfg *config.ObjectStorage, limit int64) (objectStore, error) {
	limit = max(limit, 64<<20)
	switch cfg.Provider {
	case "gcs":
		return openGCS(cfg, limit)
	case "s3", "":
		store, err := openS3(cfg)
		if err != nil {
			return nil, err
		}
		store.maxGet = limit
		return store, nil
	default:
		return nil, errors.New("unknown object storage provider")
	}
}

func (s *server) openObjectStores(settings config.Settings) error {
	var err error
	if cfg := settings.Archive; cfg != nil {
		s.archiveStore, err = openObjectStore(cfg, s.archiveLimit())
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		s.archiveKind = cfg.Provider
		if s.archiveKind == "" {
			s.archiveKind = "s3"
		}
		s.archivePath = stripObjectPrefix(cfg.Path)
	}
	if cfg := settings.Logs; cfg != nil {
		s.logStore, err = openObjectStore(cfg, 0)
		if err != nil {
			return fmt.Errorf("log-server: %w", err)
		}
		s.logPath = stripObjectPrefix(cfg.Path)
		// Keep the original fingerprint for pre-HTTPS loopback S3 histories.
		if strings.HasPrefix(cfg.Endpoint, "https://") {
			s.logOrigin, s.logBucket = cfg.Provider+":"+cfg.Endpoint, cfg.Bucket
		}
		s.logDirect = cfg.DirectDownload
		s.logExpiration = cfg.Expiration
		if s.logExpiration == 0 {
			s.logExpiration = 10 * time.Minute
		}
	}
	s.settings.Archive, s.settings.Logs = nil, nil
	return nil
}
