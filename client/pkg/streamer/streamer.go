package streamer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"boostnet-client/pkg/discovery"
)

// StreamMode selects all active donors ("all") or pins every chunk to one donor ("single:<id>").
type StreamMode struct {
	Raw          string
	SingleDonor  string
}

// ParseStreamMode parses query parameter values like "all" or "single:donor_abc".
func ParseStreamMode(raw string) StreamMode {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "single:") {
		id := strings.TrimSpace(strings.TrimPrefix(raw, "single:"))
		if id != "" {
			return StreamMode{Raw: "single:" + id, SingleDonor: id}
		}
	}
	return StreamMode{Raw: "all"}
}

// ChunkEvent records a recent chunk completion for dashboard visualization.
type ChunkEvent struct {
	ChunkIndex int     `json:"chunk_index"`
	DonorID    string  `json:"donor_id"`
	Bytes      int64   `json:"bytes"`
	DurationMs int64   `json:"duration_ms"`
	Hedged     bool    `json:"hedged"`
	TS         string  `json:"ts"`
}

// DonorStreamStat reports per-donor stream contribution and EWMA rate.
type DonorStreamStat struct {
	ID             string  `json:"id"`
	Carrier        string  `json:"carrier"`
	Tech           string  `json:"tech"`
	State          string  `json:"state"`
	BytesFetched   int64   `json:"bytes_fetched"`
	CurrentMbps    float64 `json:"current_mbps"`
	InFlightChunks int     `json:"in_flight_chunks"`
	ErrorCount     int64   `json:"error_count"`
}

// HistoryPoint holds one second of per-donor throughput for the 60s stacked chart.
type HistoryPoint struct {
	EpochSec int64              `json:"epoch_sec"`
	Label    string             `json:"label"`
	Donors   map[string]float64 `json:"donors"`
	Total    float64            `json:"total_mbps"`
}

// StreamStats is returned by GET /stream/stats.
type StreamStats struct {
	URL              string            `json:"url"`
	Mode             string            `json:"mode"`
	Active           bool              `json:"active"`
	TotalBytes       int64             `json:"total_bytes"`
	PlayheadBytes    int64             `json:"playhead_bytes"`
	BufferedBytes    int64             `json:"buffered_bytes"`
	BufferedSeconds  float64           `json:"buffered_seconds"`
	OverallMbps      float64           `json:"overall_mbps"`
	ActiveFetchers   int64             `json:"active_fetchers"`
	Error            string            `json:"error,omitempty"`
	Donors           []DonorStreamStat `json:"donors"`
	RecentChunks     []ChunkEvent      `json:"recent_chunks"`
	History          []HistoryPoint    `json:"history"`
}

type donorTracker struct {
	id         string
	carrier    string
	tech       string
	state      string
	bytesTotal int64
	ewmaMbps   float64
	lastUpdate time.Time
	errors     int64
	secBuckets [DefaultHistorySeconds]secBucket
}

type secBucket struct {
	sec   int64
	bytes int64
}

func (dt *donorTracker) addBytes(n int64, dur time.Duration, now time.Time) {
	dt.bytesTotal += n
	if dur < 5*time.Millisecond {
		dur = 5 * time.Millisecond
	}
	sampleMbps := (float64(n) * 8.0) / (dur.Seconds() * 1_000_000.0)
	if dt.lastUpdate.IsZero() || now.Sub(dt.lastUpdate) > 4*time.Second {
		dt.ewmaMbps = sampleMbps
	} else {
		const alpha = 0.35
		dt.ewmaMbps = alpha*sampleMbps + (1-alpha)*dt.ewmaMbps
	}
	dt.lastUpdate = now

	sec := now.Unix()
	slot := sec % DefaultHistorySeconds
	if dt.secBuckets[slot].sec != sec {
		dt.secBuckets[slot].sec = sec
		dt.secBuckets[slot].bytes = 0
	}
	dt.secBuckets[slot].bytes += n
}

