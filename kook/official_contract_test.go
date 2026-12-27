package kook_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OggEu127/kook.go/kook"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// Fixtures are literal wire data, independent of SDK structs and endpoint tables.
// https://developer.kookapp.cn/doc/http/user
// https://developer.kookapp.cn/doc/http/message
func TestOfficialContractFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bot token" {
			http.Error(w, "request", 400)
			return
		}
		switch r.URL.RequestURI() {
		case "/api/v3/user/me":
			fmt.Fprint(w, `{"code":0,"data":{"id":"57655610","bot_status":0,"intent":255}}`)
		case "/api/v3/user/view?user_id=123456789":
			fmt.Fprint(w, `{"code":0,"data":{"id":"123456789","kpm_vip":{"exp":400000,"discount":100,"icon":"vip.png","text":"VIP","level":21},"wealth_level":55}}`)
		case "/api/v3/message/view?msg_id=m":
			fmt.Fprint(w, `{"code":0,"data":{"id":"m","type":1,"mention_info":{"mention_role_part":[{"role_id":42,"position":3,"permissions":1099511627776}]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := kook.NewClient("token", kook.WithBaseURL(server.URL+"/api"), kook.WithoutRetry())
	defer c.Close()
	ctx := context.Background()
	me, err := c.User.GetMe(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 255, me.Intent)
	u, err := c.User.GetUser(ctx, kook.UserViewParams{UserID: "123456789"})
	require.NoError(t, err)
	require.Equal(t, 55, u.WealthLevel)
	require.NotNil(t, u.KPMVIP)
	require.Equal(t, 21, u.KPMVIP.Level)
	require.EqualValues(t, 400000, u.KPMVIP.Exp)
	msg, err := c.Message.GetMessage(ctx, kook.MessageViewParams{MsgID: "m"})
	require.NoError(t, err)
	require.Len(t, msg.MentionInfo.MentionRolePart, 1)
	role := msg.MentionInfo.MentionRolePart[0]
	require.Equal(t, 3, role.Position)
	require.EqualValues(t, int64(1099511627776), role.Permissions)
}

// https://developer.kookapp.cn/doc/rate-limit
func TestOfficialContractSharedBucket(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v3/other" {
			w.Header().Set("X-Rate-Limit-Bucket", "user/info")
			w.Header().Set("X-Rate-Limit-Limit", "5")
			w.Header().Set("X-Rate-Limit-Reset", "14")
			w.Header().Set("X-Rate-Limit-Remaining", "1")
			if r.URL.Path == "/api/v3/user/view" {
				w.Header().Set("X-Rate-Limit-Remaining", "0")
			}
		}
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}))
	defer server.Close()
	c := kook.NewClient("token", kook.WithBaseURL(server.URL+"/api"), kook.WithoutRetry())
	defer c.Close()
	for _, route := range []string{"user/me", "user/view", "other"} {
		_, err := c.Get(context.Background(), route, nil)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Get(ctx, "user/me", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 3, calls.Load())
}

// https://developer.kookapp.cn/doc/websocket
func TestOfficialContractAutoResume(t *testing.T) {
	var connections, gateways atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() == "/api/v3/gateway/index?compress=0" {
			gateways.Add(1)
			fmt.Fprintf(w, `{"code":0,"data":{"url":"ws://%s/ws?compress=0"}}`, r.Host)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		send := func(frame string) {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				t.Error(err)
			}
		}
		if connections.Add(1) == 1 {
			send(`{"s":1,"d":{"code":0,"session_id":"old"}}`)
			return
		}
		q := r.URL.Query()
		if q.Get("resume") != "1" || q.Get("session_id") != "old" || q.Get("sn") != "0" || q.Get("compress") != "0" {
			t.Errorf("unexpected query %v", q)
			return
		}
		send(`{"s":0,"sn":1,"d":{"type":1,"channel_type":"GROUP","content":"offline","extra":{}}}`)
		send(`{"s":6,"d":{"session_id":"new"}}`)
		send(`{"s":0,"sn":2,"d":{"type":1,"channel_type":"GROUP","content":"live","extra":{}}}`)
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	c := kook.NewClient("token", kook.WithBaseURL(server.URL+"/api"), kook.WithoutRetry())
	defer c.Close()
	ws := kook.NewWebSocketClient(c, false, kook.WebSocketOptions{ReconnectInitialDelay: time.Millisecond})
	defer ws.Close()
	stop := time.AfterFunc(3*time.Second, func() { _ = ws.Close() })
	defer stop.Stop()
	events := make(chan int, 4)
	ws.OnAnyEvent(func(event *kook.Event) { events <- event.SN })
	require.NoError(t, ws.Connect())
	for _, want := range []int{1, 2} {
		select {
		case got := <-events:
			require.Equal(t, want, got)
		case <-time.After(2 * time.Second):
			t.Fatal("missing event")
		}
	}
	require.EqualValues(t, 1, gateways.Load())
	require.EqualValues(t, 2, connections.Load())
}
