// Copyright 2025 Google LLC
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
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	openai "github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/responses"
	"k8s.io/klog/v2"

	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/api"
)

// Package-level env var storage (OpenAI env)
var (
	openAIEndpoint        string
	openAIAPIBase         string
	openAIModel           string
	openAIUseResponsesAPI bool
)

// init reads and caches OpenAI environment variables:
//   - OPENAI_API_KEY, OPENAI_ENDPOINT, OPENAI_API_BASE, OPENAI_MODEL
//
// These serve as defaults; the model can be overridden by the Cobra --model flag.
// After loading env values, it registers the OpenAI provider factory.
func init() {
	// Load environment variables
	openAIEndpoint = os.Getenv("OPENAI_ENDPOINT")
	openAIAPIBase = os.Getenv("OPENAI_API_BASE")
	openAIModel = os.Getenv("OPENAI_MODEL")

	if val := os.Getenv("OPENAI_USE_RESPONSES_API"); strings.ToLower(val) == "true" {
		openAIUseResponsesAPI = true
		klog.InfoS("Using responses API for openai",
			"baseURL", openAIAPIBase, "endpoint", openAIEndpoint, "model", openAIModel)
	}

	// Register "openai" as the provider ID
	if err := RegisterProvider("openai", newOpenAIClientFactory); err != nil {
		klog.Fatalf("Failed to register openai provider: %v", err)
	}

	// Also register with any aliases defined in config
	aliases := []string{"openai-compatible"}
	for _, alias := range aliases {
		if err := RegisterProvider(alias, newOpenAIClientFactory); err != nil {
			klog.Warningf("Failed to register openai provider alias %q: %v", alias, err)
		}
	}
}

// OpenAIClient implements the gollm.Client interface for OpenAI models.
type OpenAIClient struct {
	client openai.Client
	// replyHTTP has no total timeout. Chat Send bounds its reply with maxReplyWait and
	// SendStreaming with streamIdle, so a long reply is not cut at the 180 s client Timeout.
	replyHTTP *http.Client
	// streamIdle bounds SendStreaming: the upload and the wait for response headers must
	// end within streamIdle, the iterator must start within streamIdle of the headers,
	// and then each chunk must arrive within streamIdle. Otherwise the request is cancelled.
	streamIdle time.Duration
}

// Ensure OpenAIClient implements the Client interface.
var _ Client = &OpenAIClient{}

// NewOpenAIClient creates a new client for interacting with OpenAI.
// Supports custom HTTP client (e.g., for skipping SSL verification).
func NewOpenAIClient(ctx context.Context, opts ClientOptions) (*OpenAIClient, error) {
	apiKey := resolveAPIKey(opts, "openai")
	if apiKey == "" {
		return nil, errors.New("OpenAI API key not found. Set via OPENAI_API_KEY env var or WithAPIKey")
	}

	// Set options for client creation. openai-go's own retries stay on for the calls
	// RetryChat does not wrap (completions, model lists, the Responses API); the chat
	// completion calls turn them off per request (replyOptions).
	options := []option.RequestOption{option.WithAPIKey(apiKey)}

	// Check for custom endpoint or API base URL:
	// WithBaseURL > OPENAI_ENDPOINT > OPENAI_API_BASE
	if _, err := parseBaseURL(opts); err != nil {
		return nil, err
	}
	baseURL := opts.BaseURL
	if baseURL == "" {
		baseURL = openAIEndpoint
	}
	if baseURL == "" {
		baseURL = openAIAPIBase
	}

	if baseURL != "" {
		klog.V(4).Infof("Using custom OpenAI base URL: %s", baseURL)
		options = append(options, option.WithBaseURL(baseURL))
	}

	// Support custom HTTP client (e.g., skip SSL verification)
	httpClient := createCustomHTTPClient(opts.SkipVerifySSL, opts.WrapTransport)
	httpClient = withJournaling(httpClient)
	options = append(options, option.WithHTTPClient(httpClient))
	replyHTTP := *httpClient
	replyHTTP.Timeout = 0

	return &OpenAIClient{
		client:     openai.NewClient(options...),
		replyHTTP:  &replyHTTP,
		streamIdle: maxReplyWait,
	}, nil
}

// Close cleans up any resources used by the client.
func (c *OpenAIClient) Close() error {
	// No specific cleanup needed for the OpenAI client currently.
	return nil
}

// StartChat starts a new chat session.
func (c *OpenAIClient) StartChat(systemPrompt, model string) Chat {
	// Get the model to use for this chat
	selectedModel := getOpenAIModel(model)

	klog.V(1).Infof("Starting new OpenAI chat session with model: %s", selectedModel)

	if openAIUseResponsesAPI {
		// Initialize history with system prompt if provided
		history := responses.ResponseInputParam{}
		if systemPrompt != "" {
			history = append(history, responses.ResponseInputItemUnionParam{
				OfMessage: &responses.EasyInputMessageParam{
					Content: responses.EasyInputMessageContentUnionParam{
						OfString: openai.String(systemPrompt),
					},
					Role: responses.EasyInputMessageRoleSystem,
				},
			})
		}

		return &openAIResponseChatSession{
			client:  c.client,
			history: history,
			model:   selectedModel,
			// functionDefinitions and tools will be set later via SetFunctionDefinitions
			params: responses.ResponseNewParams{
				Model:           selectedModel,
				Temperature:     openai.Float(0.2),
				MaxOutputTokens: openai.Int(2048),
				Reasoning: responses.ReasoningParam{
					Effort: responses.ReasoningEffortLow,
				},
				Store: openai.Bool(false),
			},
		}
	}
	// by default use completion endpoint

	// Initialize history with system prompt if provided
	history := []openai.ChatCompletionMessageParamUnion{}
	if systemPrompt != "" {
		history = append(history, openai.SystemMessage(systemPrompt))
	}

	return &openAIChatSession{
		client:     c.client,
		replyHTTP:  c.replyHTTP,
		streamIdle: c.streamIdle,
		history:    history,
		model:      selectedModel,
		// functionDefinitions and tools will be set later via SetFunctionDefinitions
	}
}

