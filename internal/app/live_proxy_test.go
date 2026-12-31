package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/r0n9/camkeep/constant"
)

func TestHLSSessionRegistryLifecycle(t *testing.T) {
	reg := newHLSSessionRegistry(10 * time.Minute)
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.Local)
	reg.now = func() time.Time { return now }

	reg.register("sess-1", "cam-a")
	if camID, ok := reg.lookup("sess-1"); !ok || camID != "cam-a" {
		t.Fatalf("expected sess-1 -> cam-a, got %q (ok=%v)", camID, ok)
	}

	// 访问应续期
	now = now.Add(8 * time.Minute)
	if camID, ok := reg.lookup("sess-1"); !ok || camID != "cam-a" {
		t.Fatalf("expected sess-1 still valid after sliding refresh, got %q (ok=%v)", camID, ok)
	}

	// 再过 11 分钟应过期
	now = now.Add(11 * time.Minute)
	if _, ok := reg.lookup("sess-1"); ok {
		t.Fatalf("expected sess-1 expired")
	}
}

func TestExtractHLSSessionIDs(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4?id=abc123\"\n#EXTINF:0.500,\nsegment.m4s?id=abc123&n=1\nhls/playlist.m3u8?id=xyz_456\n"
	got := extractHLSSessionIDs(playlist)
	if len(got) != 2 || got[0] != "abc123" || got[1] != "xyz_456" {
		t.Fatalf("unexpected ids: %#v", got)
	}

	wsMsg := []byte(`{"type":"hls","value":"#EXTM3U\nhls/playlist.m3u8?id=ws-99\n"}`)
	gotWS := extractHLSSessionIDsFromWSMessage(wsMsg)
	if len(gotWS) != 1 || gotWS[0] != "ws-99" {
		t.Fatalf("unexpected ws ids: %#v", gotWS)
	}

	nonHLS := []byte(`{"type":"error","value":"hls/playlist.m3u8?id=bad"}`)
	if got := extractHLSSessionIDsFromWSMessage(nonHLS); len(got) != 0 {
		t.Fatalf("expected non-hls message ignored, got %#v", got)
	}
}

