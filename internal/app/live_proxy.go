package app

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	hlsSessionTTL         = 30 * time.Minute
	hlsSessionMaxEntries  = 4096
	maxHLSPlaylistBytes   = 1 << 20 // 1 MiB
	maxWSSnoopTextBytes   = 64 << 10
	wsDialTimeout         = 5 * time.Second
	streamM3U8ProxyTimout = 10 * time.Second
)

var (
	allowedHLSSubpaths = map[string]bool{
		"/playlist.m3u8": true,
		"/init.mp4":      true,
		"/segment.m4s":   true,
		"/segment.ts":    true,
	}
	hlsIDQueryPattern = regexp.MustCompile(`[?&]id=([A-Za-z0-9._-]+)`)
)

type hlsSessionEntry struct {
	camID     string
	expiresAt time.Time
}

type hlsSessionRegistry struct {
	mu      sync.RWMutex
	entries map[string]hlsSessionEntry
	ttl     time.Duration
	now     func() time.Time
}

func newHLSSessionRegistry(ttl time.Duration) *hlsSessionRegistry {
	if ttl <= 0 {
		ttl = hlsSessionTTL
	}
	return &hlsSessionRegistry{
		entries: make(map[string]hlsSessionEntry),
		ttl:     ttl,
		now:     time.Now,
	}
}

func (r *hlsSessionRegistry) register(sessionID, camID string) {
	sessionID = strings.TrimSpace(sessionID)
	camID = strings.TrimSpace(camID)
	if sessionID == "" || camID == "" {
		return
	}
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= hlsSessionMaxEntries {
		r.pruneLocked(now)
	}
	r.entries[sessionID] = hlsSessionEntry{
		camID:     camID,
		expiresAt: now.Add(r.ttl),
	}
}

func (r *hlsSessionRegistry) lookup(sessionID string) (string, bool) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", false
	}
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[sessionID]
	if !ok {
		return "", false
	}
	if now.After(entry.expiresAt) {
		delete(r.entries, sessionID)
		return "", false
	}
	entry.expiresAt = now.Add(r.ttl)
	r.entries[sessionID] = entry
	return entry.camID, true
}

func (r *hlsSessionRegistry) pruneLocked(now time.Time) {
	for id, entry := range r.entries {
		if now.After(entry.expiresAt) {
			delete(r.entries, id)
		}
	}
	if len(r.entries) < hlsSessionMaxEntries {
		return
	}
	// 达到上限时移除最早过期的会话，防止内存无界增长。
	var oldestID string
	var oldestExp time.Time
	for id, entry := range r.entries {
		if oldestID == "" || entry.expiresAt.Before(oldestExp) {
			oldestID = id
			oldestExp = entry.expiresAt
		}
	}
	if oldestID != "" {
		delete(r.entries, oldestID)
	}
}

func extractHLSSessionIDs(raw string) []string {
	if raw == "" || !strings.Contains(raw, "id=") {
		return nil
	}
	matches := hlsIDQueryPattern.FindAllStringSubmatch(raw, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		id := strings.TrimSpace(m[1])
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

func extractHLSSessionIDsFromWSMessage(payload []byte) []string {
	if !bytes.Contains(payload, []byte(`"hls"`)) || !bytes.Contains(payload, []byte("id=")) {
		return nil
	}
	var msg struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return nil
	}
	if strings.ToLower(strings.TrimSpace(msg.Type)) != "hls" {
		return nil
	}
	return extractHLSSessionIDs(msg.Value)
}

type go2rtcLiveProxy struct {
	targetURL   *url.URL
	proxy       *httputil.ReverseProxy
	httpClient  *http.Client
	hlsSessions *hlsSessionRegistry
	dialTCP     func(addr string) (net.Conn, error)
}

func newGo2rtcLiveProxy(targetURL *url.URL) *go2rtcLiveProxy {
	copied := *targetURL
	return &go2rtcLiveProxy{
		targetURL: &copied,
		proxy:     httputil.NewSingleHostReverseProxy(&copied),
		httpClient: &http.Client{
			Timeout: streamM3U8ProxyTimout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		hlsSessions: newHLSSessionRegistry(hlsSessionTTL),
		dialTCP: func(addr string) (net.Conn, error) {
			return net.DialTimeout("tcp", addr, wsDialTimeout)
		},
	}
}

func (p *go2rtcLiveProxy) handleStreamM3U8(c *gin.Context) {
	camID := strings.TrimSpace(c.Query("src"))
	if camID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少摄像头参数"})
		return
	}

	upstreamURL := *p.targetURL
	upstreamURL.Path = "/api/stream.m3u8"
	upstreamURL.RawQuery = c.Request.URL.RawQuery

	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, upstreamURL.String(), nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "构造 HLS 请求失败"})
		return
	}
	if accept := c.GetHeader("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if ua := c.GetHeader("User-Agent"); ua != "" {
		req.Header.Set("User-Agent", ua)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法连接到 go2rtc HLS 服务"})
		return
	}
	defer resp.Body.Close()

	if loc := resp.Header.Get("Location"); loc != "" {
		for _, id := range extractHLSSessionIDs(loc) {
			p.hlsSessions.register(id, camID)
		}
		// 保持相对路径以兼容飞牛网关 /app/camkeep 前缀。
		resp.Header.Set("Location", normalizeHLSRedirectLocation(loc))
	}

	contentType := resp.Header.Get("Content-Type")
	isPlaylist := strings.Contains(strings.ToLower(contentType), "mpegurl") || resp.StatusCode == http.StatusOK

	if isPlaylist && c.Request.Method != http.MethodHead {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxHLSPlaylistBytes))
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "读取 HLS 播放列表失败"})
			return
		}
		for _, id := range extractHLSSessionIDs(string(body)) {
			p.hlsSessions.register(id, camID)
		}
		copyProxyResponseHeaders(c.Writer.Header(), resp.Header)
		c.Writer.Header().Del("Content-Length")
		c.Writer.Header().Set("Cache-Control", "no-store")
		c.Writer.WriteHeader(resp.StatusCode)
		_, _ = c.Writer.Write(body)
		return
	}

	copyProxyResponseHeaders(c.Writer.Header(), resp.Header)
	c.Writer.Header().Set("Cache-Control", "no-store")
	c.Writer.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(c.Writer, resp.Body)
}

