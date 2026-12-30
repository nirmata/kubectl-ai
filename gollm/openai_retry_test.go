// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gollm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	openai "github.com/openai/openai-go"

	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/api"
)

var fastRetry = RetryConfig{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond, BackoffFactor: 1}

func writeStatus(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
}

// A request RetryChat retries sends its input once: the failed attempt's input stays
// in the history and the retry does not add it again, for a user message and for tool
// results.
func TestOpenAIRetryDoesNotRepeatTheInput(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				switch {
				case n == 1 || n == 3:
					writeStatus(w, http.StatusTooManyRequests, `{"error":{"message":"slow down","type":"rate_limit_exceeded"}}`)
				case n == 2:
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"list","arguments":"{}"}}]}}]}`)
				case streaming:
					w.Header().Set("Content-Type", "text/event-stream")
					writeChunk(w, textChunk("done"))
					writeChunk(w, "[DONE]")
				default:
					writeCompletion(w, "done")
				}
			})
			chat := NewRetryChat(newTestOpenAIClient(t, srv.URL).StartChat("sys", "m"), fastRetry)
			if _, err := chat.Send(context.Background(), "hi"); err != nil {
				t.Fatalf("first turn: %v", err)
			}
			result := FunctionCallResult{ID: "call_1", Name: "list", Result: map[string]any{"n": 1}}
			if streaming {
				it, err := chat.SendStreaming(context.Background(), result)
				if err != nil {
					t.Fatalf("second turn: %v", err)
				}
				for _, err := range it {
					if err != nil {
						t.Fatalf("second turn stream: %v", err)
					}
				}
			} else if _, err := chat.Send(context.Background(), result); err != nil {
				t.Fatalf("second turn: %v", err)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != "system:sys|user:hi" {
				t.Errorf("retried first turn sent %s", got)
			}
			want := `system:sys|user:hi|assistant call(call_1 list {})|tool:{"n":1} for(call_1)`
			if got := strings.Join(messageShape(t, srv.body(t, 3)), "|"); got != want {
				t.Errorf("retried second turn sent\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// The model's text saved after its tool calls stays in the same assistant message,
// so the calls keep their results.
func TestOpenAIInitializeKeepsTextAfterCalls(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) { writeCompletion(w, "ok") })
	chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
	history := []*api.Message{
		{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "q"},
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{"id": "c1", "name": "f", "arguments": map[string]any{}}},
		{Source: api.MessageSourceModel, Type: api.MessageTypeText, Payload: "checking"},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{"id": "c1", "result": "r"}},
	}
	if err := chat.Initialize(history); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.Send(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	want := "user:q|assistant:checking call(c1 f {})|tool:r for(c1)|user:next"
	if got := strings.Join(messageShape(t, srv.body(t, 0)), "|"); got != want {
		t.Errorf("messages\n%s\nwant\n%s", got, want)
	}
}

// A conversation resumed at a tool call whose result is still to come keeps the call
// for the Send that brings its result, and drops it for a Send that does not.
func TestOpenAIResumeAtAPendingCall(t *testing.T) {
	history := []*api.Message{
		{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "delete it"},
		{Source: api.MessageSourceModel, Type: api.MessageTypeText, Payload: "Needs approval."},
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{"id": "c1", "name": "del", "arguments": map[string]any{}}},
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{"id": "c2", "name": "log", "arguments": map[string]any{}}},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{"id": "c2", "result": "logged"}},
	}
	for _, tc := range []struct {
		name  string
		input any
		want  string
	}{
		{"result", FunctionCallResult{ID: "c1", Name: "del", Result: map[string]any{"ok": true}},
			`user:delete it|assistant:Needs approval. call(c1 del {}) call(c2 log {})|tool:logged for(c2)|tool:{"ok":true} for(c1)`},
		{"text", "never mind",
			"user:delete it|assistant:Needs approval. call(c2 log {})|tool:logged for(c2)|user:never mind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) { writeCompletion(w, "ok") })
			chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
			if err := chat.Initialize(history); err != nil {
				t.Fatal(err)
			}
			if _, err := chat.Send(context.Background(), tc.input); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 0)), "|"); got != tc.want {
				t.Errorf("messages\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// The stored tool call shapes {"tool_calls": [...]} and the nested function form.
func TestOpenAIToolCallPayloadShapes(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) { writeCompletion(w, "ok") })
	chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
	history := []*api.Message{
		{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "q"},
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{"tool_calls": []any{
			map[string]any{"id": "a", "name": "f", "arguments": map[string]any{"x": 1}},
			map[string]any{"id": "b", "type": "function", "function": map[string]any{"name": "g", "arguments": `{"y":2}`}},
		}}},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{"id": "a", "result": "ra"}},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{"tool_call_id": "b", "output": "rb"}},
	}
	if err := chat.Initialize(history); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.Send(context.Background(), "next"); err != nil {
		t.Fatal(err)
	}
	want := `user:q|assistant call(a f {"x":1}) call(b g {"y":2})|tool:ra for(a)|tool:rb for(b)|user:next`
	if got := strings.Join(messageShape(t, srv.body(t, 0)), "|"); got != want {
		t.Errorf("messages\n%s\nwant\n%s", got, want)
	}
}

// An endpoint that refuses stream_options is asked once more without it, and the
// session does not send it again.
func TestOpenAIStreamOptionsRefused(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			writeStatus(w, http.StatusBadRequest, `{"error":{"message":"Unrecognized request argument supplied: stream_options","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeChunk(w, textChunk("hi"))
		writeChunk(w, "[DONE]")
	})
	chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
	for turn := range 2 {
		it, err := chat.SendStreaming(context.Background(), fmt.Sprintf("turn %d", turn))
		if err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		for _, err := range it {
			if err != nil {
				t.Fatalf("turn %d stream: %v", turn, err)
			}
		}
	}
	if n := srv.requests.Load(); n != 3 {
		t.Fatalf("server got %d requests, want 3", n)
	}
	if _, ok := srv.body(t, 0)["stream_options"]; !ok {
		t.Error("the first request did not ask for usage")
	}
	for i := 1; i < 3; i++ {
		if _, ok := srv.body(t, i)["stream_options"]; ok {
			t.Errorf("request %d still sent stream_options", i)
		}
	}
	if got := strings.Join(messageShape(t, srv.body(t, 2)), "|"); got != "user:turn 0|assistant:hi|user:turn 1" {
		t.Errorf("third request sent %s", got)
	}
}