func (dt *donorTracker) recentMbps(now time.Time) float64 {
	sec := now.Unix()
	var sumBytes int64
	// Sum last 2 completed/current seconds for responsive live UI readout.
	for _, b := range dt.secBuckets {
		if b.sec >= sec-1 && b.sec <= sec {
			sumBytes += b.bytes
		}
	}
	instMbps := (float64(sumBytes) * 8.0) / 2_000_000.0
	if !dt.lastUpdate.IsZero() && now.Sub(dt.lastUpdate) <= 3*time.Second && dt.ewmaMbps > 0 {
		return math.Max(instMbps, dt.ewmaMbps*0.5)
	}
	return instMbps
}

func (dt *donorTracker) mbpsAtSec(sec int64) float64 {
	slot := sec % DefaultHistorySeconds
	if dt.secBuckets[slot].sec == sec {
		return (float64(dt.secBuckets[slot].bytes) * 8.0) / 1_000_000.0
	}
	return 0
}

// Manager coordinates rolling-buffer HTTP streams, probe caching, and live telemetry.
type Manager struct {
	pool           DonorPool
	fetcher        ChunkFetcher
	cfg            Config
	activeFetchers atomic.Int64

	probeMu    sync.Mutex
	probeCache map[string]ProbeResult

	statsMu      sync.Mutex
	donors       map[string]*donorTracker
	recentChunks []ChunkEvent
	currentURL   string
	currentMode  string
	totalBytes   int64
	playhead     int64
	buffered     int64
	streamActive bool
	streamStart  time.Time
	bytesSent    int64
	lastErr      string
	inFlight     map[string]int

	activeMu      sync.Mutex
	activeSeq     uint64
	activeCancel  context.CancelFunc
}

// NewManager creates a rolling-buffer streamer wired to pool and fetcher.
func NewManager(pool DonorPool, fetcher ChunkFetcher, cfg Config) *Manager {
	return &Manager{
		pool:       pool,
		fetcher:    fetcher,
		cfg:        cfg.normalized(),
		probeCache: make(map[string]ProbeResult),
		donors:     make(map[string]*donorTracker),
		inFlight:   make(map[string]int),
	}
}

// ActiveFetchers returns the live count of running chunk fetcher goroutines (for leak tests).
func (m *Manager) ActiveFetchers() int64 {
	return m.activeFetchers.Load()
}

