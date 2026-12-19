package ipc

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"boostnet-client/pkg/diagnostics"
	"boostnet-client/pkg/discovery"
	"boostnet-client/pkg/downloader"
	"boostnet-client/pkg/pairing"
	"boostnet-client/pkg/proxy"
	"boostnet-client/pkg/streamer"
)

type HandoffRequest struct {
	URL       string `json:"url"`
	Filename  string `json:"filename"`
	Cookie    string `json:"cookie"`
	UserAgent string `json:"userAgent"`
	Referer   string `json:"referer"`
	AuthToken string `json:"token"`
}

type DownloadStatus struct {
	URL        string  `json:"url"`
	Filename   string  `json:"filename"`
	OutputPath string  `json:"output_path"`
	DoneBytes  int64   `json:"done_bytes"`
	TotalBytes int64   `json:"total_bytes"`
	Mbps       float64 `json:"mbps"`
	Status     string  `json:"status"`
	Error      string  `json:"error,omitempty"`
	StartedAt  string  `json:"started_at"`
}

type Server struct {
	dl         *downloader.Downloader
	session    *pairing.Session
	pool       *discovery.Pool
	diagEngine *diagnostics.Engine
	proxySrv   *proxy.Server
	streamMgr  *streamer.Manager
	authToken  string
	server     *http.Server
	dlMu       sync.RWMutex
	lastDl     *DownloadStatus
}

func New(dl *downloader.Downloader, session *pairing.Session, pool *discovery.Pool, diagEngine *diagnostics.Engine, proxySrv *proxy.Server) *Server {
	authToken := ""
	secret := ""
	if session != nil {
		secret = session.MasterSecret
		if len(session.MasterSecret) >= 16 {
			authToken = session.MasterSecret[:16]
		}
	}
	sm := streamer.NewManager(pool, streamer.NewSOCKS5Fetcher(secret, false), streamer.DefaultConfig())
	return &Server{
		dl:         dl,
		session:    session,
		pool:       pool,
		diagEngine: diagEngine,
		proxySrv:   proxySrv,
		streamMgr:  sm,
		authToken:  authToken,
	}
}

// SetStreamer overrides the default rolling-buffer stream manager (useful for tests/harnesses).
func (s *Server) SetStreamer(sm *streamer.Manager) {
	s.streamMgr = sm
}

func (s *Server) Start(port int) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleDashboard)
	mux.HandleFunc("/rpc/download", s.handleDownload)
	mux.HandleFunc("/rpc/status", s.handleStatus)
	mux.HandleFunc("/rpc/donors", s.handleDonors)
	mux.HandleFunc("/rpc/diagnose", s.handleDiagnose)
	mux.HandleFunc("/rpc/telemetry", s.handleTelemetry)
	mux.HandleFunc("/stream", s.handleStream)
	mux.HandleFunc("/stream/stats", s.handleStreamStats)
	mux.HandleFunc("/assets/relay-banner.jpg", s.handleRelayBanner)

	s.server = &http.Server{
		Addr:    fmt.Sprintf("127.0.0.1:%d", port),
		Handler: mux,
	}

	go func() {
		log.Printf("[IPC] Extension RPC loopback listening on 127.0.0.1:%d", port)
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[IPC] Server error: %v", err)
		}
	}()

	return nil
}

func (s *Server) Stop() {
	if s.streamMgr != nil {
		s.streamMgr.CancelActive()
	}
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if err := s.server.Shutdown(ctx); err != nil {
			_ = s.server.Close()
		}
	}
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if s.streamMgr == nil {
		http.Error(w, `{"error":"streamer not initialized"}`, http.StatusServiceUnavailable)
		return
	}
	s.streamMgr.ServeHTTP(w, r)
}