// Only the stream's last response reports usage, the last a chunk carried: a server
// that sends running totals on every chunk is counted once, not once per chunk.
func TestOpenAIStreamUsageOnce(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i, text := range []string{"a", "b", "c"} {
			writeChunk(w, fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":%q}}],"usage":{"prompt_tokens":10,"completion_tokens":%d,"total_tokens":%d}}`, text, i+1, 11+i))
		}
		writeChunk(w, "[DONE]")
	})
	it, err := newTestOpenAIClient(t, srv.URL).StartChat("", "m").SendStreaming(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	var reported []openai.CompletionUsage
	for resp, err := range it {
		if err != nil {
			t.Fatal(err)
		}
		if u, ok := resp.UsageMetadata().(openai.CompletionUsage); ok {
			reported = append(reported, u)
		}
	}
	if len(reported) != 1 || reported[0].PromptTokens != 10 || reported[0].CompletionTokens != 3 {
		t.Fatalf("usage reported %+v; want once, 10 in and 3 out", reported)
	}
}

// An error event after the stream began is an *APIError with the status its type
// stands for and the event's message.
func TestOpenAIStreamErrorEvent(t *testing.T) {
	for _, tc := range []struct {
		event  string
		status int
	}{
		{`{"error":{"message":"slow down","type":"rate_limit_exceeded"}}`, http.StatusTooManyRequests},
		{`{"error":{"message":"busy","type":"overloaded_error"}}`, 529},
		{`{"error":{"message":"busy","type":"service_unavailable"}}`, http.StatusServiceUnavailable},
		{`{"error":{"message":"too long","type":"invalid_request_error","code":"context_length_exceeded"}}`, http.StatusBadRequest},
		{`{"error":{"message":"odd","code":503}}`, http.StatusServiceUnavailable},
		{`{"error":{"message":"what"}}`, http.StatusBadGateway},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeChunk(w, textChunk("partial"))
				writeChunk(w, tc.event)
			})
			chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
			it, err := chat.SendStreaming(context.Background(), "hi")
			if err != nil {
				t.Fatal(err)
			}
			var streamErr error
			for _, err := range it {
				if err != nil {
					streamErr = err
				}
			}
			var apiErr *APIError
			if !errors.As(streamErr, &apiErr) || apiErr.StatusCode != tc.status {
				t.Fatalf("err %v; want an APIError with status %d", streamErr, tc.status)
			}
			if strings.Contains(apiErr.Err.Error(), "received error while streaming") {
				t.Errorf("the wrapped error still holds the raw event: %v", apiErr.Err)
			}
		})
	}
}

