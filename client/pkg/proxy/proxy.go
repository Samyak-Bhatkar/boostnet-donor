package proxy

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"boostnet-client/pkg/balancer"
	"boostnet-client/pkg/discovery"
	"golang.org/x/net/proxy"
)

type RouteEvent struct {
	Host      string `json:"host"`
	DonorID   string `json:"donor_id"`
	Carrier   string `json:"carrier"`
	ViaProxy  bool   `json:"via_proxy"`
	Timestamp string `json:"ts"`
}

type ProxySnapshot struct {
	TotalProxiedBytes int64        `json:"total_proxied_bytes"`
	TotalDirectBytes  int64        `json:"total_direct_bytes"`
	ActiveTunnels     int64        `json:"active_tunnels"`
	LiveMbps          float64      `json:"live_mbps"`
	RecentRoutes      []RouteEvent `json:"recent_routes"`
}

type Server struct {
	balancer     *balancer.Balancer
	authSecret   string
	httpServer   *http.Server
	socksLn      net.Listener
	mu           sync.Mutex
	closed       bool
	stopSampler  chan struct{}
	proxiedBytes atomic.Int64
	directBytes  atomic.Int64
	activeCount  atomic.Int64
	liveMbpsBits atomic.Uint64
	routesMu     sync.Mutex
	recentRoutes []RouteEvent
}

func New(b *balancer.Balancer, authSecret string) *Server {
	s := &Server{
		balancer:    b,
		authSecret:  authSecret,
		stopSampler: make(chan struct{}),
	}
	s.startRateSampler()
	return s
}

func (s *Server) startRateSampler() {
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		lastBytes := s.proxiedBytes.Load()
		for {
			select {
			case <-s.stopSampler:
				return
			case <-ticker.C:
				nowBytes := s.proxiedBytes.Load()
				delta := nowBytes - lastBytes
				if delta < 0 {
					delta = 0
				}
				lastBytes = nowBytes
				mbps := float64(delta*8) / 1_000_000.0
				s.liveMbpsBits.Store(uint64(mbps * 100))
			}
		}
	}()
}

func (s *Server) recordRoute(host string, donor *discovery.DonorNode, viaProxy bool) {
	donorID := "direct"
	carrier := "PC Wi-Fi"
	if viaProxy && donor != nil {
		donorID = donor.ID
		carrier = strings.TrimSpace(strings.Join([]string{donor.Carrier, donor.Tech}, " "))
		if carrier == "" {
			carrier = "Cellular"
		}
	}
	ev := RouteEvent{
		Host:      host,
		DonorID:   donorID,
		Carrier:   carrier,
		ViaProxy:  viaProxy,
		Timestamp: time.Now().Format("15:04:05"),
	}
	s.routesMu.Lock()
	s.recentRoutes = append([]RouteEvent{ev}, s.recentRoutes...)
	if len(s.recentRoutes) > 12 {
		s.recentRoutes = s.recentRoutes[:12]
	}
	s.routesMu.Unlock()
}

func (s *Server) Snapshot() ProxySnapshot {
	s.routesMu.Lock()
	routesCopy := make([]RouteEvent, len(s.recentRoutes))
	copy(routesCopy, s.recentRoutes)
	s.routesMu.Unlock()

	return ProxySnapshot{
		TotalProxiedBytes: s.proxiedBytes.Load(),
		TotalDirectBytes:  s.directBytes.Load(),
		ActiveTunnels:     s.activeCount.Load(),
		LiveMbps:          float64(s.liveMbpsBits.Load()) / 100.0,
		RecentRoutes:      routesCopy,
	}
}

