package downloader

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"boostnet-client/pkg/discovery"
	"golang.org/x/net/proxy"
)

type DownloadRequest struct {
	URL        string            `json:"url"`
	OutputFile string            `json:"outputFile"`
	Headers    map[string]string `json:"headers"`
}

type ChunkJob struct {
	Index int
	Start int64
	End   int64
}

type Downloader struct {
	pool       *discovery.Pool
	authSecret string
}

func New(pool *discovery.Pool, authSecret string) *Downloader {
	return &Downloader{
		pool:       pool,
		authSecret: authSecret,
	}
}

func (d *Downloader) newDonorHTTPClient(donor *discovery.DonorNode, timeout time.Duration) *http.Client {
	if donor == nil || donor.IP == nil {
		return &http.Client{Timeout: timeout}
	}
	socksAddr := fmt.Sprintf("%s:%d", donor.IP.String(), donor.SocksPort)
	proxyPwd := d.authSecret
	if proxyPwd == "" {
		proxyPwd = "password"
	}
	dialer, err := proxy.SOCKS5("tcp", socksAddr, &proxy.Auth{
		User:     "boostnet",
		Password: proxyPwd,
	}, proxy.Direct)
	if err != nil {
		return &http.Client{Timeout: timeout}
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.Dial(network, addr)
			},
		},
		Timeout: timeout,
	}
}

// ProbeTarget checks if the URL supports byte ranges and returns the total file size.
// Fallback: If HEAD returns non-200 or lacks Accept-Ranges, sends GET with Range: bytes=0-0.
func (d *Downloader) ProbeTarget(ctx context.Context, targetURL string, headers map[string]string) (int64, bool, error) {
	var donors []*discovery.DonorNode
	if d.pool != nil {
		donors = d.pool.GetActiveDonors()
	}
	var client *http.Client
	if len(donors) > 0 {
		client = d.newDonorHTTPClient(donors[0], 15*time.Second)
	} else {
		client = &http.Client{Timeout: 15 * time.Second}
	}

	// 1. Try HEAD probe
	headReq, err := http.NewRequestWithContext(ctx, "HEAD", targetURL, nil)
	if err == nil {
		for k, v := range headers {
			headReq.Header.Set(k, v)
		}
		resp, err := client.Do(headReq)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				acceptRanges := resp.Header.Get("Accept-Ranges")
				contentLen := resp.ContentLength
				if acceptRanges == "bytes" && contentLen > 0 {
					return contentLen, true, nil
				}
			}
		}
	}

	// 2. Probe Fallback: GET Range: bytes=0-0
	log.Printf("[Downloader] HEAD probe did not confirm range support. Falling back to GET Range: bytes=0-0 probe...")
	rangeReq, err := http.NewRequestWithContext(ctx, "GET", targetURL, nil)
	if err != nil {
		return 0, false, err
	}
	for k, v := range headers {
		rangeReq.Header.Set(k, v)
	}
	rangeReq.Header.Set("Range", "bytes=0-0")

	resp, err := client.Do(rangeReq)
	if err != nil {
		return 0, false, fmt.Errorf("range probe failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		// Format: bytes 0-0/104857600
		re := regexp.MustCompile(`bytes \d+-\d+/(\d+)`)
		match := re.FindStringSubmatch(cr)
		if len(match) > 1 {
			total, err := strconv.ParseInt(match[1], 10, 64)
			if err == nil && total > 0 {
				return total, true, nil
			}
		}
	}

	if resp.StatusCode == http.StatusOK {
		return resp.ContentLength, false, nil
	}

	return 0, false, fmt.Errorf("unexpected status code during probe: %d", resp.StatusCode)
}