// simpleCompletionResponse is a basic implementation of CompletionResponse.
type simpleCompletionResponse struct {
	content string
}

// Response returns the completion content.
func (r *simpleCompletionResponse) Response() string {
	return r.content
}

// UsageMetadata returns nil for now.
func (r *simpleCompletionResponse) UsageMetadata() any {
	return nil
}

// GenerateCompletion sends a completion request to the OpenAI API.
func (c *OpenAIClient) GenerateCompletion(ctx context.Context, req *CompletionRequest) (CompletionResponse, error) {
	klog.Infof("OpenAI GenerateCompletion called with model: %s", req.Model)
	klog.V(1).Infof("Prompt:\n%s", req.Prompt)

	// Use the Chat Completions API with the new v1.0.0 API
	completion, err := c.client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model: openai.ChatModel(req.Model),
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.UserMessage(req.Prompt),
		},
	})

	if err != nil {
		return nil, openAIError("failed to generate OpenAI completion", err)
	}

	// Check if there are choices and a message
	if len(completion.Choices) == 0 || completion.Choices[0].Message.Content == "" {
		return nil, errors.New("received an empty response from OpenAI")
	}

	// Return the content of the first choice
	resp := &simpleCompletionResponse{
		content: completion.Choices[0].Message.Content,
	}

	return resp, nil
}

// SetResponseSchema is not implemented yet.
func (c *OpenAIClient) SetResponseSchema(schema *Schema) error {
	klog.Warning("OpenAIClient.SetResponseSchema is not implemented yet")
	return nil
}

// ListModels returns a slice of strings with model IDs.
// Note: This may not work with all OpenAI-compatible providers if they don't fully implement
// the Models.List endpoint or return data in a different format.
func (c *OpenAIClient) ListModels(ctx context.Context) ([]string, error) {
	res, err := c.client.Models.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("error listing models from OpenAI: %w", err)
	}

	modelIDs := make([]string, 0, len(res.Data))
	for _, model := range res.Data {
		modelIDs = append(modelIDs, model.ID)
	}

	return modelIDs, nil
}

// Chat Session Implementation

type openAIChatSession struct {
	client              openai.Client
	replyHTTP           *http.Client  // nil: the client's own (tests that build a session directly)
	streamIdle          time.Duration // 0: maxReplyWait
	history             []openai.ChatCompletionMessageParamUnion
	model               string
	functionDefinitions []*FunctionDefinition            // Stored in gollm format
	tools               []openai.ChatCompletionToolParam // Stored in OpenAI format
	noStreamUsage       bool                             // the endpoint refused stream_options once
	// failedInput is the contents of the last request that failed, kept in the history
	// (failedLen long after it, failedBefore before it was added); a resend of the same
	// contents is not added again.
	failedInput  []any
	failedLen    int
	failedBefore []openai.ChatCompletionMessageParamUnion
}

// Ensure openAIChatSession implements the Chat interface.
var _ Chat = (*openAIChatSession)(nil)

// SetFunctionDefinitions stores the function definitions and converts them to OpenAI format.
func (cs *openAIChatSession) SetFunctionDefinitions(defs []*FunctionDefinition) error {
	cs.functionDefinitions = defs
	cs.tools = nil // Clear previous tools
	if len(defs) > 0 {
		cs.tools = make([]openai.ChatCompletionToolParam, len(defs))
		for i, gollmDef := range defs {
			klog.Infof("Processing function definition: %s", gollmDef.Name)

			// Process function parameters
			params, err := cs.convertFunctionParameters(gollmDef)
			if err != nil {
				return fmt.Errorf("failed to process parameters for function %s: %w", gollmDef.Name, err)
			}

			cs.tools[i] = openai.ChatCompletionToolParam{
				Function: openai.FunctionDefinitionParam{
					Name:        gollmDef.Name,
					Description: openai.String(gollmDef.Description),
					Parameters:  params,
				},
			}
		}
	}
	klog.V(1).Infof("Set %d function definitions for OpenAI chat session", len(cs.functionDefinitions))
	return nil
}

// addInput appends contents to the history for a request, unless they are the input of
// the last request, which failed and left them there: RetryChat's next attempt, or the
// caller's resend, then goes out with them once. It returns the history from before
// the input was added, for undoInput.
//
// A failed request keeps its input in the history rather than taking it out. Tool
// results already ran: without them the next turn would lose the calls they answer,
// and the model would not know that, say, a delete happened. A user message the model
// never answered is a valid history too. Only a request the endpoint refused as it was
// (undoInput) loses a user message, so that the caller can change it.
func (cs *openAIChatSession) addInput(contents []any) ([]openai.ChatCompletionMessageParamUnion, error) {
	if cs.failedInput != nil && len(cs.history) == cs.failedLen && reflect.DeepEqual(contents, cs.failedInput) {
		cs.failedInput = nil
		klog.V(2).Info("OpenAI chat: resending the input of the failed request, already in the history")
		return cs.failedBefore, nil
	}
	cs.failedInput = nil
	before := cs.history
	if err := cs.addContents(contents); err != nil {
		cs.history = before
		return nil, err
	}
	return before, nil
}

