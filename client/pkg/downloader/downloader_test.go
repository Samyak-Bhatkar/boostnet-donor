package downloader

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestProbeTargetAndChunkDownload(t *testing.T) {
	payload := bytes.Repeat([]byte("BoostNet5GPayload!"), 4096) // 73,728 bytes

	rangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		if strings.HasPrefix(rng, "bytes=") {
			parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			if end >= len(payload) {
				end = len(payload) - 1
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[start : end+1])
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer rangeSrv.Close()

	noRangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer noRangeSrv.Close()

	dl := New(nil, "secret")
	ctx := context.Background()

	// 1. Verify range server probe
	sz, ranges, err := dl.ProbeTarget(ctx, rangeSrv.URL, nil)
	if err != nil || !ranges || sz != int64(len(payload)) {
		t.Fatalf("expected ranges=true size=%d, got ranges=%v size=%d err=%v", len(payload), ranges, sz, err)
	}

	// 2. Verify non-range server probe falls back cleanly
	sz2, ranges2, err := dl.ProbeTarget(ctx, noRangeSrv.URL, nil)
	if err != nil || ranges2 || sz2 != int64(len(payload)) {
		t.Fatalf("expected ranges=false size=%d, got ranges=%v size=%d err=%v", len(payload), ranges2, sz2, err)
	}

	// 3. Verify chunked download reassembly
	tmpDir := t.TempDir()
	outChunked := filepath.Join(tmpDir, "chunked.bin")
	f, err := os.Create(outChunked)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(len(payload))); err != nil {
		t.Fatal(err)
	}
	mid := int64(len(payload) / 2)
	var downloaded atomic.Int64
	if err := downloadChunk(ctx, rangeSrv.Client(), rangeSrv.URL, nil, ChunkJob{Index: 0, Start: 0, End: mid - 1}, f, &downloaded, int64(len(payload)), nil); err != nil {
		t.Fatalf("chunk 0 failed: %v", err)
	}
	if err := downloadChunk(ctx, rangeSrv.Client(), rangeSrv.URL, nil, ChunkJob{Index: 1, Start: mid, End: int64(len(payload)) - 1}, f, &downloaded, int64(len(payload)), nil); err != nil {
		t.Fatalf("chunk 1 failed: %v", err)
	}
	f.Close()

	got, err := os.ReadFile(outChunked)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("chunked reassembly mismatch (got len=%d, want=%d)", len(got), len(payload))
	}

	// 4. Verify single-stream fallback
	outSingle := filepath.Join(tmpDir, "single.bin")
	if err := dl.downloadSingleStream(ctx, noRangeSrv.Client(), DownloadRequest{
		URL:        noRangeSrv.URL,
		OutputFile: outSingle,
	}, int64(len(payload)), nil); err != nil {
		t.Fatalf("single-stream failed: %v", err)
	}
	gotSingle, err := os.ReadFile(outSingle)
	if err != nil || !bytes.Equal(gotSingle, payload) {
		t.Fatalf("single-stream payload mismatch")
	}
}
