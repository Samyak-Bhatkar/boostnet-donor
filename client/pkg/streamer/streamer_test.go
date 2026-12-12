package streamer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boostnet-client/pkg/discovery"
)

// --- Dynamic fake pool & deterministic fetcher for unit tests ---

type dynamicPool struct {
	mu     sync.RWMutex
	donors []*discovery.DonorNode
}

func newDynamicPool(ids ...string) *dynamicPool {
	p := &dynamicPool{}
	p.SetDonors(ids...)
	return p
}

func (p *dynamicPool) SetDonors(ids ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*discovery.DonorNode, 0, len(ids))
	for i, id := range ids {
		out = append(out, &discovery.DonorNode{
			ID:        id,
			IP:        net.IPv4(127, 0, 0, byte(2+i)),
			SocksPort: 1080 + i,
			State:     "ACTIVE",
			Paired:    true,
			Carrier:   "TestCarrier",
			Tech:      "5G",
		})
	}
	p.donors = out
}

func (p *dynamicPool) GetActiveDonors() []*discovery.DonorNode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cp := make([]*discovery.DonorNode, len(p.donors))
	copy(cp, p.donors)
	return cp
}

type fakeFetcher struct {
	data          []byte
	delayByDonor  map[string]time.Duration
	failChunkOnce map[string]bool // key: "donorID:chunkStart"
	alwaysFail    map[string]bool // key: donorID
	probeNoRange  bool

	mu          sync.Mutex
	calls       []string
	canceledCnt atomic.Int64
	activeCalls atomic.Int64
}

func (f *fakeFetcher) Probe(ctx context.Context, donor *discovery.DonorNode, mediaURL string) (ProbeResult, error) {
	if f.probeNoRange {
		return ProbeResult{TotalSize: int64(len(f.data)), SupportsRanges: false, ContentType: "video/mp4"}, ErrOriginNoRanges
	}
	return ProbeResult{TotalSize: int64(len(f.data)), SupportsRanges: true, ContentType: "video/mp4"}, nil
}

func (f *fakeFetcher) FetchRange(ctx context.Context, donor *discovery.DonorNode, mediaURL string, start, end int64) ([]byte, error) {
	f.activeCalls.Add(1)
	defer f.activeCalls.Add(-1)

	dID := donorKey(donor)
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf("%s:%d-%d", dID, start, end))
	delay := f.delayByDonor[dID]
	failOnceKey := fmt.Sprintf("%s:%d", dID, start)
	shouldFailOnce := f.failChunkOnce[failOnceKey]
	if shouldFailOnce {
		delete(f.failChunkOnce, failOnceKey)
	}
	shouldAlwaysFail := f.alwaysFail[dID]
	f.mu.Unlock()

	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			f.canceledCnt.Add(1)
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	if ctx.Err() != nil {
		f.canceledCnt.Add(1)
		return nil, ctx.Err()
	}
	if shouldFailOnce || shouldAlwaysFail {
		return nil, errors.New("simulated donor failure")
	}

	out := make([]byte, end-start+1)
	copy(out, f.data[start:end+1])
	return out, nil
}

// --- Unit Tests ---

func TestParseHTTPRangeAndURLValidation(t *testing.T) {
	tests := []struct {
		hdr       string
		total     int64
		wantStart int64
		wantEnd   int64
		wantRange bool
		wantErr   bool
	}{
		{"", 1000, 0, 999, false, false},
		{"bytes=0-99", 1000, 0, 99, true, false},
		{"bytes=100-", 1000, 100, 999, true, false},
		{"bytes=0-5000", 1000, 0, 999, true, false},
		{"bytes=-250", 1000, 750, 999, true, false},
		{"bytes=-5000", 1000, 0, 999, true, false},
		{"bytes=1000-", 1000, 0, 0, true, true},
		{"bytes=200-100", 1000, 0, 0, true, true},
		{"bytes=-0", 1000, 0, 0, true, true},
		{"bytes=0-1,2-3", 1000, 0, 0, true, true},
	}

	for _, tc := range tests {
		s, e, hr, err := ParseHTTPRange(tc.hdr, tc.total)
		if (err != nil) != tc.wantErr {
			t.Fatalf("Range %q err=%v wantErr=%v", tc.hdr, err, tc.wantErr)
		}
		if !tc.wantErr && (s != tc.wantStart || e != tc.wantEnd || hr != tc.wantRange) {
			t.Fatalf("Range %q got (%d,%d,%v), want (%d,%d,%v)", tc.hdr, s, e, hr, tc.wantStart, tc.wantEnd, tc.wantRange)
		}
	}

	badURLs := []string{
		"ftp://example.com/video.mp4",
		"file:///C:/secret.mp4",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://rr3---sn-gwpa.googlevideo.com/videoplayback",
		"http://127.0.0.1:8080/video.mp4",
		"http://localhost/video.mp4",
		"http://192.168.1.9/video.mp4",
		"http://10.0.0.5/video.mp4",
		"http://169.254.169.254/latest/meta-data/",
	}
	for _, raw := range badURLs {
		if _, err := ValidateStreamURL(context.Background(), raw, false); err == nil {
			t.Fatalf("expected URL %q to be rejected", raw)
		}
	}
}