// failed records that the request for contents failed; its input stays in the history.
// before is the history addInput returned for it.
func (cs *openAIChatSession) failed(contents []any, before []openai.ChatCompletionMessageParamUnion) {
	// A copy: a caller may reuse its slice, and a later input must not look like a resend.
	cs.failedInput, cs.failedLen, cs.failedBefore = slices.Clone(contents), len(cs.history), before
}

// failedRequest records a request that failed before any reply. One the endpoint
// refused as it was (400, 413 or 422: a content filter, a context window overflow)
// that carried only user messages is taken out of the history, as Anthropic and
// Bedrock do: kept, it would fail every later turn, and the caller could not change
// it. A turn with tool results stays (see addInput).
func (cs *openAIChatSession) failedRequest(contents []any, before []openai.ChatCompletionMessageParamUnion, err error) {
	var apiErr *openai.Error
	refused := errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusBadRequest ||
		apiErr.StatusCode == http.StatusRequestEntityTooLarge || apiErr.StatusCode == http.StatusUnprocessableEntity)
	if refused && !slices.ContainsFunc(contents, isFunctionCallResult) {
		cs.history, cs.failedInput = before, nil
		klog.V(2).Info("OpenAI chat: the endpoint refused the request; its user message is not kept")
		return
	}
	cs.failed(contents, before)
}

func isFunctionCallResult(c any) bool {
	_, ok := c.(FunctionCallResult)
	return ok
}

// appendReply adds the model's reply to the history and reports whether it did. An
// empty reply is not added: the API refuses an assistant message with neither content
// nor tool calls, so keeping one would fail every later turn.
func (cs *openAIChatSession) appendReply(msg openai.ChatCompletionMessage) bool {
	if msg.Content == "" && len(msg.ToolCalls) == 0 && msg.Refusal == "" {
		klog.V(2).Info("OpenAI chat: empty reply not added to history")
		return false
	}
	cs.history = append(cs.history, msg.ToParam())
	klog.V(2).InfoS("Added assistant message to history", "content_present", msg.Content != "", "tool_calls", len(msg.ToolCalls))
	return true
}

// Send sends the user message(s), appends to history, and gets the LLM response.
func (cs *openAIChatSession) Send(ctx context.Context, contents ...any) (ChatResponse, error) {
	klog.V(1).InfoS("openAIChatSession.Send called", "model", cs.model, "history_len", len(cs.history))

	before, err := cs.addInput(contents)
	if err != nil {
		return nil, err
	}

	// Prepare and send API request
	chatReq := openai.ChatCompletionNewParams{
		Model:    openai.ChatModel(cs.model),
		Messages: cs.history,
	}
	if len(cs.tools) > 0 {
		chatReq.Tools = cs.tools
	}

	// Call the OpenAI API. The 180 s client Timeout would cut off a long reply;
	// allow maxReplyWait instead.
	klog.V(1).InfoS("Sending request to OpenAI Chat API", "model", cs.model, "messages", len(chatReq.Messages), "tools", len(chatReq.Tools))
	ctx, cancel := context.WithTimeout(ctx, maxReplyWait)
	defer cancel()
	completion, err := cs.client.Chat.Completions.New(ctx, chatReq, cs.replyOptions()...)
	if err != nil {
		cs.failedRequest(contents, before, err)
		// The error text can carry the endpoint and the response body.
		klog.V(4).Infof("OpenAI ChatCompletion API error: %v", err)
		return nil, openAIError("OpenAI chat completion failed", err)
	}
	klog.V(1).InfoS("Received response from OpenAI Chat API", "id", completion.ID, "choices", len(completion.Choices))

	// Process the response
	if len(completion.Choices) == 0 {
		cs.failed(contents, before)
		klog.Warning("Received response with no choices from OpenAI")
		return nil, errors.New("received empty response from OpenAI (no choices)")
	}

	// Add assistant's response (first choice) to history; after an empty one, the input
	// stays as for a failed request, so a resend does not add it twice.
	if !cs.appendReply(completion.Choices[0].Message) {
		cs.failed(contents, before)
	}

	// Wrap the response
	resp := &openAIChatResponse{
		openaiCompletion: completion,
	}

	return resp, nil
}