// CancelActive aborts any currently running stream session cleanly.
func (m *Manager) CancelActive() {
	m.activeMu.Lock()
	cancel := m.activeCancel
	m.activeCancel = nil
	m.activeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// ServeHTTP handles GET /stream?url=...&mode=all|single:<id>
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeStreamError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	mode := ParseStreamMode(r.URL.Query().Get("mode"))
	allowDirect := m.cfg.AllowDirectFallback || r.URL.Query().Get("allow_direct") == "1"

	parsedURL, err := ValidateStreamURL(r.Context(), rawURL, m.cfg.AllowPrivateTargets)
	if err != nil {
		m.recordError(rawURL, mode.Raw, err)
		status := http.StatusBadRequest
		if errors.Is(err, ErrBlockedMediaDomain) || errors.Is(err, ErrSSRFBlocked) {
			status = http.StatusForbidden
		}
		writeStreamError(w, status, err.Error())
		return
	}

	eligible, err := m.eligibleDonors(mode, allowDirect)
	if err != nil {
		m.recordError(rawURL, mode.Raw, err)
		writeStreamError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	probe, err := m.getOrProbe(r.Context(), parsedURL.String(), eligible[0])
	if err != nil {
		m.recordError(rawURL, mode.Raw, err)
		status := http.StatusBadGateway
		if errors.Is(err, ErrOriginNoRanges) {
			status = http.StatusUnsupportedMediaType
		}
		writeStreamError(w, status, err.Error())
		return
	}
	if !probe.SupportsRanges || probe.TotalSize <= 0 {
		m.recordError(rawURL, mode.Raw, ErrOriginNoRanges)
		writeStreamError(w, http.StatusUnsupportedMediaType, ErrOriginNoRanges.Error())
		return
	}

	reqStart, reqEnd, hasRange, err := ParseHTTPRange(r.Header.Get("Range"), probe.TotalSize)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", probe.TotalSize))
		writeStreamError(w, http.StatusRequestedRangeNotSatisfiable, err.Error())
		return
	}

	// Register this session (canceling prior active browser stream cleanly on seek/URL change).
	streamCtx, streamCancel := context.WithCancel(r.Context())
	defer streamCancel()

	m.activeMu.Lock()
	m.activeSeq++
	mySeq := m.activeSeq
	var prevCancel context.CancelFunc
	if m.cfg.CancelPriorStream && m.activeCancel != nil {
		prevCancel = m.activeCancel
	}
	m.activeCancel = streamCancel
	m.activeMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	defer func() {
		m.activeMu.Lock()
		if m.activeSeq == mySeq {
			m.activeCancel = nil
		}
		m.activeMu.Unlock()
		m.markStreamEnded(mySeq)
	}()

	contentLength := reqEnd - reqStart + 1
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", probe.ContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	if hasRange {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", reqStart, reqEnd, probe.TotalSize))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}

	if r.Method == http.MethodHead {
		return
	}

	m.markStreamStarted(parsedURL.String(), mode.Raw, probe.TotalSize, reqStart)

	sess := newStreamSession(m, streamCtx, streamCancel, parsedURL.String(), mode, allowDirect, probe.TotalSize, reqStart, reqEnd)
	if sErr := sess.run(w); sErr != nil && !errors.Is(sErr, context.Canceled) {
		m.setActiveError(sErr)
		log.Printf("[Streamer] Stream %s ended with error: %v", parsedURL.String(), sErr)
	}
}

// HandleStats serves GET /stream/stats as JSON.
func (m *Manager) HandleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(m.Stats())
}

// Stats returns a thread-safe snapshot of current rolling-buffer stream metrics.
func (m *Manager) Stats() StreamStats {
	now := time.Now()
	nowSec := now.Unix()

	// Refresh known metadata from pool outside statsMu.
	var activePool []*discovery.DonorNode
	if m.pool != nil {
		activePool = m.pool.GetActiveDonors()
	}

	m.statsMu.Lock()
	defer m.statsMu.Unlock()

	for _, d := range activePool {
		dt := m.ensureDonorLocked(d)
		dt.state = d.State
		if d.Carrier != "" {
			dt.carrier = d.Carrier
		}
		if d.Tech != "" {
			dt.tech = d.Tech
		}
	}

	donorList := make([]DonorStreamStat, 0, len(m.donors))
	var overallMbps float64
	for _, dt := range m.donors {
		curMbps := dt.recentMbps(now)
		overallMbps += curMbps
		donorList = append(donorList, DonorStreamStat{
			ID:             dt.id,
			Carrier:        dt.carrier,
			Tech:           dt.tech,
			State:          dt.state,
			BytesFetched:   dt.bytesTotal,
			CurrentMbps:    round2(curMbps),
			InFlightChunks: m.inFlight[dt.id],
			ErrorCount:     dt.errors,
		})
	}
	sort.Slice(donorList, func(i, j int) bool {
		return donorList[i].ID < donorList[j].ID
	})

	chunksCopy := make([]ChunkEvent, len(m.recentChunks))
	copy(chunksCopy, m.recentChunks)

	history := make([]HistoryPoint, 0, DefaultHistorySeconds)
	for sec := nowSec - int64(DefaultHistorySeconds) + 1; sec <= nowSec; sec++ {
		perDonor := make(map[string]float64)
		var total float64
		for id, dt := range m.donors {
			v := dt.mbpsAtSec(sec)
			if v > 0 {
				v = round2(v)
				perDonor[id] = v
				total += v
			}
		}
		history = append(history, HistoryPoint{
			EpochSec: sec,
			Label:    time.Unix(sec, 0).Format("15:04:05"),
			Donors:   perDonor,
			Total:    round2(total),
		})
	}

	var bufSec float64
	if m.buffered > 0 && m.streamActive {
		elapsed := now.Sub(m.streamStart).Seconds()
		estBytesPerSec := float64(500 * 1024) // 4 Mbps fallback bitrate estimate
		if elapsed > 1.0 && m.bytesSent > 128*1024 {
			rate := float64(m.bytesSent) / elapsed
			if rate > 64*1024 {
				estBytesPerSec = rate
			}
		}
		bufSec = round2(float64(m.buffered) / estBytesPerSec)
	}

	return StreamStats{
		URL:             m.currentURL,
		Mode:            m.currentMode,
		Active:          m.streamActive,
		TotalBytes:      m.totalBytes,
		PlayheadBytes:   m.playhead,
		BufferedBytes:   m.buffered,
		BufferedSeconds: bufSec,
		OverallMbps:     round2(overallMbps),
		ActiveFetchers:  m.activeFetchers.Load(),
		Error:           m.lastErr,
		Donors:          donorList,
		RecentChunks:    chunksCopy,
		History:         history,
	}
}

