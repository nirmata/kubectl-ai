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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openai "github.com/openai/openai-go"

	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/api"
	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/journal"
)

// chatServer is a chat completions endpoint that records each request body and
// answers with handle.
type chatServer struct {
	*httptest.Server
	mu       sync.Mutex
	bodies   []map[string]any
	requests atomic.Int32
}

func newChatServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, n int)) *chatServer {
	t.Helper()
	s := &chatServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(s.requests.Add(1))
		if r.URL.Path != "/chat/completions" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		handle(w, r, n)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *chatServer) body(t *testing.T, i int) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.bodies) {
		t.Fatalf("server got %d requests, want more than %d", len(s.bodies), i)
	}
	return s.bodies[i]
}

func newTestOpenAIClient(t *testing.T, baseURL string) *OpenAIClient {
	t.Helper()
	c, err := NewOpenAIClient(context.Background(), ClientOptions{APIKey: "test-key", BaseURL: baseURL})
	if err != nil {
		t.Fatalf("NewOpenAIClient: %v", err)
	}
	return c
}

func writeCompletion(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`, content)
}

func writeChunk(w http.ResponseWriter, data string) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	w.(http.Flusher).Flush()
}

func textChunk(text string) string {
	return fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":%q}}]}`, text)
}

// role, tool call ids and tool_call_id of each message in a request body.
func messageShape(t *testing.T, body map[string]any) []string {
	t.Helper()
	msgs, _ := body["messages"].([]any)
	var shape []string
	for _, m := range msgs {
		msg := m.(map[string]any)
		s := msg["role"].(string)
		if content, ok := msg["content"].(string); ok && content != "" {
			s += ":" + content
		}
		if calls, ok := msg["tool_calls"].([]any); ok {
			for _, c := range calls {
				call := c.(map[string]any)
				fn := call["function"].(map[string]any)
				s += fmt.Sprintf(" call(%s %s %s)", call["id"], fn["name"], fn["arguments"])
			}
		}
		if id, ok := msg["tool_call_id"].(string); ok {
			s += " for(" + id + ")"
		}
		shape = append(shape, s)
	}
	return shape
}