func (s *Server) handleStreamStats(w http.ResponseWriter, r *http.Request) {
	if s.streamMgr == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"active":false,"donors":[],"recent_chunks":[],"history":[]}`))
		return
	}
	s.streamMgr.HandleStats(w, r)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ready",
		"version": "2.0.0",
	})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req HandoffRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Verify ephemeral auth token
	if s.authToken != "" && req.AuthToken != s.authToken {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if req.URL == "" {
		http.Error(w, "Missing URL", http.StatusBadRequest)
		return
	}

	// Determine output path in user's Downloads directory
	userHome, _ := os.UserHomeDir()
	outDir := filepath.Join(userHome, "Downloads")
	filename := req.Filename
	if filename == "" {
		parts := strings.Split(req.URL, "/")
		filename = parts[len(parts)-1]
		if filename == "" || strings.Contains(filename, "?") {
			filename = "boostnet_download.bin"
		}
	}
	outPath := filepath.Join(outDir, filename)

	headers := make(map[string]string)
	if req.Cookie != "" {
		headers["Cookie"] = req.Cookie
	}
	if req.UserAgent != "" {
		headers["User-Agent"] = req.UserAgent
	} else {
		headers["User-Agent"] = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) BoostNet/2.0"
	}
	if req.Referer != "" {
		headers["Referer"] = req.Referer
	}

	started := time.Now()
	s.dlMu.Lock()
	s.lastDl = &DownloadStatus{
		URL:        req.URL,
		Filename:   filename,
		OutputPath: outPath,
		Status:     "running",
		StartedAt:  started.Format("15:04:05"),
	}
	s.dlMu.Unlock()

	go func() {
		dlReq := downloader.DownloadRequest{
			URL:        req.URL,
			OutputFile: outPath,
			Headers:    headers,
		}
		log.Printf("[IPC] Starting accelerated download for: %s -> %s", req.URL, outPath)
		err := s.dl.DownloadFile(context.Background(), dlReq, func(done, total int64) {
			elapsed := time.Since(started).Seconds()
			mbps := 0.0
			if elapsed > 0.05 {
				mbps = (float64(done) * 8.0) / (elapsed * 1_000_000.0)
			}
			s.dlMu.Lock()
			if s.lastDl != nil && s.lastDl.OutputPath == outPath {
				s.lastDl.DoneBytes = done
				s.lastDl.TotalBytes = total
				s.lastDl.Mbps = mbps
			}
			s.dlMu.Unlock()
		})
		s.dlMu.Lock()
		if s.lastDl != nil && s.lastDl.OutputPath == outPath {
			if err != nil {
				s.lastDl.Status = "failed"
				s.lastDl.Error = err.Error()
			} else {
				s.lastDl.Status = "completed"
				if s.lastDl.TotalBytes > 0 {
					s.lastDl.DoneBytes = s.lastDl.TotalBytes
				}
			}
		}
		s.dlMu.Unlock()
		if err != nil {
			log.Printf("[IPC] Download failed: %v", err)
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "started",
		"output": outPath,
	})
}

func (s *Server) handleDonors(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	donors := []*discovery.DonorNode{}
	if s.pool != nil {
		donors = s.pool.GetAllDonors()
	}
	_ = json.NewEncoder(w).Encode(donors)
}

func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	donors := []*discovery.DonorNode{}
	if s.pool != nil {
		donors = s.pool.GetAllDonors()
	}
	var diags []diagnostics.DiagnosticReport
	if s.diagEngine != nil {
		diags = s.diagEngine.DiagnoseAll()
	}
	var proxySnap proxy.ProxySnapshot
	if s.proxySrv != nil {
		proxySnap = s.proxySrv.Snapshot()
	}
	s.dlMu.RLock()
	var dlCopy *DownloadStatus
	if s.lastDl != nil {
		cp := *s.lastDl
		dlCopy = &cp
	}
	s.dlMu.RUnlock()

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"donors":      donors,
		"diagnostics": diags,
		"proxy":       proxySnap,
		"download":    dlCopy,
	})
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/qr" {
		http.NotFound(w, r)
		return
	}

	payload := ""
	pin := ""
	confirmCode := ""
	if s.session != nil {
		payload, _ = s.session.QRPayloadJSON()
		pin = s.session.NumericPIN()
		confirmCode = s.session.VisualConfirmationCode()
	}

	payloadJSON, _ := json.Marshal(payload)
	tokenJSON, _ := json.Marshal(s.authToken)

	page := dashboardHTML
	page = strings.ReplaceAll(page, "__PIN__", pin)
	page = strings.ReplaceAll(page, "__VERIFY__", confirmCode)
	page = strings.ReplaceAll(page, "__PAYLOAD__", payload)
	page = strings.ReplaceAll(page, "__PAYLOAD_JSON__", string(payloadJSON))
	page = strings.ReplaceAll(page, "__TOKEN_JSON__", string(tokenJSON))

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(page))
}

//go:embed dashboard.html
var dashboardHTML string

//go:embed assets/relay-banner.jpg
var relayBannerJPG []byte

func (s *Server) handleRelayBanner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(relayBannerJPG)
}

func (s *Server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.diagEngine != nil {
		jsonStr, err := s.diagEngine.DiagnoseJSON()
		if err == nil {
			_, _ = w.Write([]byte(jsonStr))
			return
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "diagnostics unavailable"})
}
