package kook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestResumeZeroSNAndOfflineEventsBeforeACK(t *testing.T) {
	client := newWebhookTestClient(t)
	defer client.Close()
	ws := NewWebSocketClient(client, false)
	defer ws.Close()
	ws.setSessionID("old")
	events := make(chan int, 4)
	release := make(chan struct{}, 2)
	defer close(release)
	ws.OnMessage(MessageTypeText, func(e *MessageEvent) { <-release; events <- e.SN })
	first := websocketEventMessage(t, 1, MessageTypeText, "one", map[string]any{})
	second := websocketEventMessage(t, 2, MessageTypeText, "two", map[string]any{})
	queries := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries <- r.URL.RawQuery
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for _, msg := range []*WebSocketMessage{second, first, first, {S: SignalResumeAck, D: json.RawMessage(`{"session_id":"new"}`)}} {
			if conn.WriteJSON(msg) != nil {
				return
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	ws.setGatewayURL("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, ws.doConnect())
	require.Contains(t, <-queries, "sn=0")
	require.Equal(t, "new", ws.getSessionID())
	require.Equal(t, 2, ws.getReceivedSN())
	require.Zero(t, ws.getSN())
	// Keep handlers blocked until after ACK to detect generation resets losing events.
	release <- struct{}{}
	require.Equal(t, 1, receiveInt(t, events))
	release <- struct{}{}
	require.Equal(t, 2, receiveInt(t, events))
	require.Eventually(t, func() bool { return ws.getSN() == 2 }, time.Second, time.Millisecond)
}

func TestResumeFailureFallsBackAndRetriesBeyondTen(t *testing.T) {
	var resumes, gateways atomic.Int32
	upgrader := websocket.Upgrader{}
	var gatewayURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gateway" {
			resumes.Add(1)
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.WriteJSON(WebSocketMessage{S: SignalReconnect, D: json.RawMessage(`{"code":40107}`)})
			return
		}
		gateways.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	gatewayURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/gateway"
	client := NewClient("token", WithBaseURL(server.URL), WithoutRateLimit(), WithoutRetry())
	defer client.Close()
	ws := NewWebSocketClient(client, false)
	defer ws.Close()
	ws.options.ReconnectInitialDelay = time.Nanosecond
	ws.setGatewayURL(gatewayURL)
	ws.setSessionID("expired")
	done := make(chan struct{})
	go func() { ws.attemptReconnect(); close(done) }()
	require.Eventually(t, func() bool { return gateways.Load() > 10 }, 2*time.Second, time.Millisecond)
	require.Equal(t, int32(1), resumes.Load())
	require.Empty(t, ws.getSessionID())
	require.NoError(t, ws.Close())
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reconnect did not cancel")
	}
	require.Equal(t, 4*time.Second, websocketReconnectDelay(2*time.Second, time.Minute, 2))
	require.Equal(t, 60*time.Second, websocketReconnectDelay(2*time.Second, time.Minute, 6))
	require.Equal(t, 60*time.Second, websocketReconnectDelay(2*time.Second, time.Minute, 100))
}

func TestRateLimitResetFourteenSeconds(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("X-Rate-Limit-Reset", "14")
		w.Header().Set("X-Rate-Limit-Remaining", "0")
		w.Header().Set("X-Rate-Limit-Bucket", "user/info")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(429)
		fmt.Fprint(w, `{"code":429,"message":"limited"}`)
	}))
	defer server.Close()
	client := NewClient("token", WithBaseURL(server.URL))
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	_, err := client.Get(ctx, "user/view", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), requests.Load())
}

func TestServerRateLimitBucketsGlobalAndRemaining(t *testing.T) {
	limiter := NewGlobalRateLimiter()
	defer limiter.Close()
	response := func(bucket, remaining string, global bool) *http.Response {
		h := http.Header{}
		h.Set("X-Rate-Limit-Bucket", bucket)
		h.Set("X-Rate-Limit-Remaining", remaining)
		h.Set("X-Rate-Limit-Reset", "14")
		if global {
			h.Set("X-Rate-Limit-Global", "")
		}
		return &http.Response{StatusCode: 200, Header: h}
	}
	limiter.ObserveResponse("a", response("shared", "2", false))
	limiter.ObserveResponse("b", response("shared", "2", false))
	require.True(t, limiter.TryAcquire("a"))
	require.True(t, limiter.TryAcquire("b"))
	require.False(t, limiter.TryAcquire("a"))
	require.True(t, limiter.TryAcquire("unrelated"))
	limiter.ObserveResponse("a", response("shared", "0", true))
	require.False(t, limiter.TryAcquire("unrelated"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, limiter.Wait(ctx, "b"), context.Canceled)
}

func TestOfficialUserAndMentionRoleFields(t *testing.T) {
	var user User
	require.NoError(t, json.Unmarshal([]byte(`{"intent":-1,"kpm_vip":{"exp":400000,"discount":100,"icon":"vip.png","text":"VIP","level":21},"wealth_level":55}`), &user))
	require.Equal(t, int64(-1), user.Intent)
	require.Equal(t, 55, user.WealthLevel)
	require.Equal(t, &KPMVIP{Exp: 400000, Discount: 100, Icon: "vip.png", Text: "VIP", Level: 21}, user.KPMVIP)
	var role MentionRolePart
	require.NoError(t, json.Unmarshal([]byte(`{"role_id":1,"position":3,"permissions":1099511627776}`), &role))
	require.Equal(t, 3, role.Position)
	require.Equal(t, int64(1099511627776), role.Permissions)
}

func TestRateLimitWaitsForResetThenRetries(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("X-Rate-Limit-Reset", "14")
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-Rate-Limit-Remaining", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"code":429}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}))
	defer server.Close()
	client := NewClient("token", WithBaseURL(server.URL))
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err := client.Get(ctx, "user/view", nil)
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(start), 14*time.Second)
	require.Equal(t, int32(2), requests.Load())
}