func (m *Manager) ensureDonorLocked(d *discovery.DonorNode) *donorTracker {
	id := "direct"
	carrier := "Direct"
	tech := ""
	state := "ACTIVE"
	if d != nil {
		id = d.ID
		carrier = d.Carrier
		tech = d.Tech
		state = d.State
	}
	dt, ok := m.donors[id]
	if !ok {
		dt = &donorTracker{
			id:      id,
			carrier: carrier,
			tech:    tech,
			state:   state,
		}
		m.donors[id] = dt
	}
	return dt
}

func (m *Manager) eligibleDonors(mode StreamMode, allowDirect bool) ([]*discovery.DonorNode, error) {
	var all []*discovery.DonorNode
	if m.pool != nil {
		all = m.pool.GetActiveDonors()
	}
	if mode.SingleDonor != "" {
		for _, d := range all {
			if d.ID == mode.SingleDonor {
				return []*discovery.DonorNode{d}, nil
			}
		}
		if allowDirect && mode.SingleDonor == "direct" {
			return []*discovery.DonorNode{nil}, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrSingleDonorOffline, mode.SingleDonor)
	}
	if len(all) > 0 {
		return all, nil
	}
	if allowDirect {
		return []*discovery.DonorNode{nil}, nil
	}
	return nil, ErrNoActiveDonors
}

func (m *Manager) getOrProbe(ctx context.Context, mediaURL string, donor *discovery.DonorNode) (ProbeResult, error) {
	m.probeMu.Lock()
	cached, ok := m.probeCache[mediaURL]
	m.probeMu.Unlock()
	if ok {
		return cached, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	res, err := m.fetcher.Probe(probeCtx, donor, mediaURL)
	if err != nil {
		return ProbeResult{}, err
	}
	m.probeMu.Lock()
	if len(m.probeCache) > 64 {
		m.probeCache = make(map[string]ProbeResult)
	}
	m.probeCache[mediaURL] = res
	m.probeMu.Unlock()
	return res, nil
}

func (m *Manager) recordError(rawURL, mode string, err error) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	if rawURL != "" {
		m.currentURL = rawURL
	}
	if mode != "" {
		m.currentMode = mode
	}
	m.streamActive = false
	m.lastErr = err.Error()
}

func (m *Manager) setActiveError(err error) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	m.lastErr = err.Error()
}

