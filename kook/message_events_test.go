package kook

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTextAndKMarkdownThroughEventTransports(t *testing.T) {
	for _, transport := range []string{"websocket", "webhook"} {
		t.Run(transport, func(t *testing.T) {
			client := newWebhookTestClient(t)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			var register func(MessageType, MessageEventHandler)
			var send func(int, EventChannelType, MessageType, string)
			switch transport {
			case "websocket":
				ws := NewWebSocketClient(client, false)
				t.Cleanup(func() { require.NoError(t, ws.Close()) })
				register = ws.OnMessage
				send = func(sn int, source EventChannelType, messageType MessageType, content string) {
					msg := websocketEventMessage(t, sn, messageType, content, map[string]any{})
					var event Event
					require.NoError(t, json.Unmarshal(msg.D, &event))
					event.ChannelType = source
					payload, err := json.Marshal(event)
					require.NoError(t, err)
					msg.D = payload
					require.NoError(t, ws.handleMessage(msg))
				}
			case "webhook":
				handler := NewWebhookHandler(client, "", "verify")
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					require.NoError(t, handler.Shutdown(ctx))
				})
				register = handler.OnMessage
				send = func(sn int, source EventChannelType, messageType MessageType, content string) {
					event := textWebhookEvent("verify", content)
					event["channel_type"] = source
					event["type"] = messageType
					recorder := performWebhookRequest(handler, webhookPayload(t, sn, event), "")
					require.Equal(t, http.StatusOK, recorder.Code)
				}
			}

			received := make(chan *MessageEvent, 4)
			messageHandler := func(event *MessageEvent) { received <- event }
			register(MessageTypeText, messageHandler)
			register(MessageTypeKMD, messageHandler)
			var textCalls atomic.Int32
			register(MessageTypeText, func(*MessageEvent) { textCalls.Add(1) })

			cases := []struct {
				source      EventChannelType
				messageType MessageType
				content     string
			}{
				{EventChannelTypeGroup, MessageTypeText, "ping"},
				{EventChannelTypeGroup, MessageTypeKMD, "ping"},
				{EventChannelTypeGroup, MessageTypeKMD, "!help"},
				{EventChannelTypePerson, MessageTypeKMD, "**hello**\n中文"},
			}
			for index, test := range cases {
				send(index+1, test.source, test.messageType, test.content)
				select {
				case event := <-received:
					require.Equal(t, test.source, event.ChannelType)
					require.Equal(t, test.messageType, event.Type)
					require.Equal(t, index+1, event.SN)
					content, err := event.TextContent()
					require.NoError(t, err)
					require.Equal(t, test.content, content)
				case <-time.After(time.Second):
					t.Fatalf("timed out receiving type %d via %s", test.messageType, transport)
				}
			}
			// The final KMarkdown event follows all earlier handlers in the ordered queue.
			require.Equal(t, int32(1), textCalls.Load())
		})
	}
}