func TestGo2rtcStreamM3U8AndHLSProxyWithAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setCurrentConfigForAppTest(t, constant.Config{
		Cameras: []constant.Camera{
			{ID: "cam-a", StreamURL: "rtsp://example/a"},
			{ID: "cam-b", StreamURL: "rtsp://example/b"},
		},
	})

	u, err := url.Parse("http://go2rtc.internal:1984")
	if err != nil {
		t.Fatal(err)
	}
	liveProxy := newGo2rtcLiveProxy(u)
	var gotHLSUpstreamQuery string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/stream.m3u8":
			if r.URL.Query().Get("src") == "cam-a" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"/api/hls/playlist.m3u8?id=session-a"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\nhls/playlist.m3u8?id=session-b\n")),
			}, nil
		case "/api/hls/playlist.m3u8":
			gotHLSUpstreamQuery = r.URL.RawQuery
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4?id=" + r.URL.Query().Get("id") + "\"\n#EXTINF:0.500,\nsegment.m4s?id=" + r.URL.Query().Get("id") + "&n=1\n")),
			}, nil
		case "/api/hls/segment.m4s":
			gotHLSUpstreamQuery = r.URL.RawQuery
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"video/mp4"}},
				Body:       io.NopCloser(strings.NewReader("seg-data")),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
	})
	liveProxy.httpClient.Transport = transport
	liveProxy.proxy.Transport = transport

	if liveProxy.proxy.FlushInterval != -1 {
		t.Fatalf("expected proxy FlushInterval -1, got %v", liveProxy.proxy.FlushInterval)
	}

	// 注册路由并模拟受限用户（只允许访问 cam-a）
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(authContextKey, currentUser{
			ID:        "u1",
			Username:  "viewer",
			Role:      userRoleViewer,
			CameraIDs: []string{"cam-a"},
		})
		c.Next()
	})
	r.Any("/api/stream.m3u8", requireQueryCameraAccess("src"), liveProxy.handleStreamM3U8)
	r.Any("/api/hls/*filepath", liveProxy.handleHLS)

	// 1. 请求 cam-a 的 stream.m3u8，后端直接跟随内部 /api/hls/ 跳转并返回重写后的 200 播放列表
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/stream.m3u8?src=cam-a&mp4", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 after following internal HLS redirect, got %d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Accel-Buffering") != "no" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected anti-buffering headers, got X-Accel-Buffering=%q Cache-Control=%q", w.Header().Get("X-Accel-Buffering"), w.Header().Get("Cache-Control"))
	}
	bodyStr := w.Body.String()
	if !strings.Contains(bodyStr, `URI="hls/init.mp4?id=session-a"`) || !strings.Contains(bodyStr, "hls/segment.m4s?id=session-a&n=1") {
		t.Fatalf("expected rewritten relative hls URIs, got %s", bodyStr)
	}

	// 2. 使用已登记的 session-a 访问允许的 HLS 资源应成功，且清洗多余查询参数
	wRec := &closeNotifyRecorder{ResponseRecorder: httptest.NewRecorder()}
	r.ServeHTTP(wRec, httptest.NewRequest(http.MethodGet, "/api/hls/playlist.m3u8?id=session-a", nil))
	if wRec.Code != http.StatusOK || !strings.Contains(wRec.Body.String(), "init.mp4?id=session-a") {
		t.Fatalf("expected 200 playlist, got %d body=%s", wRec.Code, wRec.Body.String())
	}
	if wRec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no on HLS proxy, got %q", wRec.Header().Get("X-Accel-Buffering"))
	}

	wRec = &closeNotifyRecorder{ResponseRecorder: httptest.NewRecorder()}
	r.ServeHTTP(wRec, httptest.NewRequest(http.MethodGet, "/api/hls/segment.m4s?id=session-a&n=2&extra=evil", nil))
	if wRec.Code != http.StatusOK || wRec.Body.String() != "seg-data" {
		t.Fatalf("expected 200 segment, got %d body=%s", wRec.Code, wRec.Body.String())
	}
	if strings.Contains(gotHLSUpstreamQuery, "extra=") || !strings.Contains(gotHLSUpstreamQuery, "id=session-a") || !strings.Contains(gotHLSUpstreamQuery, "n=2") {
		t.Fatalf("expected sanitized upstream query, got %q", gotHLSUpstreamQuery)
	}

	// 2b. 重复 id 参数必须被拒绝（防止前后解析歧义）
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hls/playlist.m3u8?id=session-a&id=session-b", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for duplicate id, got %d", w.Code)
	}

	// 3. 受限用户访问他人（cam-b）的 HLS session 应被拒绝（403）
	liveProxy.hlsSessions.register("session-b", "cam-b")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hls/playlist.m3u8?id=session-b", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for forbidden camera hls session, got %d", w.Code)
	}

	// 4. 未知 session 应返回 404
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hls/playlist.m3u8?id=unknown", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown hls session, got %d", w.Code)
	}

	// 5. 白名单之外的 HLS 子路径（防止路径穿越或滥用其他 API）应返回 404
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hls/config?id=session-a", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for disallowed hls subpath, got %d", w.Code)
	}

	// 6. 缺少 id 参数应返回 400
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hls/playlist.m3u8", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing id, got %d", w.Code)
	}
}

func TestRelayAndSnoopWSRegistersHLSSession(t *testing.T) {
	reg := newHLSSessionRegistry(10 * time.Minute)
	var wire bytes.Buffer

	writeWSFrame := func(fin bool, opcode byte, payload []byte) {
		b0 := opcode
		if fin {
			b0 |= 0x80
		}
		wire.WriteByte(b0)
		switch {
		case len(payload) < 126:
			wire.WriteByte(byte(len(payload)))
		case len(payload) < 65536:
			wire.WriteByte(126)
			var ext [2]byte
			binary.BigEndian.PutUint16(ext[:], uint16(len(payload)))
			wire.Write(ext[:])
		}
		wire.Write(payload)
	}

	msg1, _ := json.Marshal(map[string]string{
		"type":  "hls",
		"value": "#EXTM3U\nhls/playlist.m3u8?id=ws-frag-1\n",
	})
	// 分片发送文本帧（opcode 1 + continuation 0）并在中间穿插 ping 帧，验证原样透传与合并解析。
	split := len(msg1) / 2
	writeWSFrame(false, 0x1, msg1[:split])
	writeWSFrame(true, 0x9, []byte("p"))
	writeWSFrame(true, 0x0, msg1[split:])
	// 随后发送一个二进制帧
	binPayload := []byte{0x00, 0x01, 0x02, 0x03}
	writeWSFrame(true, 0x2, binPayload)

	rawInput := wire.Bytes()
	var dst bytes.Buffer
	relayAndSnoopWS(&dst, bufio.NewReader(bytes.NewReader(rawInput)), "cam-ws", reg)

	if !bytes.Equal(dst.Bytes(), rawInput) {
		t.Fatalf("expected relayed bytes to match upstream byte-for-byte")
	}
	if camID, ok := reg.lookup("ws-frag-1"); !ok || camID != "cam-ws" {
		t.Fatalf("expected ws-frag-1 -> cam-ws registered, got %q (ok=%v)", camID, ok)
	}
}