func (m *Manager) markStreamStarted(mediaURL, mode string, totalBytes, playhead int64) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	m.currentURL = mediaURL
	m.currentMode = mode
	m.totalBytes = totalBytes
	m.playhead = playhead
	m.buffered = 0
	m.streamActive = true
	m.streamStart = time.Now()
	m.bytesSent = 0
	m.lastErr = ""
}

func (m *Manager) markStreamEnded(seq uint64) {
	m.activeMu.Lock()
	stillCurrent := m.activeSeq == seq
	m.activeMu.Unlock()
	if !stillCurrent {
		return
	}
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	m.streamActive = false
	m.buffered = 0
}

func (m *Manager) updatePlaybackProgress(playhead, bufferedAhead, deltaSent int64) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	m.playhead = playhead
	m.buffered = bufferedAhead
	m.bytesSent += deltaSent
}

func (m *Manager) recordDonorSuccess(d *discovery.DonorNode, idx int, n int64, dur time.Duration, hedged bool) {
	now := time.Now()
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	dt := m.ensureDonorLocked(d)
	dt.addBytes(n, dur, now)

	ev := ChunkEvent{
		ChunkIndex: idx,
		DonorID:    dt.id,
		Bytes:      n,
		DurationMs: dur.Milliseconds(),
		Hedged:     hedged,
		TS:         now.Format("15:04:05"),
	}
	m.recentChunks = append([]ChunkEvent{ev}, m.recentChunks...)
	if len(m.recentChunks) > DefaultEventRingSize {
		m.recentChunks = m.recentChunks[:DefaultEventRingSize]
	}
}

func (m *Manager) recordDonorError(d *discovery.DonorNode) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	dt := m.ensureDonorLocked(d)
	dt.errors++
}

func (m *Manager) deltaInFlight(donorID string, delta int) {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	v := m.inFlight[donorID] + delta
	if v <= 0 {
		delete(m.inFlight, donorID)
	} else {
		m.inFlight[donorID] = v
	}
}

func (m *Manager) donorEwma(donorID string) float64 {
	m.statsMu.Lock()
	defer m.statsMu.Unlock()
	if dt, ok := m.donors[donorID]; ok {
		return dt.recentMbps(time.Now())
	}
	return 0
}

// --- Rolling-buffer single stream session ---

type chunkAttempt struct {
	id      int64
	donor   *discovery.DonorNode
	donorID string
	started time.Time
	cancel  context.CancelFunc
}

type streamSession struct {
	mgr         *Manager
	ctx         context.Context
	cancel      context.CancelFunc
	mediaURL    string
	mode        StreamMode
	allowDirect bool
	totalSize   int64
	reqStart    int64
	reqEnd      int64
	chunkSize   int64
	firstChunk  int64
	lastChunk   int64
	windowSize  int64

	mu             sync.Mutex
	nextWriteChunk int64
	completed      map[int64][]byte
	attempts       map[int64][]*chunkAttempt
	failedDonors   map[int64]map[string]bool
	retryCount     map[int64]int
	latencies      []time.Duration
	nextAttemptID  int64
	zeroDonorSince time.Time
	streamErr      error

	wakeSchedCh chan struct{}
	wakeWriteCh chan struct{}
	wg          sync.WaitGroup
}

func newStreamSession(
	mgr *Manager,
	ctx context.Context,
	cancel context.CancelFunc,
	mediaURL string,
	mode StreamMode,
	allowDirect bool,
	totalSize, reqStart, reqEnd int64,
) *streamSession {
	cfg := mgr.cfg
	window := (cfg.PrefetchBytes + cfg.ChunkSize - 1) / cfg.ChunkSize
	if window < 2 {
		window = 2
	}
	return &streamSession{
		mgr:            mgr,
		ctx:            ctx,
		cancel:         cancel,
		mediaURL:       mediaURL,
		mode:           mode,
		allowDirect:    allowDirect,
		totalSize:      totalSize,
		reqStart:       reqStart,
		reqEnd:         reqEnd,
		chunkSize:      cfg.ChunkSize,
		firstChunk:     reqStart / cfg.ChunkSize,
		lastChunk:      reqEnd / cfg.ChunkSize,
		windowSize:     window,
		nextWriteChunk: reqStart / cfg.ChunkSize,
		completed:      make(map[int64][]byte),
		attempts:       make(map[int64][]*chunkAttempt),
		failedDonors:   make(map[int64]map[string]bool),
		retryCount:     make(map[int64]int),
		wakeSchedCh:    make(chan struct{}, 1),
		wakeWriteCh:    make(chan struct{}, 1),
	}
}

