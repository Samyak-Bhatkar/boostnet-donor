package streamer

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// ValidateStreamURL enforces http/https scheme, blocks YouTube/IP-locked domains,
// and performs SSRF filtering against loopback, private, link-local, CGNAT, and multicast ranges.
func ValidateStreamURL(ctx context.Context, rawURL string, allowPrivate bool) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, ErrInvalidStreamURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%w: malformed URL", ErrInvalidStreamURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidStreamURL, u.Scheme)
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return nil, fmt.Errorf("%w: empty hostname", ErrInvalidStreamURL)
	}

	if isBlockedStreamingHost(host) {
		return nil, ErrBlockedMediaDomain
	}

	if !allowPrivate {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
			return nil, fmt.Errorf("%w: %s", ErrSSRFBlocked, host)
		}
		if ip := net.ParseIP(host); ip != nil {
			if isDisallowedIP(ip) {
				return nil, fmt.Errorf("%w: %s", ErrSSRFBlocked, ip.String())
			}
			return u, nil
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err == nil {
			for _, ip := range ips {
				if isDisallowedIP(ip) {
					return nil, fmt.Errorf("%w: %s resolves to %s", ErrSSRFBlocked, host, ip.String())
				}
			}
		}
	}

	return u, nil
}

func isBlockedStreamingHost(host string) bool {
	blockedSuffixes := []string{
		"youtube.com",
		"youtu.be",
		"googlevideo.com",
		"ytimg.com",
		"youtubei.googleapis.com",
		"netflix.com",
		"nflxvideo.net",
	}
	for _, s := range blockedSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

var cgnatCIDR = mustParseCIDR("100.64.0.0/10")

func mustParseCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if cgnatCIDR.Contains(ip) {
		return true
	}
	// NAT64 Well-Known Prefix 64:ff9b::/96 -> inspect embedded IPv4
	if len(ip) == net.IPv6len && ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b {
		embedded := net.IPv4(ip[12], ip[13], ip[14], ip[15])
		return isDisallowedIP(embedded)
	}
	return false
}

// ParseHTTPRange parses an incoming HTTP Range header against totalSize.
// Supports closed ranges (bytes=0-1023), open-ended ranges (bytes=1024-),
// and suffix ranges (bytes=-500).
func ParseHTTPRange(header string, totalSize int64) (start int64, end int64, hasRange bool, err error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, totalSize - 1, false, nil
	}
	if totalSize <= 0 {
		return 0, 0, true, ErrUnsatisfiableRange
	}
	if !strings.HasPrefix(strings.ToLower(header), "bytes=") {
		return 0, 0, true, ErrUnsatisfiableRange
	}
	spec := strings.TrimSpace(header[len("bytes="):])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, true, ErrUnsatisfiableRange
	}

	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, 0, true, ErrUnsatisfiableRange
	}
	left := strings.TrimSpace(spec[:dash])
	right := strings.TrimSpace(spec[dash+1:])

	// Suffix byte-range: bytes=-N
	if left == "" {
		if right == "" {
			return 0, 0, true, ErrUnsatisfiableRange
		}
		suffixLen, parseErr := strconv.ParseInt(right, 10, 64)
		if parseErr != nil || suffixLen <= 0 {
			return 0, 0, true, ErrUnsatisfiableRange
		}
		if suffixLen >= totalSize {
			return 0, totalSize - 1, true, nil
		}
		return totalSize - suffixLen, totalSize - 1, true, nil
	}

	startVal, parseErr := strconv.ParseInt(left, 10, 64)
	if parseErr != nil || startVal < 0 || startVal >= totalSize {
		return 0, 0, true, ErrUnsatisfiableRange
	}

	// Open-ended byte-range: bytes=N-
	if right == "" {
		return startVal, totalSize - 1, true, nil
	}

	endVal, parseErr := strconv.ParseInt(right, 10, 64)
	if parseErr != nil || endVal < startVal {
		return 0, 0, true, ErrUnsatisfiableRange
	}
	if endVal >= totalSize {
		endVal = totalSize - 1
	}
	return startVal, endVal, true, nil
}
