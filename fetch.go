package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ctxKey int

const extraHeadersKey ctxKey = 1

func withExtraHeaders(ctx context.Context, h map[string]string) context.Context {
	if len(h) == 0 {
		return ctx
	}
	return context.WithValue(ctx, extraHeadersKey, h)
}

func googleHost(host string) bool {
	host = strings.ToLower(host)
	return strings.HasSuffix(host, "google.com") || strings.HasSuffix(host, "googleusercontent.com") || strings.HasSuffix(host, "usercontent.google.com")
}

type headerTransport struct {
	base http.RoundTripper
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if extra, ok := r.Context().Value(extraHeadersKey).(map[string]string); ok && len(extra) > 0 && !googleHost(r.URL.Hostname()) {
		r = r.Clone(r.Context())
		for k, v := range extra {
			r.Header.Set(k, v)
		}
	}
	return t.base.RoundTrip(r)
}

var httpClient *http.Client

func initHTTP() {
	h := conf.HTTP
	httpClient = &http.Client{
		Transport: headerTransport{base: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				d := net.Dialer{Timeout: secs(h.DialTimeoutSec), KeepAlive: 30 * time.Second}
				if h.IPv4Only {
					network = "tcp4"
				}
				return d.DialContext(ctx, network, addr)
			},
			MaxIdleConns:          h.MaxIdleConns,
			MaxIdleConnsPerHost:   h.MaxIdlePerHost,
			IdleConnTimeout:       secs(h.IdleTimeoutSec),
			TLSHandshakeTimeout:   secs(h.TLSTimeoutSec),
			ResponseHeaderTimeout: secs(h.HeaderTimeoutSec),
		}},
	}
}

func doHTTP(ctx context.Context, method, rawURL string, body []byte, headers map[string]string, timeout time.Duration) (int, http.Header, []byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(cctx, method, rawURL, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, data, nil
}

func retry[T any](ctx context.Context, tries int, what string, fn func() (T, error)) (T, error) {
	var zero T
	var last error
	for i := 0; i < tries; i++ {
		v, err := fn()
		if err == nil {
			return v, nil
		}
		last = err
		logf("retry %s %d %v", what, i+1, err)
		wait := time.Duration(1<<uint(i)) * time.Second
		if max := secs(conf.HTTP.RetryMaxBackoffS); wait > max {
			wait = max
		}
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(wait):
		}
	}
	return zero, last
}

func fileURLPath(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return strings.TrimPrefix(u, "file://")
	}
	return p.Path
}

func fetchBytes(ctx context.Context, u string) ([]byte, error) {
	s, _, r, err := doHTTP(ctx, "GET", u, nil, map[string]string{"User-Agent": conf.HTTP.UserAgent}, secs(conf.HTTP.FetchTimeoutSec))
	if err != nil {
		return nil, err
	}
	if s != 200 {
		return nil, fmt.Errorf("fetch %s http %d", u, s)
	}
	return r, nil
}

func fetchText(ctx context.Context, u string) (string, error) {
	if strings.HasPrefix(u, "file://") {
		b, err := os.ReadFile(fileURLPath(u))
		return string(b), err
	}
	b, err := fetchBytes(ctx, u)
	return string(b), err
}

func rangeRead(ctx context.Context, uri string, a, b int64) ([]byte, error) {
	if strings.HasPrefix(uri, "file://") {
		f, err := os.Open(fileURLPath(uri))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		buf := make([]byte, b-a)
		n, err := f.ReadAt(buf, a)
		if err != nil && !(err == io.EOF && int64(n) == b-a) {
			return nil, err
		}
		return buf[:n], nil
	}
	return retry(ctx, conf.HTTP.RangeRetries, fmt.Sprintf("range_read %d", a), func() ([]byte, error) {
		s, _, r, err := doHTTP(ctx, "GET", uri, nil, map[string]string{
			"Range":      fmt.Sprintf("bytes=%d-%d", a, b-1),
			"User-Agent": conf.HTTP.UserAgent,
		}, secs(conf.HTTP.RangeTimeoutSec))
		if err != nil {
			return nil, err
		}
		if (s != 200 && s != 206) || int64(len(r)) != b-a {
			return nil, fmt.Errorf("range_read %d len %d want %d", s, len(r), b-a)
		}
		return r, nil
	})
}

var sizeCache sync.Map

func getSize(ctx context.Context, uri string) (int64, error) {
	if v, ok := sizeCache.Load(uri); ok {
		return v.(int64), nil
	}
	if strings.HasPrefix(uri, "file://") {
		st, err := os.Stat(fileURLPath(uri))
		if err != nil {
			return 0, err
		}
		return st.Size(), nil
	}
	size, err := retry(ctx, conf.HTTP.SizeRetries, "get_size", func() (int64, error) {
		s, h, r, err := doHTTP(ctx, "GET", uri, nil, map[string]string{"Range": "bytes=0-0", "User-Agent": conf.HTTP.UserAgent}, secs(conf.HTTP.SizeTimeoutSec))
		if err != nil {
			return 0, err
		}
		if s == 206 {
			cr := h.Get("Content-Range")
			if i := strings.LastIndex(cr, "/"); i >= 0 {
				if n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64); err == nil {
					return n, nil
				}
			}
		}
		if s == 200 {
			return int64(len(r)), nil
		}
		return 0, fmt.Errorf("get_size %s http %d", uri, s)
	})
	if err != nil {
		return 0, err
	}
	sizeCache.Store(uri, size)
	return size, nil
}

func resolveURL(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}