// SendStreaming sends the user message(s) and returns an iterator for the LLM response stream.
func (cs *openAIChatSession) SendStreaming(ctx context.Context, contents ...any) (ChatResponseIterator, error) {
	klog.V(1).InfoS("Starting OpenAI streaming request", "model", cs.model)

	before, err := cs.addInput(contents)
	if err != nil {
		return nil, err
	}

	// Prepare and send API request
	chatReq := openai.ChatCompletionNewParams{
		Model:    openai.ChatModel(cs.model),
		Messages: cs.history,
	}
	if len(cs.tools) > 0 {
		chatReq.Tools = cs.tools
	}
	// Ask for the token usage of the whole reply; it comes in a last chunk with no choices.
	// An endpoint that refuses the field is asked once more without it, and not again.
	if !cs.noStreamUsage {
		chatReq.StreamOptions = openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)}
	}

	// Start the OpenAI streaming request
	klog.V(1).InfoS("Sending streaming request to OpenAI API",
		"model", cs.model,
		"messageCount", len(chatReq.Messages),
		"toolCount", len(chatReq.Tools))

	// Nothing else bounds the upload, the header wait or the stream: the reply client
	// has no total timeout. Cancel an upload and header wait longer than streamIdle;
	// then, re-armed at the headers, an iterator not run within streamIdle or a stream
	// that goes silent for streamIdle.
	idleFor := cs.streamIdle
	if idleFor <= 0 {
		idleFor = maxReplyWait
	}
	ctx, cancel := context.WithCancelCause(ctx)
	idle := time.AfterFunc(idleFor, func() { cancel(errOpenAIStreamIdle) })
	stream := cs.client.Chat.Completions.NewStreaming(ctx, chatReq, cs.replyOptions()...)
	if err := stream.Err(); err != nil && !cs.noStreamUsage && refusesStreamOptions(err) {
		stream.Close()
		cs.noStreamUsage = true
		klog.Warning("OpenAI endpoint refused stream_options; streaming without token usage")
		chatReq.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
		idle.Reset(idleFor)
		stream = cs.client.Chat.Completions.NewStreaming(ctx, chatReq, cs.replyOptions()...)
	}
	if err := stream.Err(); err != nil {
		idle.Stop()
		defer cancel(nil)
		stream.Close()
		cs.failedRequest(contents, before, err)
		klog.V(4).Infof("Error starting OpenAI stream: %v", err)
		return nil, openAIError("OpenAI streaming error", streamCause(ctx, err))
	}
	idle.Reset(idleFor)

	// Create an accumulator to track the full response
	acc := openai.ChatCompletionAccumulator{}

	// Create and return the stream iterator
	return func(yield func(ChatResponse, error) bool) {
		defer cancel(nil)
		defer idle.Stop()
		defer stream.Close()
		// Unless the reply is added to the history, the input stays as for a failed
		// request: a stream that failed, was refused, came back empty, or that the
		// caller stopped reading. An error is recorded before it is yielded, so a
		// caller that resends from inside the loop sends a resend.
		settled := false
		fail := func() {
			if !settled {
				settled = true
				cs.failed(contents, before)
			}
		}
		defer fail()

		var lastResponseChunk *openAIChatStreamResponse
		var currentContent strings.Builder
		var currentToolCalls []openai.ChatCompletionMessageToolCall
		// usage is the last usage a chunk carried: OpenAI sends it once, in a last chunk
		// with no choices; a server that sends running totals on every chunk ends with
		// the total. The accumulator adds the chunks' usage up, which would count such
		// a server's tokens many times.
		var usage openai.CompletionUsage

		// Process stream chunks
		for stream.Next() {
			idle.Reset(idleFor)
			chunk := stream.Current()
			if chunk.Usage.TotalTokens > 0 {
				usage = chunk.Usage
			}

			// Update the accumulator with the new chunk
			acc.AddChunk(chunk)

			// Handle content completion
			if _, ok := acc.JustFinishedContent(); ok {
				klog.V(2).Info("Content stream finished")
			}

			// Handle refusal completion
			if refusal, ok := acc.JustFinishedRefusal(); ok {
				klog.V(2).Infof("Refusal stream finished: %v", refusal)
				fail()
				yield(nil, fmt.Errorf("model refused to respond: %v", refusal))
				return
			}

			// Handle tool call completion
			var toolCallsForThisChunk []openai.ChatCompletionMessageToolCall
			if tool, ok := acc.JustFinishedToolCall(); ok {
				klog.V(2).Infof("Tool call finished: %s %s", tool.Name, tool.Arguments)
				newToolCall := openai.ChatCompletionMessageToolCall{
					ID: tool.ID,
					Function: openai.ChatCompletionMessageToolCallFunction{
						Name:      tool.Name,
						Arguments: tool.Arguments,
					},
				}
				currentToolCalls = append(currentToolCalls, newToolCall)
				// Only include the newly finished tool call in this chunk
				toolCallsForThisChunk = []openai.ChatCompletionMessageToolCall{newToolCall}
			}

			streamResponse := &openAIChatStreamResponse{
				streamChunk: chunk,
				accumulator: acc,
				content:     "", // Default to empty content
				toolCalls:   toolCallsForThisChunk,
			}

			// Only process content if there are choices and a delta
			if len(chunk.Choices) > 0 {
				delta := chunk.Choices[0].Delta
				if delta.Content != "" {
					currentContent.WriteString(delta.Content)
					streamResponse.content = delta.Content // Only set content if there's new content
				}
			}

			// Keep track of the last response for history
			lastResponseChunk = &openAIChatStreamResponse{
				streamChunk: chunk,
				accumulator: acc,
				content:     currentContent.String(), // Full accumulated content for history
				toolCalls:   currentToolCalls,
			}

			// Only yield if there's actual content or tool calls to report
			if streamResponse.content != "" || len(streamResponse.toolCalls) > 0 {
				if !yield(streamResponse, nil) {
					return
				}
			}
		}

		// Check for errors after streaming completes
		if err := stream.Err(); err != nil { // a partial reply is not kept
			// The error text can carry the endpoint and the response body.
			klog.V(4).Infof("Error in OpenAI streaming: %v", err)
			fail()
			yield(nil, openAIStreamError(streamCause(ctx, err)))
			return
		}
		idle.Stop()

		// Update conversation history with the complete message
		if lastResponseChunk != nil {
			settled = cs.appendReply(openai.ChatCompletionMessage{
				Content:   currentContent.String(),
				Role:      "assistant",
				ToolCalls: currentToolCalls,
			})
		}
		fail() // no reply was kept: record that before the usage is yielded

		// The usage chunk has no choices and so was not yielded above. Only this last
		// response reports usage, so a caller that adds up every response counts it once.
		if usage.TotalTokens > 0 {
			yield(&openAIChatStreamResponse{accumulator: acc, usage: &usage}, nil)
		}
	}, nil
}

