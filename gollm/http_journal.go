// Copyright 2025 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gollm

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/journal"

	"k8s.io/klog/v2"
)

// journalingRoundTripper wraps an existing http.RoundTripper to record requests and responses.
type journalingRoundTripper struct {
	next http.RoundTripper // The actual transport that does the network call
}

// RoundTrip satisfies the http.RoundTripper interface. It intercepts an HTTP request,
// logs it, passes it to the next handler, and then logs the response.
// It includes special handling to correctly parse and summarize streaming responses.
func (jrt *journalingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := journal.RecorderFromContext(req.Context())
	// The default recorder logs each event at V(2). A request and its response carry
	// the endpoint, the prompt and the reply: log them only at V(4).
	if _, ok := recorder.(*journal.LogRecorder); ok && !klog.V(4).Enabled() {
		return jrt.next.RoundTrip(req)
	}

	// Log the outgoing request, without its credentials.
	reqBytes, err := httputil.DumpRequestOut(req, true)
	if err == nil {
		err = recorder.Write(req.Context(), &journal.Event{
			Action:  journal.ActionHTTPRequest,
			Payload: map[string]any{"request": redactRequestDump(string(reqBytes))},
		})
		if err != nil {
			klog.Errorf("Error writing outgoing request to journal: %v", err)
		}
	}

	// Pass the request to the next RoundTripper to make the actual network call.
	resp, err := jrt.next.RoundTrip(req)
	if err != nil {
		writeErr := recorder.Write(req.Context(), &journal.Event{
			Action:  journal.ActionHTTPError,
			Payload: map[string]any{"error": "http transport failed", "detail": err.Error()},
		})
		if writeErr != nil {
			klog.Errorf("Error writing RoundTripper error to journal: %v", writeErr)
		}
		klog.V(4).Infof("RoundTripper error: %v", err)
		return nil, err
	}

	// A stream is passed on as it arrives and recorded when it ends.
	if isEventStream(resp) {
		resp.Body = &journalStreamBody{
			ReadCloser: resp.Body,
			record: func(body []byte) {
				writeResponseEvent(req.Context(), recorder, resp, body)
			},
		}
		return resp, nil
	}

	// Read the entire response body so we can log it and then pass it along.
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		// handle error
		klog.Errorf("Error reading response body (for logging): %v", err)
		return nil, err
	}
	resp.Body.Close() // Close the original body

	writeResponseEvent(req.Context(), recorder, resp, bodyBytes)

	// IMPORTANT: Return the original, untouched body to the client.
	resp.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
	return resp, nil
}

func writeResponseEvent(ctx context.Context, recorder journal.Recorder, resp *http.Response, body []byte) {
	err := recorder.Write(ctx, &journal.Event{
		Action: journal.ActionHTTPResponse,
		Payload: map[string]any{
			"status":  resp.Status,
			"headers": redactResponseHeaders(resp.Header),
			"body":    string(body),
		},
	})
	if err != nil {
		// Log the error and continue
		klog.Errorf("Error writing to journal: %v", err)
	}
}

func isEventStream(resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && mediaType == "text/event-stream"
}

// journalStreamBody keeps a copy of a streamed body and records it once, at its
// end or when it is closed.
type journalStreamBody struct {
	io.ReadCloser
	buf    bytes.Buffer
	once   sync.Once
	record func([]byte)
}

func (b *journalStreamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.buf.Write(p[:n])
	if err != nil {
		b.once.Do(func() { b.record(b.buf.Bytes()) })
	}
	return n, err
}

func (b *journalStreamBody) Close() error {
	b.once.Do(func() { b.record(b.buf.Bytes()) })
	return b.ReadCloser.Close()
}

// journalCredentialHeaders are the request headers whose values are never recorded.
var journalCredentialHeaders = []string{"authorization", "proxy-authorization", "api-key", "x-api-key", "x-goog-api-key",
	"x-amz-security-token", "cookie"}

// redactResponseHeaders returns h with the values of Set-Cookie replaced; h is not changed.
func redactResponseHeaders(h http.Header) http.Header {
	if len(h.Values("Set-Cookie")) == 0 {
		return h
	}
	out := h.Clone()
	out["Set-Cookie"] = []string{"REDACTED"}
	return out
}

// redactRequestDump replaces the values of credential headers in a request dump.
func redactRequestDump(dump string) string {
	head, body, found := strings.Cut(dump, "\r\n\r\n")
	lines := strings.Split(head, "\r\n")
	for i, line := range lines {
		name, _, ok := strings.Cut(line, ":")
		if !ok || i == 0 {
			continue
		}
		for _, h := range journalCredentialHeaders {
			if strings.EqualFold(strings.TrimSpace(name), h) {
				lines[i] = name + ": REDACTED"
			}
		}
	}
	out := strings.Join(lines, "\r\n")
	if found {
		out += "\r\n\r\n" + body
	}
	return out
}

// withJournaling is a decorator function that wraps an http.Client's transport
// with the journalingRoundTripper, but only if a recorder is found in the context.
func withJournaling(client *http.Client) *http.Client {
	// wrap the transport
	client.Transport = &journalingRoundTripper{
		next: client.Transport,
	}

	return client
}