func TestBuildUpstreamWSRequestStripsSensitiveAndExtensionHeaders(t *testing.T) {
	src := httptest.NewRequest(http.MethodGet, "/api/ws?src=cam-ws-e2e", nil)
	src.Host = "192.168.2.4:9110"
	src.Header.Set("Origin", "http://192.168.2.4:9110")
	src.Header.Set("Upgrade", "websocket")
	src.Header.Set("Connection", "Upgrade")
	src.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate")
	src.Header.Set("Cookie", "camkeep_session=secret")
	src.Header.Set("X-Trim-Username", "admin")
	src.Header.Set("X-Trim-Userid", "1000")
	src.Header.Set("X-Trim-Isadmin", "true")

	req := buildUpstreamWSRequest(src, "127.0.0.1:1984")
	if req.URL.Path != "/api/ws" || req.Host != "192.168.2.4:9110" {
		t.Fatalf("expected Host preserved for go2rtc CheckOrigin, got host=%q path=%q", req.Host, req.URL.Path)
	}
	if req.Header.Get("Origin") != "http://192.168.2.4:9110" {
		t.Fatalf("expected Origin preserved, got %q", req.Header.Get("Origin"))
	}
	for _, h := range []string{"Sec-WebSocket-Extensions", "Cookie", "X-Trim-Username", "X-Trim-Userid", "X-Trim-Isadmin"} {
		if got := req.Header.Get(h); got != "" {
			t.Fatalf("expected header %s stripped, got %q", h, got)
		}
	}
}

func TestRelayHijackedWSRegistersHLSBeforeClientReceivesFrame(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1984")
	liveProxy := newGo2rtcLiveProxy(u)

	clientEnd, proxyClientEnd := net.Pipe()
	proxyUpstreamEnd, upstreamEnd := net.Pipe()
	defer clientEnd.Close()

	resp := &http.Response{
		Status:        "101 Switching Protocols",
		StatusCode:    http.StatusSwitchingProtocols,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Upgrade": []string{"websocket"}, "Connection": []string{"Upgrade"}},
		ContentLength: -1,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		liveProxy.relayHijackedWS(context.Background(), proxyClientEnd, nil, proxyUpstreamEnd, bufio.NewReader(proxyUpstreamEnd), resp, "cam-ws-e2e")
	}()

	go func() {
		defer upstreamEnd.Close()
		payload := []byte(`{"type":"hls","value":"#EXTM3U\nhls/playlist.m3u8?id=e2e-hls-1\n"}`)
		var frame bytes.Buffer
		frame.WriteByte(0x81)
		frame.WriteByte(byte(len(payload)))
		frame.Write(payload)
		_, _ = upstreamEnd.Write(frame.Bytes())
	}()

	_ = clientEnd.SetDeadline(time.Now().Add(2 * time.Second))
	reader := bufio.NewReader(clientEnd)
	gotResp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", gotResp.StatusCode)
	}
	if gotResp.Header.Get("Content-Length") != "" {
		t.Fatalf("expected no Content-Length on 101 response, got %q", gotResp.Header.Get("Content-Length"))
	}
	for _, connVal := range gotResp.Header.Values("Connection") {
		if strings.Contains(strings.ToLower(connVal), "close") {
			t.Fatalf("expected no Connection: close on 101 response, got %v", gotResp.Header.Values("Connection"))
		}
	}

	hdr := make([]byte, 2)
	if _, err := io.ReadFull(reader, hdr); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, int(hdr[1]&0x7f))
	if _, err := io.ReadFull(reader, body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "e2e-hls-1") {
		t.Fatalf("unexpected ws payload: %s", string(body))
	}

	// 在转发给客户端之前已经完成登记，此时 lookup 应立即可见。
	if camID, ok := liveProxy.hlsSessions.lookup("e2e-hls-1"); !ok || camID != "cam-ws-e2e" {
		t.Fatalf("expected e2e-hls-1 -> cam-ws-e2e immediately registered, got %q (ok=%v)", camID, ok)
	}
	_ = clientEnd.Close()
	<-done
}