// errOpenAIStreamIdle is the cause of a stream cancelled by its idle timer. It is a
// timeout, so DefaultIsRetryableError retries it.
var errOpenAIStreamIdle = fmt.Errorf("OpenAI stream idle: %w", context.DeadlineExceeded)

// streamCause returns the idle timeout in place of the context.Canceled that the
// HTTP stack reports when the idle timer cancelled the request.
func streamCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); errors.Is(cause, errOpenAIStreamIdle) && !errors.Is(err, errOpenAIStreamIdle) {
		return fmt.Errorf("%w (%v)", cause, err)
	}
	return err
}

// replyOptions sends a chat request through the client without a total timeout and
// without openai-go's own retries: RetryChat retries chats, and would otherwise repeat
// each of openai-go's attempts.
func (cs *openAIChatSession) replyOptions() []option.RequestOption {
	opts := []option.RequestOption{option.WithMaxRetries(0)}
	if cs.replyHTTP != nil {
		opts = append(opts, option.WithHTTPClient(cs.replyHTTP))
	}
	return opts
}

// refusesStreamOptions reports whether err is an endpoint's 400 or 422 to the
// stream_options field, which older OpenAI-compatible servers do not know: the error
// names the field as its param, or its message names it as a field it does not take.
// A refusal that merely quotes the request (a content filter echoing the body) is not.
func refusesStreamOptions(err error) bool {
	var apiErr *openai.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest && apiErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	if apiErr.Param == "stream_options" {
		return true
	}
	msg := apiErr.Message
	if msg == "" {
		msg = apiErr.RawJSON()
	}
	return RefusesField(msg, "stream_options")
}

// RefusesField reports whether an error message names field as a parameter the server
// does not accept ("unrecognized request argument", "extra inputs are not permitted",
// "unknown field", ...), as opposed to a message that only quotes the request.
func RefusesField(msg, field string) bool {
	m, f := strings.ToLower(msg), strings.ToLower(field)
	if f == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(m[i:], f)
		if j < 0 {
			return false
		}
		at := i + j
		near := m[max(0, at-refusalWindow):min(len(m), at+len(f)+refusalWindow)]
		for _, w := range []string{"unrecognized", "unknown", "unsupported", "not supported", "extra", "not permitted",
			"not allowed", "unexpected", "additional propert", "invalid field", "no such"} {
			if strings.Contains(near, w) {
				return true
			}
		}
		i = at + len(f)
	}
}

// refusalWindow is how far from the field's name, in bytes, RefusesField looks for the
// words of a refusal: an error that quotes the whole request can hold them elsewhere.
const refusalWindow = 48

// openAIStreamErrorPrefix starts openai-go's error for an error event sent after the
// stream began; the rest is the event's error object.
const openAIStreamErrorPrefix = "received error while streaming: "

// openAIStreamError is openAIError for an error that ended a started stream. An error
// event in the stream becomes an *APIError with the status its type or code stands
// for (502 when it names none), and the event's message, so that callers classify it
// as they would the same error before the stream began.
func openAIStreamError(err error) error {
	const what = "OpenAI streaming error"
	var apiErr *openai.Error
	if errors.As(err, &apiErr) || !strings.HasPrefix(err.Error(), openAIStreamErrorPrefix) {
		return openAIError(what, err)
	}
	var ev struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	// The event's error is an object, or a plain string ({"error":"..."}), which
	// openai-go passes on unquoted.
	rest := strings.TrimPrefix(err.Error(), openAIStreamErrorPrefix)
	if json.Unmarshal([]byte(rest), &ev) != nil {
		ev.Message = rest
	}
	code := fmt.Sprint(ev.Code)
	if ev.Code == nil {
		code = ""
	}
	return NewAPIError(streamErrorStatus(ev.Type, code), ev.Message,
		fmt.Errorf("%s: error event in the stream (type %q, code %q)", what, ev.Type, code))
}

// streamErrorStatus is the HTTP status an error event's type or code stands for, in
// the OpenAI and Anthropic error vocabularies; a numeric code is taken as the status.
func streamErrorStatus(typ, code string) int {
	if n, err := strconv.Atoi(code); err == nil && n >= 400 && n <= 599 {
		return n
	}
	for _, v := range []string{code, typ} {
		switch v {
		case "rate_limit_exceeded", "rate_limit_error", "insufficient_quota", "tokens", "requests":
			return http.StatusTooManyRequests
		case "overloaded_error": // Anthropic's overload, which it answers with 529 before a stream
			return 529
		case "service_unavailable", "server_overloaded":
			return http.StatusServiceUnavailable
		case "billing_error":
			return http.StatusPaymentRequired
		case "server_error", "api_error", "internal_error":
			return http.StatusInternalServerError
		case "timeout", "timeout_error":
			return http.StatusGatewayTimeout
		case "invalid_request_error", "context_length_exceeded", "invalid_prompt":
			return http.StatusBadRequest
		case "authentication_error", "invalid_api_key":
			return http.StatusUnauthorized
		case "permission_error":
			return http.StatusForbidden
		case "not_found_error", "model_not_found":
			return http.StatusNotFound
		case "request_too_large":
			return http.StatusRequestEntityTooLarge
		}
	}
	return http.StatusBadGateway
}

// openAIError returns err as an *APIError with the HTTP status when the API answered
// with an error status, so that DefaultIsRetryableError and callers see the status.
// Message is the error message from the response body, if it has one.
func openAIError(what string, err error) error {
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return NewAPIError(apiErr.StatusCode, apiErr.Message, fmt.Errorf("%s: %w", what, err))
	}
	return fmt.Errorf("%s: %w", what, err)
}