func TestInOrderReassemblyWithOutOfOrderArrival(t *testing.T) {
	chunkSize := MinChunkSizeBytes
	total := chunkSize*5 + 12345
	payload := makeTestPayload(total)

	pool := newDynamicPool("donor_slow", "donor_fast")
	fetcher := &fakeFetcher{
		data: payload,
		delayByDonor: map[string]time.Duration{
			"donor_slow": 70 * time.Millisecond,
			"donor_fast": 5 * time.Millisecond,
		},
	}
	cfg := DefaultConfig()
	cfg.ChunkSize = chunkSize
	cfg.AllowPrivateTargets = true
	mgr := NewManager(pool, fetcher, cfg)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/demo.mp4", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec.Code, rec.Body.String())
	}
	got := rec.Body.Bytes()
	if sha256.Sum256(got) != sha256.Sum256(payload) {
		t.Fatalf("streamed bytes mismatch: got len %d, want len %d", len(got), len(payload))
	}
	if mgr.ActiveFetchers() != 0 {
		t.Fatalf("expected 0 active fetchers after stream end, got %d", mgr.ActiveFetchers())
	}
}

func TestRetryToSurvivingDonorOnFailure(t *testing.T) {
	chunkSize := MinChunkSizeBytes
	payload := makeTestPayload(chunkSize*3 + 500)

	pool := newDynamicPool("donor_bad", "donor_good")
	fetcher := &fakeFetcher{
		data: payload,
		alwaysFail: map[string]bool{
			"donor_bad": true,
		},
	}
	cfg := DefaultConfig()
	cfg.ChunkSize = chunkSize
	cfg.AllowPrivateTargets = true
	cfg.MaxRetries = 3
	mgr := NewManager(pool, fetcher, cfg)

	req := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/retry.mp4", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK despite failing donor, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("bytes mismatch after donor failover")
	}

	st := mgr.Stats()
	var sawBadErrs int64
	for _, d := range st.Donors {
		if d.ID == "donor_bad" {
			sawBadErrs = d.ErrorCount
		}
	}
	if sawBadErrs == 0 {
		t.Fatalf("expected non-zero error count recorded for failing donor_bad")
	}
}

func TestHedgedRequestCancelsStalledLoser(t *testing.T) {
	chunkSize := MinChunkSizeBytes
	payload := makeTestPayload(chunkSize*3)

	pool := newDynamicPool("donor_a", "donor_b")
	fetcher := &fakeFetcher{
		data: payload,
		delayByDonor: map[string]time.Duration{
			// donor_a is alphabetically first so picks chunk 0 initially, then stalls 900ms!
			"donor_a": 900 * time.Millisecond,
			"donor_b": 15 * time.Millisecond,
		},
	}
	cfg := DefaultConfig()
	cfg.ChunkSize = chunkSize
	cfg.AllowPrivateTargets = true
	cfg.MinHedgeDelay = 50 * time.Millisecond
	cfg.FallbackMedian = 50 * time.Millisecond
	cfg.PollInterval = 20 * time.Millisecond
	mgr := NewManager(pool, fetcher, cfg)

	start := time.Now()
	req := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/hedge.mp4", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("hedged output mismatch")
	}
	if elapsed >= 650*time.Millisecond {
		t.Fatalf("hedging took too long (%v); stalled donor should have been hedged and canceled quickly", elapsed)
	}
	if fetcher.canceledCnt.Load() == 0 {
		t.Fatalf("expected stalled loser request context to be canceled cleanly")
	}
}

