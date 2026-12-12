package balancer

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"

	"boostnet-client/pkg/discovery"
	"golang.org/x/net/publicsuffix"
)

// DonorPool abstracts active donor discovery for routing and unit tests.
type DonorPool interface {
	GetActiveDonors() []*discovery.DonorNode
}

// Balancer implements SNI-sticky rendezvous (HRW) load-balancing across bonded donor nodes.
type Balancer struct {
	pool DonorPool
	mu   sync.RWMutex
}

func New(pool DonorPool) *Balancer {
	return &Balancer{
		pool: pool,
	}
}

func stripPortLower(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSpace(host))
	return strings.TrimSuffix(host, ".")
}

// ExtractRegistrableDomain uses the official Public Suffix List (PSL)
// to correctly parse multi-part TLDs (.co.uk, .com.au, .gov.in)
// preventing all regional sites from hashing to the same donor.
func ExtractRegistrableDomain(host string) string {
	host = stripPortLower(host)

	// If IP literal, return as-is
	if net.ParseIP(host) != nil {
		return host
	}

	// Use PSL to extract effective TLD+1
	eTLDPlusOne, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		// Fallback to full host if public suffix lookup fails
		return host
	}
	return eTLDPlusOne
}

func isYouTubeFamily(host, rootDomain string) bool {
	switch rootDomain {
	case "youtube.com", "googlevideo.com", "ytimg.com", "youtu.be", "ggpht.com":
		return true
	}
	return host == "youtubei.googleapis.com" || strings.HasSuffix(host, ".youtubei.googleapis.com")
}

func routingKey(targetHost string) string {
	host := stripPortLower(targetHost)
	rootDomain := ExtractRegistrableDomain(host)
	if isYouTubeFamily(host, rootDomain) {
		// Keep playback APIs, auth tokens, thumbnails, and IP-bound video chunks on one donor.
		return "family:youtube"
	}
	if isMediaOrCdn(host) {
		return host
	}
	return rootDomain
}

func rendezvousScore(key, donorID string) uint64 {
	sum := sha256.Sum256([]byte(key + "\x00" + donorID))
	return binary.BigEndian.Uint64(sum[:8])
}

// PickDonor selects an active donor node for targetHost using rendezvous hashing.
// Only domains mapped to a leaving donor remap when the donor pool changes.
func (b *Balancer) PickDonor(targetHost string) (*discovery.DonorNode, error) {
	donors := b.pool.GetActiveDonors()
	if len(donors) == 0 {
		return nil, fmt.Errorf("no active donor phones available")
	}

	key := routingKey(targetHost)
	best := donors[0]
	bestScore := rendezvousScore(key, best.ID)
	for _, d := range donors[1:] {
		score := rendezvousScore(key, d.ID)
		if score > bestScore || (score == bestScore && d.ID < best.ID) {
			best = d
			bestScore = score
		}
	}
	return best, nil
}

func isMediaOrCdn(host string) bool {
	lower := strings.ToLower(host)
	cdnPatterns := []string{
		"googlevideo.com", "fbcdn.net", "akamai", "cloudfront.net",
		"fastly.net", "cdn", "telemetry", "static", "assets",
		"steamcontent.com", "nflxvideo.net",
	}
	for _, p := range cdnPatterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}
