package ipc

import (
	"context"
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

const dashboardHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>BoostNet 2.0 - Live Multipath Dashboard</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif; }
  body { background: #0B1120; color: #F8FAFC; min-height: 100vh; padding: 24px; }
  .grid { max-width: 1120px; margin: 0 auto; display: grid; grid-template-columns: 360px 1fr; gap: 20px; align-items: start; }
  @media (max-width: 860px) { .grid { grid-template-columns: 1fr; } }
  .card { background: #1E293B; border: 1px solid #334155; border-radius: 16px; padding: 24px; box-shadow: 0 10px 25px -5px rgba(0,0,0,0.45); margin-bottom: 20px; }
  h1 { font-size: 22px; font-weight: 700; color: #38BDF8; margin-bottom: 4px; }
  h2 { font-size: 16px; font-weight: 700; color: #E2E8F0; margin-bottom: 12px; display: flex; justify-content: space-between; align-items: center; }
  p.subtitle { color: #94A3B8; font-size: 13px; margin-bottom: 16px; }
  .qr-box { background: #FFFFFF; padding: 14px; border-radius: 12px; display: inline-block; margin-bottom: 16px; }
  .badges { display: flex; gap: 10px; justify-content: center; margin-bottom: 14px; }
  .badge { background: #0F172A; border: 1px solid #334155; border-radius: 8px; padding: 8px 14px; flex: 1; }
  .badge-label { font-size: 10px; text-transform: uppercase; letter-spacing: 0.5px; color: #94A3B8; margin-bottom: 2px; }
  .badge-val { font-size: 18px; font-weight: 700; color: #38BDF8; font-family: monospace; }
  .payload-box { background: #0F172A; border: 1px solid #334155; border-radius: 8px; padding: 10px; text-align: left; font-size: 11px; color: #94A3B8; font-family: monospace; word-break: break-all; margin-bottom: 12px; }
  .btn { background: #38BDF8; color: #0F172A; border: none; font-weight: 600; padding: 10px 14px; border-radius: 8px; cursor: pointer; font-size: 13px; }
  .btn:hover { background: #0284C7; color: #FFF; }
  .btn-sec { background: #334155; color: #F8FAFC; }
  .btn-sec:hover { background: #475569; }
  .status-pill { display: inline-flex; align-items: center; gap: 6px; padding: 6px 12px; border-radius: 20px; font-size: 12px; font-weight: 600; background: #064E3B; color: #34D399; margin-top: 14px; }
  .pulse { width: 8px; height: 8px; background: currentColor; border-radius: 50%; animation: blink 1.5s infinite; }
  @keyframes blink { 0%, 100% { opacity: 1; } 50% { opacity: 0.35; } }
  .metrics { display: grid; grid-template-columns: repeat(3, 1fr); gap: 12px; margin-bottom: 18px; }
  .metric { background: #0F172A; border: 1px solid #334155; border-radius: 12px; padding: 14px; }
  .metric-val { font-size: 26px; font-weight: 700; color: #38BDF8; font-family: monospace; }
  .metric-lbl { font-size: 12px; color: #94A3B8; margin-top: 4px; }
  .donor-row { background: #0F172A; border: 1px solid #334155; border-radius: 10px; padding: 12px 14px; margin-bottom: 8px; display: flex; justify-content: space-between; align-items: center; }
  .pill { padding: 3px 8px; border-radius: 12px; font-size: 11px; font-weight: 600; }
  .ok { background: #064E3B; color: #34D399; }
  .warn { background: #78350F; color: #FCD34D; }
  .input-row { display: flex; gap: 8px; margin-bottom: 10px; }
  input[type="text"] { flex: 1; background: #0F172A; border: 1px solid #334155; color: #F8FAFC; padding: 10px 12px; border-radius: 8px; font-size: 13px; }
  .bar-bg { width: 100%; height: 10px; background: #0F172A; border-radius: 99px; overflow: hidden; margin: 10px 0 6px; border: 1px solid #334155; }
  .bar-fill { height: 100%; width: 0%; background: linear-gradient(90deg, #38BDF8, #34D399); transition: width 0.3s; }
  .routes { font-family: monospace; font-size: 12px; max-height: 220px; overflow-y: auto; }
  .route-item { display: flex; justify-content: space-between; padding: 6px 8px; border-bottom: 1px solid #1E293B; background: #0F172A; }
  select { background: #0F172A; border: 1px solid #334155; color: #F8FAFC; padding: 10px 12px; border-radius: 8px; font-size: 13px; }
  video { width: 100%; max-height: 360px; border-radius: 10px; background: #020617; border: 1px solid #334155; margin-top: 8px; }
  .err-banner { display: none; background: #7F1D1D; border: 1px solid #EF4444; color: #FECACA; padding: 10px 12px; border-radius: 8px; font-size: 13px; margin: 10px 0; }
  .legend { display: flex; flex-wrap: wrap; gap: 10px; font-size: 12px; margin: 8px 0; color: #CBD5E1; }
  .legend-item { display: inline-flex; align-items: center; gap: 6px; background: #0F172A; border: 1px solid #334155; padding: 4px 8px; border-radius: 999px; }
  .swatch { width: 10px; height: 10px; border-radius: 2px; display: inline-block; }
  .chunk-strip { display: flex; flex-wrap: wrap; gap: 3px; margin-top: 8px; }
  .chunk-cell { width: 16px; height: 16px; border-radius: 3px; background: #334155; border: 1px solid #0F172A; }
  .chunk-hedged { outline: 2px solid #FACC15; }
  canvas.stream-canvas { width: 100%; height: 150px; background: #0F172A; border: 1px solid #334155; border-radius: 10px; display: block; margin-top: 8px; }
</style>
<script src="https://cdnjs.cloudflare.com/ajax/libs/qrcodejs/1.0.0/qrcode.min.js"></script>
</head>
<body>
<div class="grid">
  <div>
    <div class="card" style="text-align:center;">
      <h1>BoostNet Pairing</h1>
      <p class="subtitle">Scan with BoostNet Donor on your phones</p>
      <div class="qr-box"><div id="qrcode"></div></div>
      <div class="badges">
        <div class="badge"><div class="badge-label">PIN Code</div><div class="badge-val">__PIN__</div></div>
        <div class="badge"><div class="badge-label">Verify Code</div><div class="badge-val">__VERIFY__</div></div>
      </div>
      <div class="payload-box">__PAYLOAD__</div>
      <button class="btn" style="width:100%;" onclick="copySecret()">Copy Pairing Secret</button>
      <div><div class="status-pill" id="statusPill"><div class="pulse"></div><span id="donorCount">Waiting for phone...</span></div></div>
    </div>
  </div>

  <div>
    <div class="card">
      <h2><span>Live Multipath Relay</span><span style="font-size:12px;color:#94A3B8;">Proxy 127.0.0.1:8080</span></h2>
      <div class="metrics">
        <div class="metric"><div class="metric-val" id="liveMbps">0.00</div><div class="metric-lbl">Live Proxy Mbps (YouTube / Web)</div></div>
        <div class="metric"><div class="metric-val" id="totalRelayed">0.0 MB</div><div class="metric-lbl">Total Cellular Relayed</div></div>
        <div class="metric"><div class="metric-val" id="activeTunnels">0</div><div class="metric-lbl">Active Tunnels</div></div>
      </div>
      <div id="donorList"><p style="color:#94A3B8;font-size:13px;">No donor phones discovered yet.</p></div>
    </div>

    <div class="card">
      <h2><span>Live Stream Demo (Rolling Buffer)</span><span id="streamTotalBadge" style="font-size:13px;color:#38BDF8;font-family:monospace;">0.00 Mbps</span></h2>
      <div class="input-row">
        <input id="streamUrl" type="text" value="https://vjs.zencdn.net/v/oceans.mp4" placeholder="Direct MP4 URL (Accept-Ranges: bytes)..." />
        <select id="streamMode">
          <option value="all">All Active Phones</option>
        </select>
        <button class="btn" onclick="playStream()">Play Stream</button>
        <button class="btn btn-sec" onclick="stopStream()">Stop</button>
      </div>
      <div style="display:flex;gap:8px;flex-wrap:wrap;margin-bottom:8px;">
        <button class="btn btn-sec" onclick="setStreamPreset('https://vjs.zencdn.net/v/oceans.mp4')">Oceans MP4 (21.9 MB)</button>
        <button class="btn btn-sec" onclick="setStreamPreset('https://media.w3.org/2010/05/sintel/trailer_hd.mp4')">Sintel HD (~13.9 MB)</button>
        <button class="btn btn-sec" onclick="setStreamPreset('https://test-videos.co.uk/vids/jellyfish/mp4/h264/1080/Jellyfish_1080_10s_10MB.mp4')">Jellyfish 1080p (8.4 Mbps)</button>
        <button class="btn btn-sec" onclick="setStreamPreset('https://www.youtube.com/watch?v=dQw4w9WgXcQ')">Test YouTube Block</button>
      </div>
      <div id="streamError" class="err-banner"></div>
      <video id="streamVideo" controls playsinline preload="none"></video>
      <div class="bar-bg" style="position:relative;">
        <div id="streamPlayBar" class="bar-fill" style="width:0%;background:#38BDF8;"></div>
        <div id="streamBufBar" style="position:absolute;top:0;left:0;height:100%;width:0%;background:rgba(52,211,153,0.45);transition:width 0.3s;"></div>
      </div>
      <div id="streamMeta" style="font-size:12px;color:#94A3B8;">Idle — pick All Phones or Only 1 Phone and click Play Stream.</div>
      <div class="legend" id="streamLegend"></div>
      <canvas id="streamChart" class="stream-canvas" width="680" height="150"></canvas>
      <div style="font-size:11px;color:#94A3B8;margin-top:10px;">Recent 256 KB Chunks (color = donor phone, gold border = hedged tail rescue):</div>
      <div id="chunkMap" class="chunk-strip"></div>
    </div>

    <div class="card">
      <h2><span>Multi-Phone Accelerated Downloader</span><span style="font-size:12px;color:#34D399;">Range Split Across Bonded Phones</span></h2>
      <div class="input-row">
        <input id="dlUrl" type="text" value="https://speed.cloudflare.com/__down?bytes=10485760" placeholder="Paste file URL (.mp4, .zip, .bin)..." />
        <button class="btn" onclick="startDownload()">Accelerate</button>
      </div>
      <div style="display:flex;gap:8px;margin-bottom:8px;">
        <button class="btn btn-sec" onclick="setTestUrl('https://speed.cloudflare.com/__down?bytes=10485760')">10 MB Speed Test</button>
        <button class="btn btn-sec" onclick="setTestUrl('https://speed.cloudflare.com/__down?bytes=26214400')">25 MB Speed Test</button>
      </div>
      <div class="bar-bg"><div class="bar-fill" id="dlBar"></div></div>
      <div id="dlText" style="font-size:12px;color:#94A3B8;">Idle — ready to accelerate downloads across all active phones.</div>
    </div>

    <div class="card">
      <h2><span>Live Routing Stream</span><span style="font-size:12px;color:#94A3B8;">Per-domain / CDN split</span></h2>
      <div class="routes" id="routeList"><div style="color:#64748B;padding:8px;">Open YouTube or browse in Chrome/Edge to see domains routed through your phone(s)...</div></div>
    </div>
  </div>
</div>

<script>
  const payload = __PAYLOAD_JSON__;
  const rpcToken = __TOKEN_JSON__;
  try {
    new QRCode(document.getElementById("qrcode"), { text: payload, width: 170, height: 170, correctLevel: QRCode.CorrectLevel.M });
  } catch (e) {}

  function copySecret() {
    try { navigator.clipboard.writeText(JSON.parse(payload).secret); alert("Pairing secret copied!"); }
    catch(e) { navigator.clipboard.writeText(payload); }
  }
  function setTestUrl(u) { document.getElementById('dlUrl').value = u; startDownload(); }

  async function startDownload() {
    const url = document.getElementById('dlUrl').value.trim();
    if (!url) return;
    await fetch('/rpc/download', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ url, filename: 'boostnet_demo_' + Date.now() + '.bin', token: rpcToken })
    });
  }

  setInterval(async () => {
    try {
      const res = await fetch('/rpc/telemetry');
      const data = await res.json();
      const all = data.donors || [];
      const bonded = all.filter(d => d.paired && (d.state === 'ACTIVE' || d.state === 'THROTTLED'));
      const pill = document.getElementById('statusPill');
      const countEl = document.getElementById('donorCount');
      if (bonded.length > 0) {
        const labels = bonded.map(d => [d.carrier, d.tech].filter(Boolean).join(' ') || d.id).join(', ');
        countEl.innerText = bonded.length + ' Phone(s) Bonded (' + labels + ')';
        pill.style.background = '#064E3B'; pill.style.color = '#34D399';
      } else if (all.length > 0) {
        countEl.innerText = all.length + ' Phone(s) waiting / unpaired';
        pill.style.background = '#78350F'; pill.style.color = '#FCD34D';
      } else {
        countEl.innerText = 'Waiting for phone...';
      }

      const p = data.proxy || {};
      document.getElementById('liveMbps').innerText = (p.live_mbps || 0).toFixed(2);
      document.getElementById('totalRelayed').innerText = ((p.total_proxied_bytes || 0) / (1024*1024)).toFixed(2) + ' MB';
      document.getElementById('activeTunnels').innerText = p.active_tunnels || 0;

      const diagMap = {};
      (data.diagnostics || []).forEach(r => diagMap[r.node_id] = r);
      const listEl = document.getElementById('donorList');
      if (all.length === 0) {
        listEl.innerHTML = '<p style="color:#94A3B8;font-size:13px;">No donor phones discovered yet.</p>';
      } else {
        listEl.innerHTML = all.map(d => {
          const diag = diagMap[d.id];
          const verdict = diag ? diag.verdict : d.state;
          const rtt = diag && diag.local_rtt_ms ? diag.local_rtt_ms.toFixed(1) + ' ms' : '-';
          const badgeCls = (d.paired && d.state === 'ACTIVE' && (!diag || diag.verdict === 'OK')) ? 'ok' : 'warn';
          const net = [d.carrier, d.tech].filter(Boolean).join(' ') || 'Cellular';
          return '<div class="donor-row"><div><strong>' + d.id + '</strong> <span style="color:#94A3B8;font-size:12px;">(' + d.ip + ':' + d.port + ')</span><div style="font-size:12px;color:#38BDF8;margin-top:2px;">' + net + ' • RTT ' + rtt + '</div></div><span class="pill ' + badgeCls + '">' + d.state + ' / ' + verdict + '</span></div>';
        }).join('');
      }

      const dl = data.download;
      if (dl) {
        const pct = dl.total_bytes > 0 ? Math.min(100, (dl.done_bytes * 100 / dl.total_bytes)) : (dl.status === 'completed' ? 100 : 0);
        document.getElementById('dlBar').style.width = pct.toFixed(1) + '%';
        const mbDone = (dl.done_bytes / (1024*1024)).toFixed(2);
        const mbTot = dl.total_bytes > 0 ? (dl.total_bytes / (1024*1024)).toFixed(2) + ' MB' : 'streaming';
        document.getElementById('dlText').innerText = dl.status.toUpperCase() + ': ' + mbDone + ' / ' + mbTot + ' (' + dl.mbps.toFixed(2) + ' Mbps) -> ' + (dl.error || dl.output_path);
      }

      const routes = p.recent_routes || [];
      if (routes.length > 0) {
        document.getElementById('routeList').innerHTML = routes.map(rt =>
          '<div class="route-item"><span>[' + rt.ts + '] ' + rt.host + '</span><span style="color:' + (rt.via_proxy ? '#34D399' : '#94A3B8') + ';">' + rt.donor_id + ' (' + rt.carrier + ')</span></div>'
        ).join('');
      }

      const modeSel = document.getElementById('streamMode');
      const prevMode = modeSel.value || 'all';
      const opts = ['<option value="all">All Active Phones</option>'].concat(
        bonded.map(d => {
          const label = [d.carrier, d.tech].filter(Boolean).join(' ') || d.ip;
          return '<option value="single:' + d.id + '">Only ' + d.id + ' (' + label + ')</option>';
        })
      );
      modeSel.innerHTML = opts.join('');
      if ([...modeSel.options].some(o => o.value === prevMode)) {
        modeSel.value = prevMode;
      }
    } catch(e) {}
  }, 1000);

  const donorPalette = ['#38BDF8', '#34D399', '#F59E0B', '#A78BFA', '#F43F5E', '#2DD4BF'];
  const donorColorMap = {};
  function colorForDonor(id) {
    if (!donorColorMap[id]) {
      const idx = Object.keys(donorColorMap).length % donorPalette.length;
      donorColorMap[id] = donorPalette[idx];
    }
    return donorColorMap[id];
  }

  function showStreamErr(msg) {
    const el = document.getElementById('streamError');
    if (msg) {
      el.style.display = 'block';
      el.innerText = msg;
    } else {
      el.style.display = 'none';
      el.innerText = '';
    }
  }

  function setStreamPreset(u) {
    document.getElementById('streamUrl').value = u;
    playStream();
  }

  async function playStream() {
    const rawUrl = document.getElementById('streamUrl').value.trim();
    const mode = document.getElementById('streamMode').value || 'all';
    if (!rawUrl) { showStreamErr('Enter a direct MP4 URL.'); return; }
    showStreamErr('');
    const streamSrc = '/stream?url=' + encodeURIComponent(rawUrl) + '&mode=' + encodeURIComponent(mode) + '&t=' + Date.now();
    try {
      const probe = await fetch(streamSrc, { method: 'HEAD' });
      if (!probe.ok) {
        let msg = 'Stream unavailable (HTTP ' + probe.status + ')';
        try {
          const j = await fetch('/stream/stats').then(r => r.json());
          if (j && j.error) msg = j.error;
        } catch(_) {}
        showStreamErr(msg);
        return;
      }
    } catch (e) {
      showStreamErr('Failed to reach BoostNet streamer: ' + e);
      return;
    }
    const v = document.getElementById('streamVideo');
    v.src = streamSrc;
    v.load();
    v.play().catch(() => {});
  }

  function stopStream() {
    const v = document.getElementById('streamVideo');
    v.pause();
    v.removeAttribute('src');
    v.load();
    showStreamErr('');
  }

  document.getElementById('streamVideo').addEventListener('error', async () => {
    try {
      const st = await fetch('/stream/stats').then(r => r.json());
      if (st && st.error) showStreamErr(st.error);
    } catch (_) {}
  });

  document.getElementById('streamMode').addEventListener('change', () => {
    const v = document.getElementById('streamVideo');
    if (v.getAttribute('src')) playStream();
  });

  function drawStreamChart(history, donors) {
    const canvas = document.getElementById('streamChart');
    if (!canvas || !history || history.length === 0) return;
    const ctx = canvas.getContext('2d');
    const W = canvas.width, H = canvas.height;
    ctx.clearRect(0, 0, W, H);

    const ids = (donors || []).map(d => d.id);
    history.forEach(pt => {
      Object.keys(pt.donors || {}).forEach(id => { if (!ids.includes(id)) ids.push(id); });
    });

    let maxY = 1.0;
    history.forEach(pt => { if ((pt.total_mbps || 0) > maxY) maxY = pt.total_mbps; });
    maxY = Math.ceil(maxY * 1.2 * 10) / 10;

    ctx.strokeStyle = '#1E293B';
    ctx.fillStyle = '#64748B';
    ctx.font = '11px monospace';
    for (let g = 0; g <= 4; g++) {
      const y = H - 20 - (g * (H - 30) / 4);
      ctx.beginPath(); ctx.moveTo(42, y); ctx.lineTo(W - 8, y); ctx.stroke();
      ctx.fillText((maxY * g / 4).toFixed(1), 4, y + 4);
    }

    const plotW = W - 52;
    const plotH = H - 30;
    const barW = Math.max(2, plotW / history.length - 1);
    history.forEach((pt, idx) => {
      const x = 44 + idx * (plotW / history.length);
      let baseY = H - 20;
      ids.forEach(id => {
        const val = (pt.donors && pt.donors[id]) ? pt.donors[id] : 0;
        if (val <= 0) return;
        const barH = (val / maxY) * plotH;
        ctx.fillStyle = colorForDonor(id);
        ctx.fillRect(x, baseY - barH, barW, barH);
        baseY -= barH;
      });
    });
  }

  setInterval(async () => {
    try {
      const st = await fetch('/stream/stats').then(r => r.json());
      if (st.error) { showStreamErr(st.error); } else if (st.active) { showStreamErr(''); }
      document.getElementById('streamTotalBadge').innerText = (st.overall_mbps || 0).toFixed(2) + ' Mbps';

      const tot = st.total_bytes || 0;
      const play = st.playhead_bytes || 0;
      const buf = st.buffered_bytes || 0;
      const playPct = tot > 0 ? Math.min(100, (play * 100) / tot) : 0;
      const bufPct = tot > 0 ? Math.min(100 - playPct, (buf * 100) / tot) : 0;
      document.getElementById('streamPlayBar').style.width = playPct.toFixed(2) + '%';
      const bufBar = document.getElementById('streamBufBar');
      bufBar.style.left = playPct.toFixed(2) + '%';
      bufBar.style.width = bufPct.toFixed(2) + '%';

      const mbPlay = (play / (1024*1024)).toFixed(2);
      const mbTot = (tot / (1024*1024)).toFixed(2);
      const mbBuf = (buf / (1024*1024)).toFixed(2);
      document.getElementById('streamMeta').innerText =
        (st.active ? 'STREAMING' : 'IDLE') + ' • Playhead: ' + mbPlay + ' / ' + mbTot + ' MB • Buffered ahead: ' + mbBuf + ' MB (~' + (st.buffered_seconds || 0).toFixed(1) + 's) • In-flight fetchers: ' + (st.active_fetchers || 0);

      const donors = st.donors || [];
      document.getElementById('streamLegend').innerHTML = donors.map(d => {
        const col = colorForDonor(d.id);
        const net = [d.carrier, d.tech].filter(Boolean).join(' ') || d.state;
        const mb = ((d.bytes_fetched || 0) / (1024*1024)).toFixed(2);
        return '<span class="legend-item"><span class="swatch" style="background:' + col + ';"></span><strong>' + d.id + '</strong> (' + net + '): ' + (d.current_mbps || 0).toFixed(2) + ' Mbps • ' + mb + ' MB • inflight:' + (d.in_flight_chunks || 0) + ' • err:' + (d.error_count || 0) + '</span>';
      }).join('');

      drawStreamChart(st.history || [], donors);

      const chunks = (st.recent_chunks || []).slice(0, 40);
      document.getElementById('chunkMap').innerHTML = chunks.map(c => {
        const col = colorForDonor(c.donor_id);
        const cls = c.hedged ? 'chunk-cell chunk-hedged' : 'chunk-cell';
        return '<div class="' + cls + '" style="background:' + col + ';" title="Chunk #' + c.chunk_index + ' via ' + c.donor_id + ' (' + c.duration_ms + ' ms' + (c.hedged ? ', HEDGED' : '') + ')"></div>';
      }).join('');
    } catch(_) {}
  }, 500);
</script>
</body>
</html>`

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