func (s *streamSession) signalSched() {
	select {
	case s.wakeSchedCh <- struct{}{}:
	default:
	}
}

func (s *streamSession) signalWriter() {
	select {
	case s.wakeWriteCh <- struct{}{}:
	default:
	}
}

func (s *streamSession) run(w http.ResponseWriter) error {
	schedDone := make(chan struct{})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(schedDone)
		s.schedulerLoop()
	}()

	flusher, _ := w.(http.Flusher)

	defer func() {
		s.cancel()
		s.wg.Wait()
	}()

	for {
		s.mu.Lock()
		next := s.nextWriteChunk
		if next > s.lastChunk {
			s.mu.Unlock()
			return nil
		}
		if s.streamErr != nil {
			err := s.streamErr
			s.mu.Unlock()
			return err
		}
		data, ready := s.completed[next]
		var bufferedAhead int64
		if ready {
			delete(s.completed, next)
		}
		for idx, b := range s.completed {
			if idx > next {
				bufferedAhead += int64(len(b))
			}
		}
		s.mu.Unlock()

		if !ready {
			select {
			case <-s.ctx.Done():
				return s.ctx.Err()
			case <-s.wakeWriteCh:
				continue
			}
		}

		// Slice chunk bounds to match exact HTTP byte range [reqStart, reqEnd].
		chunkStartByte := next * s.chunkSize
		sliceStart := int64(0)
		if chunkStartByte < s.reqStart {
			sliceStart = s.reqStart - chunkStartByte
		}
		sliceEnd := int64(len(data))
		if chunkStartByte+sliceEnd-1 > s.reqEnd {
			sliceEnd = s.reqEnd - chunkStartByte + 1
		}
		if sliceEnd < sliceStart {
			sliceEnd = sliceStart
		}
		payload := data[sliceStart:sliceEnd]

		if len(payload) > 0 {
			if _, wErr := w.Write(payload); wErr != nil {
				return wErr
			}
			if flusher != nil {
				flusher.Flush()
			}
		}

		s.mu.Lock()
		s.nextWriteChunk++
		s.mu.Unlock()

		playhead := chunkStartByte + sliceEnd
		s.mgr.updatePlaybackProgress(playhead, bufferedAhead, int64(len(payload)))
		s.signalSched()
	}
}

func (s *streamSession) schedulerLoop() {
	ticker := time.NewTicker(s.mgr.cfg.PollInterval)
	defer ticker.Stop()

	s.schedulePass()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wakeSchedCh:
			if s.schedulePass() {
				return
			}
		case <-ticker.C:
			if s.schedulePass() {
				return
			}
		}
	}
}