// openai-go's own retries stay on outside the chat calls: a completion that gets a
// 503 once succeeds.
func TestOpenAICompletionKeepsSDKRetries(t *testing.T) {
	var n int
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, i int) {
		n = i
		if i == 1 {
			w.Header().Set("Retry-After-Ms", "1")
			writeStatus(w, http.StatusServiceUnavailable, `{"error":{"message":"busy"}}`)
			return
		}
		writeCompletion(w, "ok")
	})
	resp, err := newTestOpenAIClient(t, srv.URL).GenerateCompletion(context.Background(), &CompletionRequest{Model: "m", Prompt: "hi"})
	if err != nil || resp.Response() != "ok" || n != 2 {
		t.Fatalf("completion: %v, %v after %d requests; want ok after a retry", resp, err, n)
	}
}

// An Anthropic error event after the stream began is an *APIError with the status
// its type stands for, so it is classified as the same error before the stream.
func TestAnthropicStreamErrorEventStatus(t *testing.T) {
	newFakeAnthropic(t, sse(textBlk, textDelta, errEvent))
	chat := newTestChat(t)
	it, err := chat.SendStreaming(context.Background(), "hi")
	e := drain(t, it, err)
	var apiErr *APIError
	if !errors.As(e, &apiErr) || apiErr.StatusCode != 529 || apiErr.Message != "Overloaded" ||
		!strings.Contains(e.Error(), "overloaded_error") {
		t.Fatalf("err %v; want an APIError 529 (as before a stream) that names overloaded_error", e)
	}
}

func drainOpenAI(t *testing.T, it ChatResponseIterator, err error) error {
	t.Helper()
	if err != nil {
		return err
	}
	var last error
	for _, e := range it {
		if e != nil {
			last = e
		}
	}
	return last
}

const delCall = `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"del","arguments":"{}"}}]}}]}`