// A follow-up turn must carry the earlier turns, the model's tool calls and their
// results; without them the model has no context and repeats its tool calls.
func TestOpenAIInitializeRestoresHistory(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) { writeCompletion(w, "done") })
	c := newTestOpenAIClient(t, srv.URL)

	history := []*api.Message{
		{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "list the policies"},
		{Source: api.MessageSourceModel, Type: api.MessageTypeText, Payload: "Let me look."},
		// Two calls of one turn, in two of the payload shapes the stores use (see
		// TestOpenAIToolCallPayloadShapes for the others).
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{
			"id": "call_1", "name": "list_policies", "arguments": map[string]any{"namespace": "default"},
		}},
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest,
			Payload: `{"tool_call":{"id":"call_2","name":"read_file","arguments":"{\"path\":\"/a\"}"}}`},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{
			"id": "call_1", "result": map[string]any{"policies": []any{"p1"}},
		}},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse,
			Payload: `{"tool_call_id":"call_2","result":"file a"}`},
		{Source: api.MessageSourceModel, Type: api.MessageTypeText, Payload: "There is one policy, p1."},
		{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "and in kube-system?"},
		// A call whose result was never saved, and a result with no call: both dropped.
		{Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{
			"id": "call_3", "name": "list_policies", "arguments": map[string]any{"namespace": "kube-system"},
		}},
		{Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{
			"id": "call_9", "result": "orphan",
		}},
		{Source: api.MessageSourceModel, Type: api.MessageTypeError, Payload: "boom"},
		{Source: api.MessageSourceModel, Type: api.MessageTypeText, Payload: "None there."},
	}

	chat := c.StartChat("be brief", "m")
	if err := chat.Initialize(history); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := chat.Send(context.Background(), "thanks"); err != nil {
		t.Fatalf("Send: %v", err)
	}

	got := messageShape(t, srv.body(t, 0))
	want := []string{
		"system:be brief",
		"user:list the policies",
		`assistant:Let me look. call(call_1 list_policies {"namespace":"default"}) call(call_2 read_file {"path":"/a"})`,
		`tool:{"policies":["p1"]} for(call_1)`,
		"tool:file a for(call_2)",
		"assistant:There is one policy, p1.",
		"user:and in kube-system?",
		"assistant:None there.",
		"user:thanks",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("request messages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Initialize replaces the restored turns, so a second Initialize does not repeat them,
// and the system prompt stays first.
func TestOpenAIInitializeTwiceKeepsOneCopy(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) { writeCompletion(w, "ok") })
	chat := newTestOpenAIClient(t, srv.URL).StartChat("sys", "m")
	history := []*api.Message{{Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "hi"}}
	for range 2 {
		if err := chat.Initialize(history); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
	}
	if _, err := chat.Send(context.Background(), "again"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := strings.Join(messageShape(t, srv.body(t, 0)), "|")
	if got != "system:sys|user:hi|user:again" {
		t.Fatalf("messages = %s", got)
	}
}

// Each chunk reaches the caller as the server sends it, before the stream ends, and
// the usage of the whole reply comes last in a response that still has a candidate.
func TestOpenAIStreamArrivesAsItIsSent(t *testing.T) {
	for _, recorder := range []string{"default", "custom"} {
		t.Run(recorder, func(t *testing.T) {
			release := make(chan struct{})
			srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
				w.Header().Set("Content-Type", "text/event-stream")
				writeChunk(w, textChunk("first "))
				<-release
				writeChunk(w, textChunk("second"))
				writeChunk(w, `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`)
				writeChunk(w, "[DONE]")
			})
			ctx := context.Background()
			var rec *eventRecorder
			if recorder == "custom" {
				rec = &eventRecorder{}
				ctx = journal.ContextWithRecorder(ctx, rec)
			}
			chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")

			start := make(chan struct{})
			var stream ChatResponseIterator
			var err error
			go func() {
				defer close(start)
				stream, err = chat.SendStreaming(ctx, "hi")
			}()
			select {
			case <-start:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("SendStreaming waited for the whole stream")
			}
			if err != nil {
				close(release)
				t.Fatalf("SendStreaming: %v", err)
			}

			var texts []string
			var usage any
			for resp, err := range stream {
				if err != nil {
					t.Fatalf("stream: %v", err)
				}
				if len(resp.Candidates()) == 0 {
					t.Fatal("a response has no candidate")
				}
				for _, p := range resp.Candidates()[0].Parts() {
					if s, ok := p.AsText(); ok {
						texts = append(texts, s)
						if len(texts) == 1 {
							close(release) // the rest is sent only after the first chunk arrived
						}
					}
				}
				if u := resp.UsageMetadata(); u != nil {
					usage = u
				}
			}
			if strings.Join(texts, "") != "first second" {
				t.Fatalf("texts = %q", texts)
			}
			u, ok := usage.(openai.CompletionUsage)
			if !ok || u.PromptTokens != 11 || u.CompletionTokens != 2 {
				t.Fatalf("usage = %#v", usage)
			}
			opts, _ := srv.body(t, 0)["stream_options"].(map[string]any)
			if opts["include_usage"] != true {
				t.Fatalf("stream_options = %#v, want include_usage", srv.body(t, 0)["stream_options"])
			}
			if rec != nil && !strings.Contains(rec.responses(), "second") {
				t.Fatalf("journal did not record the whole stream: %q", rec.responses())
			}
		})
	}
}