func (s *streamSession) schedulePass() bool {
	donors, dErr := s.mgr.eligibleDonors(s.mode, s.allowDirect)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.streamErr != nil || s.nextWriteChunk > s.lastChunk {
		return true
	}

	if dErr != nil || len(donors) == 0 {
		if s.zeroDonorSince.IsZero() {
			s.zeroDonorSince = time.Now()
		}
		// Only fail immediately on zero donors if the playhead chunk isn't already buffered/in-flight
		if s.completed[s.nextWriteChunk] == nil && len(s.attempts[s.nextWriteChunk]) == 0 {
			if time.Since(s.zeroDonorSince) >= s.mgr.cfg.ChunkTimeout {
				if dErr != nil {
					s.streamErr = dErr
				} else {
					s.streamErr = ErrNoActiveDonors
				}
				s.signalWriter()
				return true
			}
		}
		return false
	}
	s.zeroDonorSince = time.Time{}

	// Count current in-flight attempts per donor across active window.
	inFlightByDonor := make(map[string]int, len(donors))
	for _, list := range s.attempts {
		for _, att := range list {
			inFlightByDonor[att.donorID]++
		}
	}

	// 1) Tail-latency hedging on the playhead chunk (s.nextWriteChunk).
	playChunk := s.nextWriteChunk
	if playChunk <= s.lastChunk && s.completed[playChunk] == nil {
		atts := s.attempts[playChunk]
		if len(atts) == 1 && len(donors) > 1 {
			hedgeCutoff := s.computeHedgeCutoff()
			if time.Since(atts[0].started) >= hedgeCutoff {
				exclude := map[string]bool{atts[0].donorID: true}
				if alt := s.pickBestDonorLocked(donors, inFlightByDonor, exclude, s.failedDonors[playChunk], true); alt != nil {
					inFlightByDonor[donorKey(alt)]++
					s.launchAttemptLocked(playChunk, alt)
				}
			}
		}
	}

	// 2) Assign unassigned chunks in strict playhead-first ascending order within the sliding window.
	maxChunk := s.nextWriteChunk + s.windowSize - 1
	if maxChunk > s.lastChunk {
		maxChunk = s.lastChunk
	}
	for idx := s.nextWriteChunk; idx <= maxChunk; idx++ {
		if s.completed[idx] != nil || len(s.attempts[idx]) > 0 {
			continue
		}
		// Only exclude donors that failed this chunk if at least one untried active donor exists.
		best := s.pickBestDonorLocked(donors, inFlightByDonor, nil, s.failedDonors[idx], false)
		if best == nil {
			break // all donors at MaxInFlightPerDonor capacity
		}
		inFlightByDonor[donorKey(best)]++
		s.launchAttemptLocked(idx, best)
	}

	return false
}

func (s *streamSession) computeHedgeCutoff() time.Duration {
	median := s.mgr.cfg.FallbackMedian
	if len(s.latencies) >= 2 {
		cp := make([]time.Duration, len(s.latencies))
		copy(cp, s.latencies)
		sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
		median = cp[len(cp)/2]
	}
	cutoff := time.Duration(float64(median) * s.mgr.cfg.HedgeThresholdRatio)
	if cutoff < s.mgr.cfg.MinHedgeDelay {
		cutoff = s.mgr.cfg.MinHedgeDelay
	}
	return cutoff
}

func (s *streamSession) pickBestDonorLocked(
	donors []*discovery.DonorNode,
	inFlight map[string]int,
	hardExclude map[string]bool,
	softFailed map[string]bool,
	allowOverCap bool,
) *discovery.DonorNode {
	var untried []*discovery.DonorNode
	var anyCap []*discovery.DonorNode
	maxCap := s.mgr.cfg.MaxInFlightPerDonor

	for _, d := range donors {
		id := donorKey(d)
		if hardExclude != nil && hardExclude[id] {
			continue
		}
		if !allowOverCap && inFlight[id] >= maxCap {
			continue
		}
		if softFailed != nil && softFailed[id] {
			anyCap = append(anyCap, d)
			continue
		}
		untried = append(untried, d)
	}

	candidates := untried
	if len(candidates) == 0 {
		candidates = anyCap
	}
	if len(candidates) == 0 {
		return nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		idi, idj := donorKey(candidates[i]), donorKey(candidates[j])
		fi, fj := inFlight[idi], inFlight[idj]
		if fi != fj {
			return fi < fj
		}
		ei, ej := s.mgr.donorEwma(idi), s.mgr.donorEwma(idj)
		if ei != ej {
			return ei > ej
		}
		return idi < idj
	})
	return candidates[0]
}