// DownloadFile slices the target file into dynamic chunks and streams concurrently
// across all connected donor SOCKS5 proxies, falling back to single-stream when ranges are unsupported.
func (d *Downloader) DownloadFile(ctx context.Context, req DownloadRequest, progressCb func(int64, int64)) error {
	donors := d.pool.GetActiveDonors()
	if len(donors) == 0 {
		return fmt.Errorf("no active donor phones available for download acceleration")
	}

	totalSize, supportsRanges, err := d.ProbeTarget(ctx, req.URL, req.Headers)
	if err != nil {
		return fmt.Errorf("target URL probe failed: %w", err)
	}

	if !supportsRanges || totalSize <= 0 {
		log.Printf("[Downloader] Server does not support byte ranges; using single-stream donor relay for %s", req.URL)
		return d.downloadSingleStream(ctx, d.newDonorHTTPClient(donors[0], 120*time.Second), req, totalSize, progressCb)
	}

	// Prepare output file
	out, err := os.Create(req.OutputFile)
	if err != nil {
		return fmt.Errorf("failed to create destination file: %w", err)
	}
	defer out.Close()

	// Pre-allocate file size
	if err := out.Truncate(totalSize); err != nil {
		return fmt.Errorf("failed to pre-allocate file: %w", err)
	}

	// Chunk size between 1MB and 8MB based on file size and active donor count
	chunkSize := int64(8 * 1024 * 1024)
	if totalSize/int64(len(donors)*4) < chunkSize {
		chunkSize = int64(4 * 1024 * 1024)
	}
	if totalSize < chunkSize {
		chunkSize = totalSize
	}

	var jobs []ChunkJob
	var offset int64 = 0
	idx := 0
	for offset < totalSize {
		end := offset + chunkSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		jobs = append(jobs, ChunkJob{
			Index: idx,
			Start: offset,
			End:   end,
		})
		offset = end + 1
		idx++
	}

	jobChan := make(chan ChunkJob, len(jobs))
	for _, j := range jobs {
		jobChan <- j
	}
	close(jobChan)

	var downloadedBytes atomic.Int64
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup

	// Concurrency: 2 worker goroutines per phone donor
	workersPerDonor := 2
	for donorIdx, donor := range donors {
		for w := 0; w < workersPerDonor; w++ {
			wg.Add(1)
			go func(dNode *discovery.DonorNode, workerID int) {
				defer wg.Done()
				httpClient := d.newDonorHTTPClient(dNode, 60*time.Second)

				for job := range jobChan {
					select {
					case <-ctx.Done():
						return
					default:
					}

					var chunkErr error
					for attempt := 0; attempt < 3; attempt++ {
						chunkErr = downloadChunk(ctx, httpClient, req.URL, req.Headers, job, out, &downloadedBytes, totalSize, progressCb)
						if chunkErr == nil {
							break
						}
						log.Printf("[Downloader] Donor %s worker %d attempt %d failed chunk %d (%d-%d): %v",
							dNode.ID, workerID, attempt+1, job.Index, job.Start, job.End, chunkErr)
						// Rotate to another donor if available on retry
						if len(donors) > 1 {
							httpClient = d.newDonorHTTPClient(donors[(donorIdx+attempt+1)%len(donors)], 60*time.Second)
						}
					}
					if chunkErr != nil {
						errOnce.Do(func() { firstErr = fmt.Errorf("chunk %d (%d-%d) failed: %w", job.Index, job.Start, job.End, chunkErr) })
						return
					}
				}
			}(donor, donorIdx*workersPerDonor+w)
		}
	}

	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	log.Printf("[Downloader] Download completed successfully: %s (%d bytes)", req.OutputFile, totalSize)
	return nil
}

func (d *Downloader) downloadSingleStream(
	ctx context.Context,
	client *http.Client,
	req DownloadRequest,
	totalSize int64,
	progressCb func(int64, int64),
) error {
	httpReq, err := http.NewRequestWithContext(ctx, "GET", req.URL, nil)
	if err != nil {
		return err
	}
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	if totalSize <= 0 {
		totalSize = resp.ContentLength
	}

	out, err := os.Create(req.OutputFile)
	if err != nil {
		return err
	}
	defer out.Close()

	buf := make([]byte, 64*1024)
	var written int64
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				return wErr
			}
			written += int64(n)
			if progressCb != nil {
				progressCb(written, totalSize)
			}
		}
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			return rErr
		}
	}
	log.Printf("[Downloader] Single-stream download completed: %s (%d bytes)", req.OutputFile, written)
	return nil
}

func downloadChunk(
	ctx context.Context,
	client *http.Client,
	url string,
	headers map[string]string,
	job ChunkJob,
	outFile *os.File,
	downloadedBytes *atomic.Int64,
	totalSize int64,
	progressCb func(int64, int64),
) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", job.Start, job.End))

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("unexpected status code for range request: %d", resp.StatusCode)
	}

	buf := make([]byte, 64*1024)
	currentOffset := job.Start

	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			_, wErr := outFile.WriteAt(buf[:n], currentOffset)
			if wErr != nil {
				return fmt.Errorf("write error: %w", wErr)
			}
			currentOffset += int64(n)
			newTotal := downloadedBytes.Add(int64(n))
			if progressCb != nil {
				progressCb(newTotal, totalSize)
			}
		}
		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			return rErr
		}
	}

	expectedEnd := job.End + 1
	if currentOffset != expectedEnd {
		return fmt.Errorf("incomplete chunk: wrote up to %d, expected %d", currentOffset, expectedEnd)
	}
	return nil
}