// A stream that fails after it began keeps the turn's input: the tool result of a call
// that already ran is still there for the next turn, and a resend of the same result
// is not added twice. Its partial reply is not kept.
func TestOpenAIMidStreamFailureKeepsTheInput(t *testing.T) {
	result := FunctionCallResult{ID: "call_1", Name: "del", Result: map[string]any{"deleted": true}}
	for _, tc := range []struct {
		name string
		next any
		want string
	}{
		{"next turn", "did it work?", `system:sys|user:delete pod x|assistant call(call_1 del {})|tool:{"deleted":true} for(call_1)|user:did it work?`},
		{"resend", result, `system:sys|user:delete pod x|assistant call(call_1 del {})|tool:{"deleted":true} for(call_1)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				switch n {
				case 1:
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, delCall)
				case 2:
					w.Header().Set("Content-Type", "text/event-stream")
					writeChunk(w, textChunk("Deleted"))
					writeChunk(w, `{"error":{"message":"boom","type":"server_error"}}`)
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					writeChunk(w, textChunk("ok"))
					writeChunk(w, "[DONE]")
				}
			})
			chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
			if _, err := chat.Send(context.Background(), "delete pod x"); err != nil {
				t.Fatal(err)
			}
			it, err := chat.SendStreaming(context.Background(), result)
			if e := drainOpenAI(t, it, err); e == nil {
				t.Fatal("the failing stream reported no error")
			}
			it, err = chat.SendStreaming(context.Background(), tc.next)
			if e := drainOpenAI(t, it, err); e != nil {
				t.Fatal(e)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 2)), "|"); got != tc.want {
				t.Errorf("next request sent\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// A reply with neither text nor tool calls (a stream cut by its length limit before any
// content, or an empty completion) is not kept: the API refuses such an assistant
// message, and every later turn would fail.
func TestOpenAIEmptyReplyNotKept(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				switch {
				case n == 1 && streaming:
					w.Header().Set("Content-Type", "text/event-stream")
					writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":"length"}]}`)
					writeChunk(w, "[DONE]")
				case n == 1:
					writeCompletion(w, "")
				default:
					writeCompletion(w, "ok")
				}
			})
			chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
			if streaming {
				it, err := chat.SendStreaming(context.Background(), "a")
				if e := drainOpenAI(t, it, err); e != nil {
					t.Fatal(e)
				}
			} else if _, err := chat.Send(context.Background(), "a"); err != nil {
				t.Fatal(err)
			}
			if _, err := chat.Send(context.Background(), "b"); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != "system:sys|user:a|user:b" {
				t.Errorf("next request sent %s", got)
			}
		})
	}
}

// An error event whose error is a plain string keeps that string as the message.
func TestOpenAIStreamErrorEventString(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeChunk(w, textChunk("partial"))
		writeChunk(w, `{"error":"upstream model crashed"}`)
	})
	it, err := newTestOpenAIClient(t, srv.URL).StartChat("", "m").SendStreaming(context.Background(), "hi")
	e := drainOpenAI(t, it, err)
	var apiErr *APIError
	if !errors.As(e, &apiErr) || apiErr.StatusCode != http.StatusBadGateway || apiErr.Message != "upstream model crashed" {
		t.Fatalf("err %v; want an APIError 502 with the event's message", e)
	}
}