func normalizeHLSRedirectLocation(loc string) string {
	switch {
	case strings.HasPrefix(loc, "/api/hls/"):
		return "hls/" + strings.TrimPrefix(loc, "/api/hls/")
	case strings.HasPrefix(loc, "api/hls/"):
		return "hls/" + strings.TrimPrefix(loc, "api/hls/")
	default:
		return loc
	}
}

func copyProxyResponseHeaders(dst, src http.Header) {
	for k, values := range src {
		switch strings.ToLower(k) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
			"te", "trailer", "transfer-encoding", "upgrade":
			continue
		}
		dst.Del(k)
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

func (p *go2rtcLiveProxy) handleHLS(c *gin.Context) {
	filepathParam := c.Param("filepath")
	if !allowedHLSSubpaths[filepathParam] {
		c.JSON(http.StatusNotFound, gin.H{"error": "不支持的 HLS 资源路径"})
		return
	}

	sessionID := strings.TrimSpace(c.Query("id"))
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 HLS 会话参数"})
		return
	}

	camID, ok := p.hlsSessions.lookup(sessionID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "HLS 会话不存在或已过期"})
		return
	}
	if !cameraExists(camID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "找不到该摄像头"})
		return
	}
	if !requestCanAccessCamera(c, camID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权访问该摄像头"})
		return
	}

	c.Request.URL.Path = "/api/hls" + filepathParam
	c.Header("Cache-Control", "no-store")
	p.proxy.ServeHTTP(c.Writer, c.Request)
}

func (p *go2rtcLiveProxy) handleWS(c *gin.Context) {
	if !isWebSocketUpgradeRequest(c.Request) {
		p.proxy.ServeHTTP(c.Writer, c.Request)
		return
	}

	camID := strings.TrimSpace(c.Query("src"))
	if camID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少摄像头参数"})
		return
	}

	upstreamConn, err := p.dialTCP(p.targetURL.Host)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "无法连接到 go2rtc WebSocket 服务"})
		return
	}
	defer upstreamConn.Close()

	hijacker, ok := c.Writer.(http.Hijacker)
	if !ok {
		p.proxy.ServeHTTP(c.Writer, c.Request)
		return
	}

	req := buildUpstreamWSRequest(c.Request, p.targetURL.Host)
	if err := req.Write(upstreamConn); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "转发 WebSocket 握手失败"})
		return
	}

	upstreamReader := bufio.NewReader(upstreamConn)
	resp, err := http.ReadResponse(upstreamReader, req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "读取 go2rtc WebSocket 响应失败"})
		return
	}

	clientConn, clientBuf, err := hijacker.Hijack()
	if err != nil {
		_ = resp.Body.Close()
		log.Printf("[%s] 劫持 WebSocket 连接失败: %v", camID, err)
		return
	}
	defer clientConn.Close()

	p.relayHijackedWS(clientConn, clientBuf, upstreamConn, upstreamReader, resp, camID)
}

func buildUpstreamWSRequest(src *http.Request, targetHost string) *http.Request {
	req := src.Clone(src.Context())
	req.URL.Scheme = ""
	req.URL.Host = ""
	req.URL.Path = "/api/ws"
	req.RequestURI = ""
	req.Host = targetHost
	// 移除压缩扩展，保证服务端发回的 HLS 会话消息以未压缩文本帧到达，便于登记 id -> camID。
	req.Header.Del("Sec-WebSocket-Extensions")
	req.Header.Del("Cookie")
	req.Header.Del("X-Trim-Username")
	req.Header.Del("X-Trim-Userid")
	req.Header.Del("X-Trim-Isadmin")
	return req
}