func TestDynamicDonorChangesMidStreamAndSingleMode(t *testing.T) {
	chunkSize := MinChunkSizeBytes
	payload := makeTestPayload(chunkSize * 10)

	pool := newDynamicPool("donor_1")
	fetcher := &fakeFetcher{
		data: payload,
		delayByDonor: map[string]time.Duration{
			"donor_1": 25 * time.Millisecond,
			"donor_2": 10 * time.Millisecond,
			"donor_3": 10 * time.Millisecond,
		},
	}
	cfg := DefaultConfig()
	cfg.ChunkSize = chunkSize
	cfg.AllowPrivateTargets = true
	cfg.PollInterval = 15 * time.Millisecond
	mgr := NewManager(pool, fetcher, cfg)

	// Start with 1 donor, add donor_2 + donor_3 mid-stream, then drop donor_1.
	go func() {
		time.Sleep(45 * time.Millisecond)
		pool.SetDonors("donor_1", "donor_2", "donor_3")
		time.Sleep(45 * time.Millisecond)
		pool.SetDonors("donor_2", "donor_3")
	}()

	req := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/dynamic.mp4", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("bytes mismatch during dynamic pool mutation")
	}

	st := mgr.Stats()
	used := map[string]int64{}
	for _, d := range st.Donors {
		used[d.ID] = d.BytesFetched
	}
	if used["donor_2"] == 0 || used["donor_3"] == 0 {
		t.Fatalf("expected dynamically added donors to fetch chunks mid-stream, got %+v", used)
	}

	// Verify single-donor mode sends ALL chunks exclusively to donor_2.
	pool.SetDonors("donor_1", "donor_2", "donor_3")
	fetcher2 := &fakeFetcher{data: makeTestPayload(chunkSize * 4)}
	mgr2 := NewManager(pool, fetcher2, cfg)
	reqSingle := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/single.mp4&mode=single:donor_2", nil)
	recSingle := httptest.NewRecorder()
	mgr2.ServeHTTP(recSingle, reqSingle)
	if recSingle.Code != http.StatusOK {
		t.Fatalf("single mode failed: %d", recSingle.Code)
	}
	for _, c := range mgr2.Stats().RecentChunks {
		if c.DonorID != "donor_2" {
			t.Fatalf("single mode leaked chunk to %s", c.DonorID)
		}
	}

	// Verify 503 when zero active donors exist and direct fallback is disabled.
	pool.SetDonors()
	reqNoDonor := httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/empty.mp4", nil)
	recNoDonor := httptest.NewRecorder()
	mgr2.ServeHTTP(recNoDonor, reqNoDonor)
	if recNoDonor.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with zero donors, got %d", recNoDonor.Code)
	}
}

// --- Throttled Range HTTP Test Server + Real In-Process SOCKS5 Harness ---

// NewThrottledRangeServer serves deterministic media bytes with HTTP Range support
// and a per-connection byte/sec bandwidth cap (simulating slow cellular links).
func NewThrottledRangeServer(totalBytes int64, bytesPerSec int64) (*httptest.Server, []byte) {
	payload := makeTestPayload(totalBytes)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "video/mp4")

		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.FormatInt(totalBytes, 10))
			w.WriteHeader(http.StatusOK)
			return
		}

		start, end, hasRange, err := ParseHTTPRange(r.Header.Get("Range"), totalBytes)
		if err != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", totalBytes))
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}

		length := end - start + 1
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		if hasRange {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, totalBytes))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}

		// Pace writes cleanly at bytesPerSec per request to simulate throttled radio.
		const burst = 16 * 1024
		offset := start
		interval := time.Duration(float64(time.Second) * float64(burst) / float64(bytesPerSec))
		for offset <= end {
			chunkEnd := offset + burst - 1
			if chunkEnd > end {
				chunkEnd = end
			}
			if _, wErr := w.Write(payload[offset : chunkEnd+1]); wErr != nil {
				return
			}
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			offset = chunkEnd + 1
			if offset <= end && bytesPerSec > 0 {
				t := time.NewTimer(interval)
				select {
				case <-r.Context().Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}
	}))
	return srv, payload
}

// startTestSocks5Donor starts a lightweight RFC 1928/1929 SOCKS5 proxy on loopback
// enforcing boostnet/<secret> auth and optional bandwidth cap per connection.
func startTestSocks5Donor(t *testing.T, id, secret string, bytesPerSec int64) (*discovery.DonorNode, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("socks listen: %v", err)
	}
	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	var connsMu sync.Mutex
	openConns := make(map[net.Conn]struct{})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				select {
				case <-stopCh:
					return
				default:
					return
				}
			}
			connsMu.Lock()
			openConns[c] = struct{}{}
			connsMu.Unlock()
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer func() {
					connsMu.Lock()
					delete(openConns, conn)
					connsMu.Unlock()
					_ = conn.Close()
				}()
				serveTestSocksConn(conn, secret, bytesPerSec)
			}(c)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	node := &discovery.DonorNode{
		ID:        id,
		IP:        net.ParseIP("127.0.0.1"),
		SocksPort: tcpAddr.Port,
		State:     "ACTIVE",
		Paired:    true,
		Carrier:   "SimCarrier",
		Tech:      "5G",
	}
	stopFn := func() {
		close(stopCh)
		_ = ln.Close()
		connsMu.Lock()
		for c := range openConns {
			_ = c.Close()
		}
		connsMu.Unlock()
		wg.Wait()
	}
	return node, stopFn
}