// IsRetryableError determines if an error from the OpenAI API should be retried.
func (cs *openAIChatSession) IsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	return DefaultIsRetryableError(err)
}

// Initialize replaces the chat's history with a resumed conversation, after the
// system prompt that StartChat set. See openAIHistory.
func (cs *openAIChatSession) Initialize(messages []*api.Message) error {
	var system []openai.ChatCompletionMessageParamUnion
	for _, m := range cs.history {
		if m.OfSystem == nil {
			break
		}
		system = append(system, m)
	}
	restored := openAIHistory(messages)
	cs.history = append(system, restored...)
	cs.failedInput, cs.failedBefore = nil, nil // a resend after this is a new turn
	klog.V(1).Infof("OpenAI chat initialized: %d of %d messages restored", len(restored), len(messages))
	return nil
}

// Helper structs for ChatResponse interface

type openAIChatResponse struct {
	openaiCompletion *openai.ChatCompletion
}

var _ ChatResponse = (*openAIChatResponse)(nil)

func (r *openAIChatResponse) UsageMetadata() any {
	// Check if the main completion object and Usage exist
	if r.openaiCompletion != nil && r.openaiCompletion.Usage.TotalTokens > 0 { // Check a field within Usage
		return r.openaiCompletion.Usage
	}
	return nil
}

func (r *openAIChatResponse) Candidates() []Candidate {
	if r.openaiCompletion == nil {
		return nil
	}
	candidates := make([]Candidate, len(r.openaiCompletion.Choices))
	for i, choice := range r.openaiCompletion.Choices {
		candidates[i] = &openAICandidate{openaiChoice: &choice}
	}
	return candidates
}

type openAICandidate struct {
	openaiChoice *openai.ChatCompletionChoice
}

var _ Candidate = (*openAICandidate)(nil)

func (c *openAICandidate) Parts() []Part {
	// Check if the choice exists before accessing Message
	if c.openaiChoice == nil {
		return nil
	}

	// OpenAI message can have Content AND ToolCalls
	var parts []Part
	if c.openaiChoice.Message.Content != "" {
		parts = append(parts, &openAIPart{content: c.openaiChoice.Message.Content})
	}
	if len(c.openaiChoice.Message.ToolCalls) > 0 {
		parts = append(parts, &openAIPart{toolCalls: c.openaiChoice.Message.ToolCalls})
	}
	return parts
}

// String provides a simple string representation for logging/debugging.
func (c *openAICandidate) String() string {
	if c.openaiChoice == nil {
		return "<nil candidate>"
	}
	content := "<no content>"
	if c.openaiChoice.Message.Content != "" {
		content = c.openaiChoice.Message.Content
	}
	toolCalls := len(c.openaiChoice.Message.ToolCalls)
	finishReason := string(c.openaiChoice.FinishReason)
	return fmt.Sprintf("Candidate(FinishReason: %s, ToolCalls: %d, Content: %q)", finishReason, toolCalls, content)
}

type openAIPart struct {
	content   string
	toolCalls []openai.ChatCompletionMessageToolCall // Correct type
}

var _ Part = (*openAIPart)(nil)

func (p *openAIPart) AsText() (string, bool) {
	return p.content, p.content != ""
}

func (p *openAIPart) AsFunctionCalls() ([]FunctionCall, bool) {
	return convertToolCallsToFunctionCalls(p.toolCalls)
}

// Update openAIChatStreamResponse to include accumulated content
type openAIChatStreamResponse struct {
	streamChunk openai.ChatCompletionChunk
	accumulator openai.ChatCompletionAccumulator
	content     string
	toolCalls   []openai.ChatCompletionMessageToolCall
	usage       *openai.CompletionUsage // the reply's usage, on the last response only
}

// Update Candidates() to use accumulated content
func (r *openAIChatStreamResponse) Candidates() []Candidate {
	if len(r.streamChunk.Choices) == 0 {
		// The usage response: one candidate with no parts, for callers that read
		// Candidates()[0] of every response.
		return []Candidate{&openAIStreamCandidate{}}
	}

	candidates := make([]Candidate, len(r.streamChunk.Choices))
	for i, choice := range r.streamChunk.Choices {
		candidates[i] = &openAIStreamCandidate{
			streamChoice: choice,
			content:      r.content,
			toolCalls:    r.toolCalls,
		}
	}
	return candidates
}

// Update openAIStreamCandidate to handle delta content
type openAIStreamCandidate struct {
	streamChoice openai.ChatCompletionChunkChoice
	content      string // This will now be just the delta content
	toolCalls    []openai.ChatCompletionMessageToolCall
}

// Update Parts() to handle delta content
func (c *openAIStreamCandidate) Parts() []Part {
	var parts []Part

	// Only include the delta content
	if c.content != "" {
		parts = append(parts, &openAIStreamPart{
			content: c.content,
		})
	}

	// Include accumulated tool calls
	if len(c.toolCalls) > 0 {
		parts = append(parts, &openAIStreamPart{
			toolCalls: c.toolCalls,
		})
	}

	return parts
}

// UsageMetadata returns the reply's token usage on the stream's last response, and
// nil on the others.
func (r *openAIChatStreamResponse) UsageMetadata() any {
	if r.usage != nil {
		return *r.usage
	}
	return nil
}

// Add String implementation
func (c *openAIStreamCandidate) String() string {
	return fmt.Sprintf("StreamingCandidate(Content: %q, ToolCalls: %d)",
		c.content, len(c.toolCalls))
}