// A 400 that only quotes stream_options (a content filter echoing the request) is not
// a refusal of the field: it is not resent, and later turns still ask for usage.
func TestOpenAIStreamOptionsQuotedNotRefused(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			writeStatus(w, http.StatusBadRequest, `{"error":{"message":"Request blocked by content policy: {\"stream_options\":{\"include_usage\":true},\"messages\":[...]}","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeChunk(w, textChunk("hi"))
		writeChunk(w, "[DONE]")
	})
	chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
	it, err := chat.SendStreaming(context.Background(), "blocked")
	var apiErr *APIError
	if e := drainOpenAI(t, it, err); !errors.As(e, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("err %v; want the 400", e)
	}
	if n := srv.requests.Load(); n != 1 {
		t.Fatalf("the refused request was sent %d times, want once", n)
	}
	it, err = chat.SendStreaming(context.Background(), "next")
	if e := drainOpenAI(t, it, err); e != nil {
		t.Fatal(e)
	}
	if _, ok := srv.body(t, 1)["stream_options"]; !ok {
		t.Error("the next turn stopped asking for usage")
	}
}

// Tool results given with text go first, right after the calls they answer.
func TestOpenAIResultsBeforeText(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, delCall)
			return
		}
		writeCompletion(w, "ok")
	})
	chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
	if _, err := chat.Send(context.Background(), "delete pod x"); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.Send(context.Background(), "also this", FunctionCallResult{ID: "call_1", Name: "del", Result: map[string]any{"ok": true}}); err != nil {
		t.Fatal(err)
	}
	want := `user:delete pod x|assistant call(call_1 del {})|tool:{"ok":true} for(call_1)|user:also this`
	if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != want {
		t.Errorf("sent\n%s\nwant\n%s", got, want)
	}
}

// RefusesField tells a server's refusal of a field from a message that quotes it.
func TestRefusesField(t *testing.T) {
	for msg, want := range map[string]bool{
		"Unrecognized request argument supplied: stream_options": true,
		"stream_options: Extra inputs are not permitted":         true,
		"Unknown parameter: 'stream_options'.":                   true,
		"blocked: {\"stream_options\":{}}":                       false,
		"rate limited":                                           false,
		// The words of a refusal elsewhere in an error that quotes the request.
		`blocked: {"stream_options":{"include_usage":true},"model":"m","messages":[{"role":"user","content":"remove the unknown pods"}]}`:            false,
		`Unsupported value: 'messages[3].role' does not support 'tool' with this model. Request: {"messages":[{"role":"tool"}],"stream_options":{}}`: false,
	} {
		if got := RefusesField(msg, "stream_options"); got != want {
			t.Errorf("RefusesField(%q) = %v; want %v", msg, got, want)
		}
	}
	if !RefusesField("Unknown field: maxtokens", "maxTokens") {
		t.Error("the field's case should not matter")
	}
}

// A resend after Initialize is a new turn: the input of a request that failed before is
// not taken for it, even when the restored history happens to be as long.
func TestOpenAIInitializeClearsTheFailedInput(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			writeStatus(w, http.StatusServiceUnavailable, `{"error":{"message":"down"}}`)
			return
		}
		writeCompletion(w, "ok")
	})
	chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
	if _, err := chat.Send(context.Background(), "hi"); err == nil {
		t.Fatal("want the 503")
	}
	if err := chat.Initialize([]*api.Message{{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "other convo"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.Send(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != "system:sys|user:other convo|user:hi" {
		t.Errorf("sent %s", got)
	}
}

// A user message the endpoint refused as it was (a content filter, a context window
// overflow) is not kept, so the next turn can go out; a turn of tool results is kept,
// as its calls need their results.
func TestOpenAIRefusedRequestDropsTheUserMessage(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d streaming=%v", status, streaming), func(t *testing.T) {
				srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
					switch {
					case n == 1:
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"list","arguments":"{}"}}]}}]}`)
					case n == 2 || n == 3:
						writeStatus(w, status, `{"error":{"message":"blocked by content policy","type":"invalid_request_error"}}`)
					case streaming:
						w.Header().Set("Content-Type", "text/event-stream")
						writeChunk(w, textChunk("done"))
						writeChunk(w, "[DONE]")
					default:
						writeCompletion(w, "done")
					}
				})
				chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
				send := func(c any) error {
					if !streaming {
						_, err := chat.Send(context.Background(), c)
						return err
					}
					it, err := chat.SendStreaming(context.Background(), c)
					return drainOpenAI(t, it, err)
				}
				if _, err := chat.Send(context.Background(), "hi"); err != nil { // the model calls list
					t.Fatal(err)
				}
				if err := send(FunctionCallResult{ID: "call_1", Name: "list", Result: map[string]any{"n": 1}}); err == nil {
					t.Fatal("want the refusal of the tool results")
				}
				if err := send("a huge question"); err == nil {
					t.Fatal("want the refusal of the question")
				}
				if err := send("a smaller question"); err != nil {
					t.Fatal(err)
				}
				want := `system:sys|user:hi|assistant call(call_1 list {})|tool:{"n":1} for(call_1)|user:a smaller question`
				if got := strings.Join(messageShape(t, srv.body(t, 3)), "|"); got != want {
					t.Errorf("sent\n%s\nwant\n%s", got, want)
				}
			})
		}
	}
}

