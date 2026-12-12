package streamer

import (
	"errors"
	"time"
)

const (
	DefaultChunkSizeBytes   int64 = 256 * 1024        // 256 KB
	MinChunkSizeBytes       int64 = 128 * 1024        // 128 KB
	MaxChunkSizeBytes       int64 = 1024 * 1024       // 1 MB
	DefaultPrefetchBytes    int64 = 16 * 1024 * 1024  // 16 MB lookahead
	DefaultMaxInFlightDonor int   = 2                 // max concurrent chunks per donor
	DefaultMaxRetries       int   = 3                 // retries after initial failure
	DefaultChunkTimeout           = 8 * time.Second   // per-chunk attempt timeout
	DefaultHedgeRatio             = 2.0               // hedge playhead chunk at 2x median latency
	DefaultMinHedgeDelay          = 350 * time.Millisecond
	DefaultFallbackMedian         = 800 * time.Millisecond
	DefaultPollInterval           = 150 * time.Millisecond
	DefaultEventRingSize          = 48
	DefaultHistorySeconds         = 60
)

var (
	ErrNoActiveDonors      = errors.New("no active donor phones available; start BoostNet Donor on at least one phone with mobile data")
	ErrSingleDonorOffline  = errors.New("selected single-mode donor phone is offline or not active")
	ErrOriginNoRanges      = errors.New("origin server does not support HTTP byte ranges (Accept-Ranges: bytes)")
	ErrBlockedMediaDomain  = errors.New("YouTube pins streams to one IP; use a direct MP4 host")
	ErrInvalidStreamURL    = errors.New("invalid stream URL; only public http:// and https:// URLs are allowed")
	ErrSSRFBlocked         = errors.New("blocked private, loopback, or link-local address")
	ErrUnsatisfiableRange  = errors.New("requested byte range is not satisfiable")
	ErrStreamFailed        = errors.New("rolling-buffer stream failed after retries")
)

// Config tunes rolling-buffer chunking, prefetching, hedging, and safety guards.
type Config struct {
	ChunkSize           int64
	PrefetchBytes       int64
	MaxInFlightPerDonor int
	MaxRetries          int
	ChunkTimeout        time.Duration
	HedgeThresholdRatio float64
	MinHedgeDelay       time.Duration
	FallbackMedian      time.Duration
	PollInterval        time.Duration
	AllowDirectFallback bool
	AllowPrivateTargets bool // Test-only toggle for local throttled test harness
	CancelPriorStream   bool // Cancel older active browser stream when a new stream starts
}

// DefaultConfig returns production tuning defaults for BoostNet's rolling-buffer streamer.
func DefaultConfig() Config {
	return Config{
		ChunkSize:           DefaultChunkSizeBytes,
		PrefetchBytes:       DefaultPrefetchBytes,
		MaxInFlightPerDonor: DefaultMaxInFlightDonor,
		MaxRetries:          DefaultMaxRetries,
		ChunkTimeout:        DefaultChunkTimeout,
		HedgeThresholdRatio: DefaultHedgeRatio,
		MinHedgeDelay:       DefaultMinHedgeDelay,
		FallbackMedian:      DefaultFallbackMedian,
		PollInterval:        DefaultPollInterval,
		AllowDirectFallback: false,
		AllowPrivateTargets: false,
		CancelPriorStream:   true,
	}
}

func (c Config) normalized() Config {
	def := DefaultConfig()
	if c.ChunkSize < MinChunkSizeBytes || c.ChunkSize > MaxChunkSizeBytes {
		if c.ChunkSize <= 0 {
			c.ChunkSize = def.ChunkSize
		} else if c.ChunkSize < MinChunkSizeBytes {
			c.ChunkSize = MinChunkSizeBytes
		} else {
			c.ChunkSize = MaxChunkSizeBytes
		}
	}
	if c.PrefetchBytes < c.ChunkSize {
		c.PrefetchBytes = def.PrefetchBytes
	}
	if c.MaxInFlightPerDonor <= 0 {
		c.MaxInFlightPerDonor = def.MaxInFlightPerDonor
	}
	if c.MaxRetries < 0 {
		c.MaxRetries = def.MaxRetries
	}
	if c.ChunkTimeout <= 0 {
		c.ChunkTimeout = def.ChunkTimeout
	}
	if c.HedgeThresholdRatio <= 1.0 {
		c.HedgeThresholdRatio = def.HedgeThresholdRatio
	}
	if c.MinHedgeDelay <= 0 {
		c.MinHedgeDelay = def.MinHedgeDelay
	}
	if c.FallbackMedian <= 0 {
		c.FallbackMedian = def.FallbackMedian
	}
	if c.PollInterval <= 0 {
		c.PollInterval = def.PollInterval
	}
	return c
}