func serveTestSocksConn(conn net.Conn, expectedSecret string, bytesPerSec int64) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(conn, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	_, _ = conn.Write([]byte{0x05, 0x02}) // RFC 1929 username/password

	authHdr := make([]byte, 2)
	if _, err := io.ReadFull(conn, authHdr); err != nil {
		return
	}
	uLen := int(authHdr[1])
	uBuf := make([]byte, uLen)
	if _, err := io.ReadFull(conn, uBuf); err != nil {
		return
	}
	pLenBuf := make([]byte, 1)
	if _, err := io.ReadFull(conn, pLenBuf); err != nil {
		return
	}
	pBuf := make([]byte, int(pLenBuf[0]))
	if _, err := io.ReadFull(conn, pBuf); err != nil {
		return
	}
	if string(uBuf) != "boostnet" || string(pBuf) != expectedSecret {
		_, _ = conn.Write([]byte{0x01, 0x01})
		return
	}
	_, _ = conn.Write([]byte{0x01, 0x00})

	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[1] != 0x01 {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		ip := make([]byte, 4)
		_, _ = io.ReadFull(conn, ip)
		host = net.IP(ip).String()
	case 0x03:
		l := make([]byte, 1)
		_, _ = io.ReadFull(conn, l)
		dom := make([]byte, int(l[0]))
		_, _ = io.ReadFull(conn, dom)
		host = string(dom)
	case 0x04:
		ip := make([]byte, 16)
		_, _ = io.ReadFull(conn, ip)
		host = net.IP(ip).String()
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBuf); err != nil {
		return
	}
	port := int(portBuf[0])<<8 | int(portBuf[1])

	up, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})

	go func() {
		_, _ = io.Copy(up, conn)
		_ = up.Close()
	}()
	if bytesPerSec <= 0 {
		_, _ = io.Copy(conn, up)
		return
	}
	buf := make([]byte, 16*1024)
	for {
		n, rErr := up.Read(buf)
		if n > 0 {
			if _, wErr := conn.Write(buf[:n]); wErr != nil {
				return
			}
			delay := time.Duration(float64(time.Second) * float64(n) / float64(bytesPerSec))
			if delay > time.Millisecond {
				time.Sleep(delay)
			}
		}
		if rErr != nil {
			return
		}
	}
}

type socksPool struct {
	mu     sync.RWMutex
	donors []*discovery.DonorNode
}

func (p *socksPool) Set(list ...*discovery.DonorNode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.donors = append([]*discovery.DonorNode(nil), list...)
}

func (p *socksPool) GetActiveDonors() []*discovery.DonorNode {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*discovery.DonorNode, len(p.donors))
	copy(out, p.donors)
	return out
}