// After an empty reply, or a stream the caller stopped reading, a resend of the same
// input goes out with it once.
func TestOpenAIUnansweredInputResentOnce(t *testing.T) {
	for name, first := range map[string]func(w http.ResponseWriter){
		"empty completion": func(w http.ResponseWriter) { writeCompletion(w, "") },
		"empty stream": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":"length"}]}`)
			writeChunk(w, "[DONE]")
		},
		"stream not read to its end": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			writeChunk(w, textChunk("one"))
			writeChunk(w, textChunk("two"))
			writeChunk(w, "[DONE]")
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				if n == 1 {
					first(w)
					return
				}
				writeCompletion(w, "ok")
			})
			chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
			if name == "empty completion" {
				if _, err := chat.Send(context.Background(), "a"); err != nil {
					t.Fatal(err)
				}
			} else {
				it, err := chat.SendStreaming(context.Background(), "a")
				if err != nil {
					t.Fatal(err)
				}
				for range it {
					break // the first response is enough, or the only one
				}
			}
			if _, err := chat.Send(context.Background(), "a"); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != "system:sys|user:a" {
				t.Errorf("resend sent %s", got)
			}
		})
	}
}

// A stream's failure is recorded before its error reaches the caller: a caller that
// resends from inside the loop sends the input once, and the loop's end does not undo
// that resend's turn.
func TestOpenAIStreamFailureRecordedBeforeItIsYielded(t *testing.T) {
	for name, first := range map[string]func(w http.ResponseWriter){
		"stream error": func(w http.ResponseWriter) {
			writeChunk(w, textChunk("partial"))
			writeChunk(w, `{"error":{"message":"boom","type":"server_error"}}`)
		},
		"refusal": func(w http.ResponseWriter) {
			writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","refusal":"no"}}]}`)
			writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
			writeChunk(w, "[DONE]")
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
				if n == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					first(w)
					return
				}
				writeCompletion(w, "ok")
			})
			chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
			it, err := chat.SendStreaming(context.Background(), "a")
			if err != nil {
				t.Fatal(err)
			}
			resent := false
			for _, err := range it {
				if err != nil {
					if _, err := chat.Send(context.Background(), "a"); err != nil {
						t.Fatal(err)
					}
					resent = true
					break
				}
			}
			if !resent {
				t.Fatal("the stream reported no error")
			}
			if _, err := chat.Send(context.Background(), "b"); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != "system:sys|user:a" {
				t.Errorf("resend sent %s", got)
			}
			if got := strings.Join(messageShape(t, srv.body(t, 2)), "|"); got != "system:sys|user:a|assistant:ok|user:b" {
				t.Errorf("next turn sent %s", got)
			}
		})
	}
}

// The failed input is kept as a copy: a caller that reuses its slice for the next
// input sends that input, not a resend.
func TestOpenAIFailedInputIsACopy(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			writeChunk(w, textChunk("partial"))
			writeChunk(w, `{"error":{"message":"boom","type":"server_error"}}`)
			return
		}
		writeCompletion(w, "ok")
	})
	chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
	buf := []any{"a"}
	it, err := chat.SendStreaming(context.Background(), buf...)
	if e := drainOpenAI(t, it, err); e == nil {
		t.Fatal("the failing stream reported no error")
	}
	buf[0] = "b"
	if _, err := chat.Send(context.Background(), buf...); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(messageShape(t, srv.body(t, 1)), "|"); got != "system:sys|user:a|user:b" {
		t.Errorf("next request sent %s", got)
	}
}

// An empty reply is recorded as failed before the usage is yielded: a caller that sends from inside
// the loop on the usage response keeps that turn, and its next input is not taken for a resend.
func TestOpenAIEmptyReplyRecordedBeforeTheUsage(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":"length"}]}`)
			writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}}`)
			writeChunk(w, "[DONE]")
			return
		}
		writeCompletion(w, "ok")
	})
	chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
	it, err := chat.SendStreaming(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	sent := false
	for r, err := range it {
		if err != nil {
			t.Fatal(err)
		}
		if r != nil && r.UsageMetadata() != nil && !sent {
			if _, err := chat.Send(context.Background(), "b"); err != nil {
				t.Fatal(err)
			}
			sent = true
		}
	}
	if !sent {
		t.Fatal("no usage response")
	}
	if _, err := chat.Send(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(messageShape(t, srv.body(t, 2)), "|"); got != "system:sys|user:a|user:b|assistant:ok|user:a" {
		t.Errorf("next turn sent %s", got)
	}
}