func TestSuccessfulResponsesApplyRateLimitsAcrossTransports(t *testing.T) {
	for _, transport := range []string{"json", "binary", "multipart"} {
		t.Run(transport, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("X-Rate-Limit-Reset", "14")
				w.Header().Set("X-Rate-Limit-Remaining", "0")
				w.Header().Set("X-Rate-Limit-Global", "")
				fmt.Fprint(w, `{"code":0,"data":{}}`)
			}))
			defer server.Close()
			client := NewClient("token", WithBaseURL(server.URL), WithoutRetry())
			defer client.Close()
			ctx := context.Background()
			var err error
			switch transport {
			case "json":
				_, err = client.Get(ctx, "first", nil)
			case "binary":
				_, err = client.doBinaryRequest(ctx, http.MethodGet, "first", nil)
			case "multipart":
				_, err = client.doMultipartRequest(ctx, "first", nil, nil, nil)
			}
			require.NoError(t, err)
			blocked, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			defer cancel()
			_, err = client.Get(blocked, "other", nil)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, int32(1), requests.Load())
		})
	}
}

func TestServerRateLimitCloseUnblocksWait(t *testing.T) {
	limiter := NewGlobalRateLimiter()
	limiter.ObserveResponse("test", &http.Response{StatusCode: 429, Header: http.Header{"X-Rate-Limit-Reset": []string{"14"}}})
	done := make(chan error, 1)
	go func() { done <- limiter.Wait(context.Background(), "test") }()
	limiter.Close()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrRateLimiterClosed)
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock rate limit wait")
	}
}

func TestTwoFailedResumesObtainFreshGateway(t *testing.T) {
	var resumes, gateways atomic.Int32
	upgrader := websocket.Upgrader{}
	var gatewayURL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gateway" {
			gateways.Add(1)
			fmt.Fprintf(w, `{"code":0,"data":{"url":%q}}`, gatewayURL)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if r.URL.Query().Get("resume") == "1" {
			resumes.Add(1)
			return
		}
		if conn.WriteJSON(WebSocketMessage{S: SignalHello, D: json.RawMessage(`{"code":0,"session_id":"fresh"}`)}) != nil {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	gatewayURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/gateway"
	client := NewClient("token", WithBaseURL(server.URL), WithoutRetry(), WithoutRateLimit())
	defer client.Close()
	ws := NewWebSocketClient(client, false)
	defer ws.Close()
	ws.options.ReconnectInitialDelay = time.Microsecond
	ws.setGatewayURL(gatewayURL)
	ws.setSessionID("old")
	ws.setSN(9)
	stop := time.AfterFunc(3*time.Second, func() { _ = ws.Close() })
	defer stop.Stop()
	ws.attemptReconnect()
	require.Equal(t, int32(2), resumes.Load())
	require.Equal(t, int32(1), gateways.Load())
	require.Equal(t, "fresh", ws.getSessionID())
	require.Zero(t, ws.getSN())
	require.True(t, ws.IsConnected())
}

func TestHeartbeatRecoversOnThirdPing(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := 0; i < 3; i++ {
			var ping WebSocketMessage
			if conn.ReadJSON(&ping) != nil || ping.S != SignalPing || ping.SN != 9 {
				return
			}
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"s":3}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	client := newWebhookTestClient(t)
	defer client.Close()
	ws := NewWebSocketClient(client, false, WebSocketOptions{PongTimeout: 100 * time.Millisecond, ReconnectInitialDelay: time.Millisecond})
	defer ws.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	ws.setSN(9)
	ws.connMu.Lock()
	ws.conn = conn
	ws.isConnected = true
	ws.connMu.Unlock()
	go ws.handleMessages(conn)
	require.True(t, ws.checkHeartbeat(ws.ctx))
	require.True(t, ws.IsConnected())
}

func TestLimitConcurrentRequestsAtWindowReset(t *testing.T) {
	limiter := NewGlobalRateLimiter()
	defer limiter.Close()
	h := http.Header{}
	h.Set("X-Rate-Limit-Limit", "2")
	h.Set("X-Rate-Limit-Remaining", "0")
	h.Set("X-Rate-Limit-Reset", "0.05")
	start := time.Now()
	limiter.ObserveResponse("a", &http.Response{Header: h, StatusCode: 200})
	var admitted atomic.Int32
	done := make(chan struct{}, 5)
	for i := 0; i < 5; i++ {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if limiter.Wait(ctx, "a") == nil {
				admitted.Add(1)
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < 5; i++ {
		<-done
	}
	require.EqualValues(t, 5, admitted.Load())
	require.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
}