func TestThrottledHarnessScalingSeekAndGoroutineBaseline(t *testing.T) {
	const totalBytes int64 = 2 * 1024 * 1024 // 2 MB test media
	const perConnCap int64 = 350 * 1024      // ~2.8 Mbps per donor cap

	origin, payload := NewThrottledRangeServer(totalBytes, perConnCap)
	defer origin.Close()

	const secret = "testsecret123"
	d1, stop1 := startTestSocks5Donor(t, "donor_sim_1", secret, 0)
	defer stop1()
	d2, stop2 := startTestSocks5Donor(t, "donor_sim_2", secret, 0)
	defer stop2()
	d3, stop3 := startTestSocks5Donor(t, "donor_sim_3", secret, 0)
	defer stop3()

	pool := &socksPool{}
	cfg := DefaultConfig()
	cfg.ChunkSize = MinChunkSizeBytes // 128 KB chunks for fast multi-donor split over 2 MB
	cfg.MaxInFlightPerDonor = 1       // 1 stream per donor makes scaling 1->2->3 clear
	cfg.AllowPrivateTargets = true
	cfg.PollInterval = 25 * time.Millisecond

	fetcher := NewSOCKS5Fetcher(secret, true)
	defer fetcher.Close()
	mgr := NewManager(pool, fetcher, cfg)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stream":
			mgr.ServeHTTP(w, r)
		case "/stream/stats":
			mgr.HandleStats(w, r)
		}
	}))
	defer api.Close()

	measure := func(label string, donors ...*discovery.DonorNode) float64 {
		pool.Set(donors...)
		start := time.Now()
		resp, err := http.Get(api.URL + "/stream?url=" + origin.URL + "/demo.mp4")
		if err != nil {
			t.Fatalf("%s GET error: %v", label, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s ReadAll error: %v", label, err)
		}
		if !bytes.Equal(body, payload) {
			t.Fatalf("%s body mismatch: got %d want %d", label, len(body), len(payload))
		}
		mbps := (float64(len(body)) * 8.0) / (time.Since(start).Seconds() * 1_000_000.0)
		t.Logf("[Harness] %s: %.2f Mbps (elapsed %v)", label, mbps, time.Since(start))
		return mbps
	}

	mbps1 := measure("1 donor", d1)
	mbps2 := measure("2 donors", d1, d2)
	mbps3 := measure("3 donors", d1, d2, d3)
	if mbps2 <= mbps1*1.4 {
		t.Fatalf("expected 2 donors (%.2f Mbps) to substantially beat 1 donor (%.2f Mbps)", mbps2, mbps1)
	}
	if mbps3 <= mbps2*1.2 {
		t.Fatalf("expected 3 donors (%.2f Mbps) to beat 2 donors (%.2f Mbps)", mbps3, mbps2)
	}

	// Drop donor 2 mid-stream and verify continuity.
	pool.Set(d1, d2, d3)
	go func() {
		time.Sleep(350 * time.Millisecond)
		pool.Set(d1, d3)
	}()
	respDrop, err := http.Get(api.URL + "/stream?url=" + origin.URL + "/demo.mp4")
	if err != nil {
		t.Fatalf("mid-stream drop GET: %v", err)
	}
	dropBody, _ := io.ReadAll(respDrop.Body)
	respDrop.Body.Close()
	if !bytes.Equal(dropBody, payload) {
		t.Fatalf("mid-stream drop altered bytes: got %d want %d", len(dropBody), len(payload))
	}

	// Seeking forward and backward via Range headers.
	for _, rng := range []string{"bytes=1500000-1899999", "bytes=200000-499999"} {
		seekReq, _ := http.NewRequest(http.MethodGet, api.URL+"/stream?url="+origin.URL+"/demo.mp4", nil)
		seekReq.Header.Set("Range", rng)
		sResp, sErr := http.DefaultClient.Do(seekReq)
		if sErr != nil || sResp.StatusCode != http.StatusPartialContent {
			t.Fatalf("seek %s failed: status=%v err=%v", rng, sResp, sErr)
		}
		gotRange, _ := io.ReadAll(sResp.Body)
		sResp.Body.Close()
		s, e, _, _ := ParseHTTPRange(rng, totalBytes)
		if !bytes.Equal(gotRange, payload[s:e+1]) {
			t.Fatalf("seek %s content mismatch", rng)
		}
	}

	// Client disconnect mid-stream: confirm in-flight fetchers & goroutines return to baseline.
	time.Sleep(100 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	cancelCtx, cancel := context.WithCancel(context.Background())
	abortReq, _ := http.NewRequestWithContext(cancelCtx, http.MethodGet, api.URL+"/stream?url="+origin.URL+"/demo.mp4", nil)
	abortResp, err := http.DefaultClient.Do(abortReq)
	if err != nil {
		t.Fatalf("abort stream open: %v", err)
	}
	tmp := make([]byte, 32*1024)
	_, _ = io.ReadFull(abortResp.Body, tmp)
	cancel()
	abortResp.Body.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.ActiveFetchers() == 0 && runtime.NumGoroutine() <= baseline+2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if mgr.ActiveFetchers() != 0 {
		t.Fatalf("expected 0 active fetchers after client abort, got %d", mgr.ActiveFetchers())
	}
	if gotG := runtime.NumGoroutine(); gotG > baseline+2 {
		t.Fatalf("possible goroutine leak: baseline=%d after=%d", baseline, gotG)
	}

	// Verify /stream/stats returns valid JSON structure.
	stResp, err := http.Get(api.URL + "/stream/stats")
	if err != nil {
		t.Fatalf("/stream/stats GET error: %v", err)
	}
	defer stResp.Body.Close()
	var parsed StreamStats
	if err := json.NewDecoder(stResp.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode /stream/stats: %v", err)
	}
	if len(parsed.Donors) == 0 || len(parsed.History) != DefaultHistorySeconds {
		t.Fatalf("unexpected /stream/stats payload: donors=%d history=%d", len(parsed.Donors), len(parsed.History))
	}
	if strings.TrimSpace(parsed.URL) == "" {
		t.Fatalf("expected URL recorded in /stream/stats")
	}
}

func makeTestPayload(n int64) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 7) & 0xFF)
	}
	return b
}