// Define openAIStreamPart
type openAIStreamPart struct {
	content   string
	toolCalls []openai.ChatCompletionMessageToolCall
}

// Ensure openAIStreamPart implements Part interface
var _ Part = (*openAIStreamPart)(nil)

func (p *openAIStreamPart) AsText() (string, bool) {
	return p.content, p.content != ""
}

func (p *openAIStreamPart) AsFunctionCalls() ([]FunctionCall, bool) {
	return convertToolCallsToFunctionCalls(p.toolCalls)
}

// convertSchemaForOpenAI converts and transforms a schema for OpenAI compatibility
// This function handles both gollm Schema objects and ensures the final JSON meets OpenAI requirements
func convertSchemaForOpenAI(schema *Schema) (*Schema, error) {
	if schema == nil {
		// Return a minimal valid object schema for OpenAI
		return &Schema{
			Type:       TypeObject,
			Properties: make(map[string]*Schema),
		}, nil
	}

	// Create a deep copy to avoid modifying the original
	validated := &Schema{
		Description: schema.Description,
		Required:    make([]string, len(schema.Required)),
	}
	copy(validated.Required, schema.Required)

	// Handle type validation and normalization based on OpenAI requirements
	switch schema.Type {
	case TypeObject:
		validated.Type = TypeObject
		// Objects MUST have properties for OpenAI (even if empty)
		validated.Properties = make(map[string]*Schema)
		if schema.Properties != nil {
			for key, prop := range schema.Properties {
				validatedProp, err := convertSchemaForOpenAI(prop)
				if err != nil {
					return nil, fmt.Errorf("validating property %q: %w", key, err)
				}
				validated.Properties[key] = validatedProp
			}
		}

	case TypeArray:
		validated.Type = TypeArray
		// Arrays MUST have items schema for OpenAI
		if schema.Items != nil {
			validatedItems, err := convertSchemaForOpenAI(schema.Items)
			if err != nil {
				return nil, fmt.Errorf("validating array items: %w", err)
			}
			validated.Items = validatedItems
		} else {
			// Default to string items if not specified
			validated.Items = &Schema{Type: TypeString}
		}

	case TypeString:
		validated.Type = TypeString

	case TypeNumber:
		validated.Type = TypeNumber

	case TypeInteger:
		// OpenAI prefers "number" for integers
		validated.Type = TypeNumber

	case TypeBoolean:
		validated.Type = TypeBoolean

	case "":
		// If no type specified, default to object with empty properties
		klog.Warningf("Schema has no type, defaulting to object")
		validated.Type = TypeObject
		validated.Properties = make(map[string]*Schema)

	default:
		// For unknown types, log a warning and default to object
		klog.Warningf("Unknown schema type '%s', defaulting to object", schema.Type)
		validated.Type = TypeObject
		validated.Properties = make(map[string]*Schema)
	}

	// Final validation: Ensure object types always have properties
	// This handles edge cases where malformed schemas might slip through
	if validated.Type == TypeObject && validated.Properties == nil {
		klog.Warningf("Object schema missing properties, initializing empty properties map")
		validated.Properties = make(map[string]*Schema)
	}

	return validated, nil
}

// convertFunctionParameters handles the conversion of gollm parameters to OpenAI format
func (cs *openAIChatSession) convertFunctionParameters(gollmDef *FunctionDefinition) (openai.FunctionParameters, error) {
	var params openai.FunctionParameters

	if gollmDef.Parameters == nil {
		return params, nil
	}

	// Convert the schema for OpenAI compatibility
	klog.V(2).Infof("Original schema for function %s: %+v", gollmDef.Name, gollmDef.Parameters)
	validatedSchema, err := convertSchemaForOpenAI(gollmDef.Parameters)
	if err != nil {
		return params, fmt.Errorf("schema conversion failed: %w", err)
	}
	klog.V(2).Infof("Converted schema for function %s: %+v", gollmDef.Name, validatedSchema)

	// Convert to raw schema bytes
	schemaBytes, err := cs.convertSchemaToBytes(validatedSchema, gollmDef.Name)
	if err != nil {
		return params, err
	}

	// Unmarshal into OpenAI parameters format
	if err := json.Unmarshal(schemaBytes, &params); err != nil {
		return params, fmt.Errorf("failed to unmarshal schema: %w", err)
	}

	return params, nil
}

// openAISchema wraps a gollm Schema with OpenAI-specific marshaling behavior
type openAISchema struct {
	*Schema
}

// MarshalJSON provides OpenAI-specific JSON marshaling that ensures object schemas have properties
func (s openAISchema) MarshalJSON() ([]byte, error) {
	// Create a map to build the JSON representation
	result := make(map[string]interface{})

	if s.Type != "" {
		result["type"] = s.Type
	}

	if s.Description != "" {
		result["description"] = s.Description
	}

	if len(s.Required) > 0 {
		result["required"] = s.Required
	}

	// For object types, always include properties (even if empty) to satisfy OpenAI
	if s.Type == TypeObject {
		if s.Properties != nil {
			result["properties"] = s.Properties
		} else {
			result["properties"] = make(map[string]*Schema)
		}
	} else if s.Properties != nil && len(s.Properties) > 0 {
		// For non-object types, only include properties if they exist and are non-empty
		result["properties"] = s.Properties
	}

	if s.Items != nil {
		result["items"] = s.Items
	}

	return json.Marshal(result)
}

