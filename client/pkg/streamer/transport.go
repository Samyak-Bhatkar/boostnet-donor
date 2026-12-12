package streamer

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"boostnet-client/pkg/discovery"
	"golang.org/x/net/proxy"
)

// DonorPool abstracts active donor discovery for dynamic chunk scheduling and testing.
type DonorPool interface {
	GetActiveDonors() []*discovery.DonorNode
}

// ProbeResult caches origin media metadata needed for HTTP Range streaming.
type ProbeResult struct {
	TotalSize      int64
	SupportsRanges bool
	ContentType    string
}

// ChunkFetcher probes origins and fetches byte ranges via a specific donor node.
type ChunkFetcher interface {
	Probe(ctx context.Context, donor *discovery.DonorNode, mediaURL string) (ProbeResult, error)
	FetchRange(ctx context.Context, donor *discovery.DonorNode, mediaURL string, start, end int64) ([]byte, error)
}

var contentRangeTotalRe = regexp.MustCompile(`bytes\s+\d+-\d+/(\d+)`)

// SOCKS5Fetcher reuses BoostNet's authenticated donor SOCKS5 relay (:1080) with keep-alive pooling.
type SOCKS5Fetcher struct {
	authSecret   string
	allowPrivate bool
	mu           sync.Mutex
	clients      map[string]*http.Client
}

// NewSOCKS5Fetcher builds a ChunkFetcher that dials through each donor's SOCKS5 server.
func NewSOCKS5Fetcher(authSecret string, allowPrivate bool) *SOCKS5Fetcher {
	return &SOCKS5Fetcher{
		authSecret:   authSecret,
		allowPrivate: allowPrivate,
		clients:      make(map[string]*http.Client),
	}
}

func (f *SOCKS5Fetcher) clientForDonor(donor *discovery.DonorNode) *http.Client {
	key := "direct"
	if donor != nil && donor.IP != nil {
		key = fmt.Sprintf("%s|%s:%d", donor.ID, donor.IP.String(), donor.SocksPort)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.clients[key]; ok {
		return c
	}

	var dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	if donor == nil || donor.IP == nil {
		baseDialer := &net.Dialer{Timeout: 8 * time.Second}
		dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !f.allowPrivate {
				host, _, err := net.SplitHostPort(addr)
				if err == nil {
					if _, vErr := ValidateStreamURL(ctx, "http://"+host, false); vErr != nil {
						return nil, vErr
					}
				}
			}
			return baseDialer.DialContext(ctx, network, addr)
		}
	} else {
		socksAddr := fmt.Sprintf("%s:%d", donor.IP.String(), donor.SocksPort)
		pwd := f.authSecret
		if pwd == "" {
			pwd = "password"
		}
		socksDialer, sErr := proxy.SOCKS5("tcp", socksAddr, &proxy.Auth{
			User:     "boostnet",
			Password: pwd,
		}, proxy.Direct)
		dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if sErr != nil {
				return nil, sErr
			}
			if cd, ok := socksDialer.(proxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, addr)
			}
			type res struct {
				c   net.Conn
				err error
			}
			ch := make(chan res, 1)
			go func() {
				c, dErr := socksDialer.Dial(network, addr)
				ch <- res{c: c, err: dErr}
			}()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case r := <-ch:
				return r.c, r.err
			}
		}
	}

	c := &http.Client{
		Transport: &http.Transport{
			DialContext:         dialFn,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     45 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return fmt.Errorf("too many redirects")
			}
			if _, err := ValidateStreamURL(req.Context(), req.URL.String(), f.allowPrivate); err != nil {
				return err
			}
			if rng := via[0].Header.Get("Range"); rng != "" {
				req.Header.Set("Range", rng)
			}
			return nil
		},
	}
	f.clients[key] = c
	return c
}

// Close closes idle keep-alive connections cached across donor HTTP clients.
func (f *SOCKS5Fetcher) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.clients {
		c.CloseIdleConnections()
	}
}

// Probe determines file size, byte-range support, and MIME type via HEAD then Range: bytes=0-0.
func (f *SOCKS5Fetcher) Probe(ctx context.Context, donor *discovery.DonorNode, mediaURL string) (ProbeResult, error) {
	client := f.clientForDonor(donor)

	headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, mediaURL, nil)
	if err == nil {
		headReq.Header.Set("User-Agent", "Mozilla/5.0 BoostNet/2.0")
		if resp, err := client.Do(headReq); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 &&
				strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes") {
				return ProbeResult{
					TotalSize:      resp.ContentLength,
					SupportsRanges: true,
					ContentType:    normalizeMediaType(resp.Header.Get("Content-Type")),
				}, nil
			}
		}
	}

	rangeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return ProbeResult{}, err
	}
	rangeReq.Header.Set("User-Agent", "Mozilla/5.0 BoostNet/2.0")
	rangeReq.Header.Set("Range", "bytes=0-0")

	resp, err := client.Do(rangeReq)
	if err != nil {
		return ProbeResult{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	ct := normalizeMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		if match := contentRangeTotalRe.FindStringSubmatch(cr); len(match) > 1 {
			if total, pErr := strconv.ParseInt(match[1], 10, 64); pErr == nil && total > 0 {
				return ProbeResult{
					TotalSize:      total,
					SupportsRanges: true,
					ContentType:    ct,
				}, nil
			}
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return ProbeResult{
			TotalSize:      resp.ContentLength,
			SupportsRanges: false,
			ContentType:    ct,
		}, ErrOriginNoRanges
	}

	return ProbeResult{}, fmt.Errorf("origin probe returned HTTP %d", resp.StatusCode)
}

// FetchRange retrieves the exact inclusive byte span [start, end] from mediaURL through donor.
func (f *SOCKS5Fetcher) FetchRange(ctx context.Context, donor *discovery.DonorNode, mediaURL string, start, end int64) ([]byte, error) {
	client := f.clientForDonor(donor)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 BoostNet/2.0")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("unexpected status %d for bytes=%d-%d", resp.StatusCode, start, end)
	}

	expected := end - start + 1
	buf := make([]byte, 0, expected)
	tmp := make([]byte, 32*1024)
	for int64(len(buf)) < expected {
		n, rErr := resp.Body.Read(tmp)
		if n > 0 {
			remain := expected - int64(len(buf))
			if int64(n) > remain {
				n = int(remain)
			}
			buf = append(buf, tmp[:n]...)
		}
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			return nil, rErr
		}
	}
	if int64(len(buf)) != expected {
		return nil, fmt.Errorf("short range body: got %d bytes, expected %d", len(buf), expected)
	}
	return buf, nil
}

func normalizeMediaType(ct string) string {
	ct = strings.TrimSpace(ct)
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	if ct == "" {
		return "video/mp4"
	}
	return ct
}