// A stream that goes silent is ended after streamIdle with a timeout that
// RetryChat retries; one that keeps sending runs past streamIdle.
func TestOpenAIStreamIdleTimeout(t *testing.T) {
	stall := make(chan struct{})
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, n int) {
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			for i := range 6 { // 6 x 50 ms: longer than streamIdle in total
				writeChunk(w, textChunk(fmt.Sprint(i)))
				time.Sleep(50 * time.Millisecond)
			}
			writeChunk(w, "[DONE]")
			return
		}
		writeChunk(w, textChunk("then silence"))
		<-stall
	})
	t.Cleanup(func() { close(stall) }) // before the server's Close, which waits for the handler
	c := newTestOpenAIClient(t, srv.URL)
	c.streamIdle = 200 * time.Millisecond
	if c.replyHTTP.Timeout != 0 {
		t.Fatalf("reply client Timeout = %v, want none", c.replyHTTP.Timeout)
	}

	read := func() (string, error) {
		stream, err := c.StartChat("", "m").SendStreaming(context.Background(), "hi")
		if err != nil {
			return "", err
		}
		var b strings.Builder
		for resp, err := range stream {
			if err != nil {
				return b.String(), err
			}
			for _, p := range resp.Candidates()[0].Parts() {
				if s, ok := p.AsText(); ok {
					b.WriteString(s)
				}
			}
		}
		return b.String(), nil
	}

	if text, err := read(); err != nil || text != "012345" {
		t.Fatalf("steady stream: text %q, err %v", text, err)
	}
	began := time.Now()
	text, err := read()
	if err == nil {
		t.Fatalf("silent stream ended without error, text %q", text)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !DefaultIsRetryableError(err) {
		t.Fatalf("silent stream error = %v, want a retryable timeout", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("silent stream ended after %v", took)
	}
}

// An error status reaches the caller as an *APIError with that status, after one
// request: the chat calls turn openai-go's own retries off, as RetryChat retries them.
func TestOpenAIErrorsCarryTheStatus(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusBadGateway} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/streaming=%v", status, streaming), func(t *testing.T) {
				srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					fmt.Fprint(w, `{"error":{"message":"gateway says no","type":"x","code":"y"}}`)
				})
				chat := newTestOpenAIClient(t, srv.URL).StartChat("", "m")
				var err error
				if streaming {
					_, err = chat.SendStreaming(context.Background(), "hi")
				} else {
					_, err = chat.Send(context.Background(), "hi")
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != status || apiErr.Message != "gateway says no" {
					t.Fatalf("err = %v, want APIError with status %d", err, status)
				}
				if n := srv.requests.Load(); n != 1 {
					t.Fatalf("server got %d requests, want 1", n)
				}
				retry := status == http.StatusTooManyRequests || status == http.StatusBadGateway
				if DefaultIsRetryableError(err) != retry {
					t.Fatalf("retryable = %v, want %v", !retry, retry)
				}
			})
		}
	}
}

// The journal never records credential headers.
func TestJournalRedactsCredentials(t *testing.T) {
	srv := newChatServer(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Set-Cookie", "session=planted-cookie")
		writeCompletion(w, "ok")
	})
	rec := &eventRecorder{}
	ctx := journal.ContextWithRecorder(context.Background(), rec)
	c, err := NewOpenAIClient(ctx, ClientOptions{APIKey: "sk-planted-secret", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("Api-Key", "planted-key")
	req.Header.Set("Authorization", "Bearer sk-planted-secret")
	req.Header.Set("X-Goog-Api-Key", "planted-goog")
	req.Header.Set("X-Amz-Security-Token", "planted-amz")
	resp, err := c.replyHTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := c.StartChat("", "m").Send(ctx, "hi"); err != nil {
		t.Fatal(err)
	}
	all := rec.requests()
	if strings.Contains(all, "planted") || !strings.Contains(all, "Authorization: REDACTED") || !strings.Contains(all, "Api-Key: REDACTED") ||
		!strings.Contains(all, "X-Goog-Api-Key: REDACTED") || !strings.Contains(all, "X-Amz-Security-Token: REDACTED") {
		t.Fatalf("journal request dumps:\n%s", all)
	}
	if h := rec.collect(journal.ActionHTTPResponse, "headers"); strings.Contains(h, "planted") || !strings.Contains(h, "REDACTED") {
		t.Fatalf("journal response headers:\n%s", h)
	}
}

type eventRecorder struct {
	mu     sync.Mutex
	events []*journal.Event
}

func (r *eventRecorder) Write(_ context.Context, e *journal.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return nil
}

func (r *eventRecorder) Close() error { return nil }

func (r *eventRecorder) collect(action, key string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, e := range r.events {
		if e.Action == action {
			p, _ := e.Payload.(map[string]any)
			fmt.Fprintf(&b, "%v\n", p[key])
		}
	}
	return b.String()
}

func (r *eventRecorder) requests() string  { return r.collect(journal.ActionHTTPRequest, "request") }
func (r *eventRecorder) responses() string { return r.collect(journal.ActionHTTPResponse, "body") }