// StartHTTP starts the local HTTP / CONNECT proxy on 127.0.0.1:port.
func (s *Server) StartHTTP(port int) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	s.httpServer = &http.Server{
		Addr: addr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				s.handleConnect(w, r)
			} else {
				s.handleHTTP(w, r)
			}
		}),
	}

	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return fmt.Errorf("failed to bind HTTP proxy to %s: %w", addr, err)
	}

	go func() {
		log.Printf("[Proxy] Local HTTP/CONNECT proxy active on %s", addr)
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[Proxy] HTTP proxy error: %v", err)
		}
	}()

	return nil
}

func isLoopbackHost(host string) bool {
	h := host
	if stripped, _, err := net.SplitHostPort(host); err == nil {
		h = stripped
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) dialViaDonor(destHost string) (net.Conn, bool, error) {
	if isLoopbackHost(destHost) {
		conn, err := net.DialTimeout("tcp", destHost, 5*time.Second)
		return conn, false, err
	}
	donor, err := s.balancer.PickDonor(destHost)
	if err == nil && donor != nil {
		socksAddr := fmt.Sprintf("%s:%d", donor.IP.String(), donor.SocksPort)
		pwd := s.authSecret
		if pwd == "" {
			pwd = "password"
		}
		dialer, sErr := proxy.SOCKS5("tcp", socksAddr, &proxy.Auth{
			User:     "boostnet",
			Password: pwd,
		}, &net.Dialer{Timeout: 4 * time.Second})
		if sErr == nil {
			conn, dErr := dialer.Dial("tcp", destHost)
			if dErr == nil {
				s.recordRoute(destHost, donor, true)
				return conn, true, nil
			}
			log.Printf("[Proxy] Donor %s SOCKS5 dial failed for %s (%v); falling back to direct", donor.ID, destHost, dErr)
		} else {
			log.Printf("[Proxy] Donor %s SOCKS5 setup failed (%v); falling back to direct", donor.ID, sErr)
		}
	}
	conn, err := net.DialTimeout("tcp", destHost, 10*time.Second)
	if err == nil {
		s.recordRoute(destHost, nil, false)
	}
	return conn, false, err
}

// handleConnect handles HTTPS tunneling (HTTP CONNECT domain:443).
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	destHost := r.Host
	upstreamConn, viaProxy, err := s.dialViaDonor(destHost)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to connect to %s: %v", destHost, err), http.StatusServiceUnavailable)
		return
	}
	defer upstreamConn.Close()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer clientConn.Close()

	// 200 Connection Established
	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	s.activeCount.Add(1)
	defer s.activeCount.Add(-1)

	counter := &s.directBytes
	if viaProxy {
		counter = &s.proxiedBytes
	}
	pipe(clientConn, upstreamConn, counter)
}

func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	// Standard HTTP forwarding
	destHost := r.Host
	if !strings.Contains(destHost, ":") {
		destHost += ":80"
	}

	var usedProxy atomic.Bool
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, viaProxy, err := s.dialViaDonor(addr)
			if viaProxy {
				usedProxy.Store(true)
			}
			return conn, err
		},
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""

	resp, err := transport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vv := range resp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	n, _ := io.Copy(w, resp.Body)
	if usedProxy.Load() {
		s.proxiedBytes.Add(n)
	} else {
		s.directBytes.Add(n)
	}
}

func copyWithCounter(dst io.Writer, src io.Reader, counter *atomic.Int64) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			nw, wErr := dst.Write(buf[:n])
			if nw > 0 && counter != nil {
				counter.Add(int64(nw))
			}
			if wErr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
}

func pipe(c1, c2 net.Conn, counter *atomic.Int64) {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		copyWithCounter(c1, c2, counter)
		if tcpConn, ok := c1.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		}
	}()

	go func() {
		defer wg.Done()
		copyWithCounter(c2, c1, counter)
		if tcpConn, ok := c2.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		}
	}()

	wg.Wait()
}

func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.stopSampler)
	}
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		if err := s.httpServer.Shutdown(ctx); err != nil {
			_ = s.httpServer.Close()
		}
	}
	if s.socksLn != nil {
		_ = s.socksLn.Close()
	}
}