func (s *streamSession) launchAttemptLocked(idx int64, donor *discovery.DonorNode) {
	s.nextAttemptID++
	attemptID := s.nextAttemptID
	dID := donorKey(donor)

	chunkStart := idx * s.chunkSize
	chunkEnd := chunkStart + s.chunkSize - 1
	if chunkEnd >= s.totalSize {
		chunkEnd = s.totalSize - 1
	}

	attemptCtx, attemptCancel := context.WithTimeout(s.ctx, s.mgr.cfg.ChunkTimeout)
	att := &chunkAttempt{
		id:      attemptID,
		donor:   donor,
		donorID: dID,
		started: time.Now(),
		cancel:  attemptCancel,
	}
	s.attempts[idx] = append(s.attempts[idx], att)
	s.mgr.deltaInFlight(dID, 1)
	s.mgr.activeFetchers.Add(1)
	s.wg.Add(1)

	go func() {
		defer s.wg.Done()
		defer s.mgr.activeFetchers.Add(-1)
		defer s.mgr.deltaInFlight(dID, -1)
		defer attemptCancel()

		data, err := s.mgr.fetcher.FetchRange(attemptCtx, donor, s.mediaURL, chunkStart, chunkEnd)
		dur := time.Since(att.started)

		s.mu.Lock()
		// Remove this attempt from s.attempts[idx].
		curList := s.attempts[idx]
		kept := curList[:0]
		var others []*chunkAttempt
		hedged := len(curList) > 1
		for _, a := range curList {
			if a.id == attemptID {
				continue
			}
			kept = append(kept, a)
			others = append(others, a)
		}
		if len(kept) == 0 {
			delete(s.attempts, idx)
		} else {
			s.attempts[idx] = kept
		}

		// If stream already closed/failed or chunk was already delivered by hedge sibling:
		if s.streamErr != nil || idx < s.nextWriteChunk || s.completed[idx] != nil {
			s.mu.Unlock()
			return
		}

		if err == nil {
			// Winner! Cancel any losing hedge sibling immediately.
			for _, o := range others {
				o.cancel()
			}
			delete(s.attempts, idx)
			s.completed[idx] = data
			if len(s.latencies) >= 21 {
				copy(s.latencies, s.latencies[1:])
				s.latencies[len(s.latencies)-1] = dur
			} else {
				s.latencies = append(s.latencies, dur)
			}
			isPlayhead := idx == s.nextWriteChunk
			s.mu.Unlock()

			s.mgr.recordDonorSuccess(donor, int(idx), int64(len(data)), dur, hedged)
			if isPlayhead {
				s.signalWriter()
			}
			s.signalSched()
			return
		}

		// Canceled by seek/client disconnect? Do not count as donor failure.
		if s.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}

		// Record donor error & retry if remaining hedge sibling isn't already running.
		if s.failedDonors[idx] == nil {
			s.failedDonors[idx] = make(map[string]bool)
		}
		s.failedDonors[idx][dID] = true
		s.retryCount[idx]++
		retries := s.retryCount[idx]
		siblingRunning := len(others) > 0
		if !siblingRunning && retries > s.mgr.cfg.MaxRetries {
			s.streamErr = fmt.Errorf("%w: chunk %d after %d retries (%v)", ErrStreamFailed, idx, retries-1, err)
			s.mu.Unlock()
			s.mgr.recordDonorError(donor)
			s.signalWriter()
			return
		}
		s.mu.Unlock()

		s.mgr.recordDonorError(donor)
		s.signalSched()
	}()
}

func donorKey(d *discovery.DonorNode) string {
	if d == nil || d.ID == "" {
		return "direct"
	}
	return d.ID
}

func writeStreamError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": msg,
	})
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