// convertSchemaToBytes converts a validated schema to JSON bytes using OpenAI-specific marshaling
func (cs *openAIChatSession) convertSchemaToBytes(schema *Schema, functionName string) ([]byte, error) {
	// Wrap the schema with OpenAI-specific marshaling behavior
	openAIWrapper := openAISchema{Schema: schema}

	bytes, err := json.Marshal(openAIWrapper)
	if err != nil {
		return nil, fmt.Errorf("failed to convert schema: %w", err)
	}

	klog.Infof("OpenAI schema for function %s: %s", functionName, string(bytes))

	return bytes, nil
}

// newOpenAIClientFactory is the factory function for creating OpenAI clients.
func newOpenAIClientFactory(ctx context.Context, opts ClientOptions) (Client, error) {
	return NewOpenAIClient(ctx, opts)
}

// addContents settles the tool calls the history ends with, then appends contents.
// The API refuses an assistant message whose tool calls are not all answered by the
// tool messages right after it, so calls that contents does not answer (a resumed
// conversation that stopped at a call, or a caller that answers with text) are taken
// out of that message, and the message too if nothing is left. The history is
// replaced, not changed in place, so a caller holding the old slice can restore it.
func (cs *openAIChatSession) addContents(contents []any) error {
	// k is the last message that is not a tool result: the calls it makes are answered
	// by the tool messages after it and by the results in contents, or not at all.
	k := len(cs.history) - 1
	for k >= 0 && cs.history[k].OfTool != nil {
		k--
	}
	if k >= 0 && cs.history[k].OfAssistant != nil && len(cs.history[k].OfAssistant.ToolCalls) > 0 {
		answered := map[string]bool{}
		for _, m := range cs.history[k+1:] {
			answered[m.OfTool.ToolCallID] = true
		}
		for _, c := range contents {
			if r, ok := c.(FunctionCallResult); ok {
				answered[r.ID] = true
			}
		}
		last := *cs.history[k].OfAssistant
		var calls []openai.ChatCompletionMessageToolCallParam
		for _, c := range last.ToolCalls {
			if answered[c.ID] {
				calls = append(calls, c)
			} else {
				klog.V(2).Infof("OpenAI chat: dropping tool call %q (%s), which this turn does not answer", c.ID, c.Function.Name)
			}
		}
		if len(calls) < len(last.ToolCalls) {
			h := slices.Clone(cs.history[:k])
			last.ToolCalls = calls
			if len(calls) > 0 || last.Content.OfString.Valid() && last.Content.OfString.Value != "" || len(last.Content.OfArrayOfContentParts) > 0 {
				h = append(h, openai.ChatCompletionMessageParamUnion{OfAssistant: &last})
			}
			cs.history = append(h, cs.history[k+1:]...)
		}
	}
	// Tool results go first: a tool message must follow the assistant message whose
	// call it answers, so a user message cannot come between them.
	ordered := make([]any, 0, len(contents))
	for _, c := range contents {
		if _, ok := c.(FunctionCallResult); ok {
			ordered = append(ordered, c)
		}
	}
	for _, c := range contents {
		if _, ok := c.(FunctionCallResult); !ok {
			ordered = append(ordered, c)
		}
	}
	return cs.addContentsToHistory(ordered)
}

// addContentsToHistory processes and appends user messages to chat history
func (cs *openAIChatSession) addContentsToHistory(contents []any) error {
	for _, content := range contents {
		switch c := content.(type) {
		case string:
			klog.V(2).Infof("Adding user message to history: %s", c)
			cs.history = append(cs.history, openai.UserMessage(c))
		case FunctionCallResult:
			klog.V(2).Infof("Adding tool call result to history: Name=%s, ID=%s", c.Name, c.ID)
			// Marshal the result map into a JSON string for the message content
			resultJSON, err := json.Marshal(c.Result)
			if err != nil {
				klog.Errorf("Failed to marshal function call result: %v", err)
				return fmt.Errorf("failed to marshal function call result %q: %w", c.Name, err)
			}
			cs.history = append(cs.history, openai.ToolMessage(string(resultJSON), c.ID))
		default:
			klog.Warningf("Unhandled content type: %T", content)
			return fmt.Errorf("unhandled content type: %T", content)
		}
	}
	return nil
}

// convertToolCallsToFunctionCalls converts OpenAI tool calls to gollm function calls
func convertToolCallsToFunctionCalls(toolCalls []openai.ChatCompletionMessageToolCall) ([]FunctionCall, bool) {
	if len(toolCalls) == 0 {
		return nil, false
	}

	calls := make([]FunctionCall, 0, len(toolCalls))
	for _, tc := range toolCalls {
		// Skip non-function tool calls
		if tc.Function.Name == "" {
			klog.V(2).Infof("Skipping non-function tool call ID: %s", tc.ID)
			continue
		}

		// Parse function arguments with error handling
		var args map[string]any
		if tc.Function.Arguments != "" {
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				klog.V(2).Infof("Error unmarshalling function arguments for %s: %v", tc.Function.Name, err)
				args = make(map[string]any)
			}
		} else {
			args = make(map[string]any)
		}

		calls = append(calls, FunctionCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}
	return calls, len(calls) > 0
}

// getOpenAIModel returns the appropriate model based on configuration and explicitly provided model name
func getOpenAIModel(model string) string {
	// If explicit model is provided, use it
	if model != "" {
		klog.V(2).Infof("Using explicitly provided model: %s", model)
		return model
	}

	// Check configuration
	configModel := openAIModel
	if configModel != "" {
		klog.V(1).Infof("Using model from config: %s", configModel)
		return configModel
	}

	// Default model as fallback
	klog.V(2).Info("No model specified, defaulting to gpt-4.1")
	return "gpt-4.1"
}