func TestHandleStreamHTMLInjectsMediaParam(t *testing.T) {
	gin.SetMode(gin.TestMode)
	u, _ := url.Parse("http://go2rtc.internal:1984")
	liveProxy := newGo2rtcLiveProxy(u)
	var gotQuery string
	liveProxy.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotQuery = r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("<html><head><title>stream</title></head><body><script>video.mode = 'mse';\n        video.src = new URL('api/ws', location.href);</script></body></html>")),
		}, nil
	})

	r := gin.New()
	r.GET("/stream.html", liveProxy.handleStreamHTML)

	// 1. 带 media=video 参数时同时注入 inline/muted 引导与 video.media
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stream.html?src=cam1&mode=mse&media=video", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `video.media = "video";`) {
		t.Fatalf("expected injected video.media, got %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `webkit-playsinline`) || !strings.Contains(w.Body.String(), `v.muted=true`) || !strings.Contains(w.Body.String(), `autoplayBlocked`) {
		t.Fatalf("expected inline muted + play hook bootstrap script injected, got %s", w.Body.String())
	}
	if strings.Contains(gotQuery, "media=") {
		t.Fatalf("expected media query stripped before upstream, got %q", gotQuery)
	}
	if w.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no, got %q", w.Header().Get("X-Accel-Buffering"))
	}

	// 2. 不带 media 参数时也应注入 iOS inline/muted 引导
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stream.html?src=cam1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `webkit-playsinline`) || strings.Contains(w.Body.String(), `video.media =`) {
		t.Fatalf("unexpected body without media param: %s", w.Body.String())
	}
}

func TestRelayHijackedWSClosesOnContextCancel(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1984")
	liveProxy := newGo2rtcLiveProxy(u)

	clientEnd, proxyClientEnd := net.Pipe()
	proxyUpstreamEnd, upstreamEnd := net.Pipe()
	defer clientEnd.Close()
	defer upstreamEnd.Close()

	resp := &http.Response{
		Status:        "101 Switching Protocols",
		StatusCode:    http.StatusSwitchingProtocols,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Upgrade": []string{"websocket"}, "Connection": []string{"Upgrade"}},
		ContentLength: -1,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		liveProxy.relayHijackedWS(ctx, proxyClientEnd, nil, proxyUpstreamEnd, bufio.NewReader(proxyUpstreamEnd), resp, "cam-ctx")
	}()

	_ = clientEnd.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := http.ReadResponse(bufio.NewReader(clientEnd), nil); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected relayHijackedWS to exit promptly after context cancel")
	}
}

func TestHandleWebRTCProxyEscapesCamIDAndEnforcesAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setCurrentConfigForAppTest(t, constant.Config{
		Cameras: []constant.Camera{
			{ID: "cam a/1"},
			{ID: "cam-secret"},
		},
	})

	var gotRawQuery string
	swapGo2rtcInternalHTTPClientForTest(t, &http.Client{
		Timeout: go2rtcHTTPTimeout,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotRawQuery = req.URL.RawQuery
			return textResponseForTest(req, http.StatusOK, "application/sdp", "ok-sdp")
		}),
	})

	// 1. 特殊字符 camID 正确 URL 转义
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "cam a/1"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/webrtc/cam", strings.NewReader("offer"))
	handleWebRTCProxy(c)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if gotRawQuery != "src=cam+a%2F1" {
		t.Fatalf("expected escaped src query, got %q", gotRawQuery)
	}

	// 2. 受限用户访问未授权摄像头返回 403
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Set(authContextKey, currentUser{ID: "u1", Username: "viewer", Role: userRoleViewer, CameraIDs: []string{"cam a/1"}})
	c.Params = gin.Params{{Key: "id", Value: "cam-secret"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/webrtc/cam-secret", strings.NewReader("offer"))
	handleWebRTCProxy(c)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

type closeNotifyRecorder struct {
	*httptest.ResponseRecorder
}

func (r *closeNotifyRecorder) CloseNotify() <-chan bool {
	return make(chan bool)
}