func (p *go2rtcLiveProxy) relayHijackedWS(
	clientConn net.Conn,
	clientBuf *bufio.ReadWriter,
	upstreamConn net.Conn,
	upstreamReader *bufio.Reader,
	resp *http.Response,
	camID string,
) {
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Write(clientConn)
		_ = resp.Body.Close()
		return
	}

	// 写入 101 握手响应头，不关闭 Body，后续直接按帧透传。
	respHeader := &http.Response{
		Status:        resp.Status,
		StatusCode:    resp.StatusCode,
		Proto:         resp.Proto,
		ProtoMajor:    resp.ProtoMajor,
		ProtoMinor:    resp.ProtoMinor,
		Header:        resp.Header.Clone(),
		ContentLength: -1,
	}
	respHeader.Header.Del("Content-Length")
	if err := respHeader.Write(clientConn); err != nil {
		return
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
			buffered := make([]byte, clientBuf.Reader.Buffered())
			if n, err := clientBuf.Read(buffered); err == nil && n > 0 {
				if _, err := upstreamConn.Write(buffered[:n]); err != nil {
					_ = upstreamConn.Close()
					return
				}
			}
		}
		_, _ = io.Copy(upstreamConn, clientConn)
		if tcpConn, ok := upstreamConn.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		}
	}()

	relayAndSnoopWS(clientConn, upstreamReader, camID, p.hlsSessions)
	_ = upstreamConn.Close()
	_ = clientConn.Close()
	<-done
}

func isWebSocketUpgradeRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// relayAndSnoopWS 将 go2rtc 发往客户端的 RFC 6455 帧原样透传，
// 并仅在未压缩文本帧中被动提取 HLS 会话 id 以绑定摄像头权限。
func relayAndSnoopWS(dst io.Writer, src *bufio.Reader, camID string, registry *hlsSessionRegistry) {
	var headerBuf [14]byte
	var textMsg bytes.Buffer
	inTextMsg := false
	textOverflow := false

	for {
		if _, err := io.ReadFull(src, headerBuf[:2]); err != nil {
			return
		}
		b0 := headerBuf[0]
		b1 := headerBuf[1]
		fin := (b0 & 0x80) != 0
		opcode := b0 & 0x0f
		masked := (b1 & 0x80) != 0
		payloadLen := uint64(b1 & 0x7f)

		headerLen := 2
		switch payloadLen {
		case 126:
			if _, err := io.ReadFull(src, headerBuf[headerLen:headerLen+2]); err != nil {
				return
			}
			payloadLen = uint64(binary.BigEndian.Uint16(headerBuf[headerLen : headerLen+2]))
			headerLen += 2
		case 127:
			if _, err := io.ReadFull(src, headerBuf[headerLen:headerLen+8]); err != nil {
				return
			}
			payloadLen = binary.BigEndian.Uint64(headerBuf[headerLen : headerLen+8])
			headerLen += 8
		}
		if masked {
			if _, err := io.ReadFull(src, headerBuf[headerLen:headerLen+4]); err != nil {
				return
			}
			headerLen += 4
		}

		isControl := (opcode & 0x08) != 0
		trackText := false
		if !isControl {
			switch opcode {
			case 0x1: // text
				textMsg.Reset()
				inTextMsg = true
				textOverflow = masked || payloadLen > maxWSSnoopTextBytes
				trackText = !textOverflow
			case 0x0: // continuation
				if inTextMsg && !textOverflow {
					if masked || uint64(textMsg.Len())+payloadLen > maxWSSnoopTextBytes {
						textOverflow = true
						textMsg.Reset()
					} else {
						trackText = true
					}
				}
			default:
				inTextMsg = false
				textOverflow = false
				textMsg.Reset()
			}
		}

		if trackText {
			payload := make([]byte, payloadLen)
			if payloadLen > 0 {
				if _, err := io.ReadFull(src, payload); err != nil {
					return
				}
				textMsg.Write(payload)
			}
			// 在把最后一帧转发给客户端前完成登记，避免客户端紧接着请求 /api/hls/* 时产生竞态。
			if fin && registry != nil {
				for _, id := range extractHLSSessionIDsFromWSMessage(textMsg.Bytes()) {
					registry.register(id, camID)
				}
				textMsg.Reset()
				inTextMsg = false
			}
			if _, err := dst.Write(headerBuf[:headerLen]); err != nil {
				return
			}
			if len(payload) > 0 {
				if _, err := dst.Write(payload); err != nil {
					return
				}
			}
			continue
		}

		if !isControl && fin {
			inTextMsg = false
			textOverflow = false
			textMsg.Reset()
		}

		if _, err := dst.Write(headerBuf[:headerLen]); err != nil {
			return
		}
		if payloadLen > 0 {
			if _, err := io.CopyN(dst, src, int64(payloadLen)); err != nil {
				return
			}
		}
	}
}
