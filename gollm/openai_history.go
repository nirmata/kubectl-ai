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
	"encoding/json"
	"fmt"

	openai "github.com/openai/openai-go"
	"k8s.io/klog/v2"

	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/api"
)

// openAITurn is one message of a resumed conversation before it becomes a chat
// completions message.
type openAITurn struct {
	role   string // "user", "assistant" or "tool"
	text   string
	calls  []openai.ChatCompletionMessageToolCallParam // assistant
	callID string                                      // tool
}

// openAIHistory turns a resumed conversation into chat completions messages: user
// and model text, the model's tool calls and the tool results.
//
// The chat completions API refuses an assistant message whose tool calls are not
// all answered by the tool messages right after it, and a tool message that answers
// no such call. So the model's text and tool calls of one turn become one assistant
// message, a call with no result is dropped (and an assistant message left with
// nothing), and a result with no call is dropped. The calls of the conversation's
// last assistant turn are kept: their results may be the next Send's input, and Send
// drops the ones its input does not answer. Messages of other types, or that cannot
// be read, are skipped.
func openAIHistory(messages []*api.Message) []openai.ChatCompletionMessageParamUnion {
	var turns []openAITurn
	// assistant is the index in turns of the assistant message still taking text or
	// calls, or -1.
	assistant := -1
	for i, msg := range messages {
		if msg == nil {
			continue
		}
		model := msg.Source == api.MessageSourceModel || msg.Source == api.MessageSourceAgent
		switch {
		case msg.Type == api.MessageTypeText && msg.Source == api.MessageSourceUser:
			text, ok := msg.Payload.(string)
			if !ok || text == "" {
				klog.V(2).Infof("openAIHistory: skipping message %d: no user text", i+1)
				continue
			}
			turns = append(turns, openAITurn{role: "user", text: text})
			assistant = -1

		case msg.Type == api.MessageTypeText && model:
			text, ok := msg.Payload.(string)
			if !ok || text == "" {
				klog.V(2).Infof("openAIHistory: skipping message %d: no model text", i+1)
				continue
			}
			if assistant >= 0 { // text and calls of one turn are one message, in any order
				if turns[assistant].text != "" {
					turns[assistant].text += "\n"
				}
				turns[assistant].text += text
				continue
			}
			turns = append(turns, openAITurn{role: "assistant", text: text})
			assistant = len(turns) - 1

		case msg.Type == api.MessageTypeToolCallRequest:
			calls, err := openAIToolCallsFromPayload(msg.Payload)
			if err != nil || len(calls) == 0 {
				klog.V(2).Infof("openAIHistory: skipping message %d: tool call unreadable: %v", i+1, err)
				continue
			}
			if assistant < 0 {
				turns = append(turns, openAITurn{role: "assistant"})
				assistant = len(turns) - 1
			}
			turns[assistant].calls = append(turns[assistant].calls, calls...)

		case msg.Type == api.MessageTypeToolCallResponse:
			id, content, err := openAIToolResultFromPayload(msg.Payload)
			if err != nil {
				klog.V(2).Infof("openAIHistory: skipping message %d: tool result unreadable: %v", i+1, err)
				continue
			}
			turns = append(turns, openAITurn{role: "tool", callID: id, text: content})
			assistant = -1

		default:
			klog.V(2).Infof("openAIHistory: skipping message %d: type %s from %s", i+1, msg.Type, msg.Source)
		}
	}
	return openAIMessagesFromTurns(turns)
}

// openAIMessagesFromTurns pairs each assistant message's tool calls with the tool
// messages right after it, drops what has no pair, and returns the messages.
func openAIMessagesFromTurns(turns []openAITurn) []openai.ChatCompletionMessageParamUnion {
	var out []openai.ChatCompletionMessageParamUnion
	for i := 0; i < len(turns); i++ {
		t := turns[i]
		switch t.role {
		case "user":
			out = append(out, openai.UserMessage(t.text))
		case "tool":
			klog.V(2).Infof("openAIHistory: dropping a tool result with no tool call (id %q)", t.callID)
		case "assistant":
			// The tool messages right after this one, the first for each call id.
			j := i + 1
			results := map[string]string{}
			var order []string
			for ; j < len(turns) && turns[j].role == "tool"; j++ {
				if _, seen := results[turns[j].callID]; !seen {
					results[turns[j].callID] = turns[j].text
					order = append(order, turns[j].callID)
				}
			}
			// The last assistant turn may stop at a call whose result is still to come
			// (resumed for an approval): its calls are kept, and the next Send drops
			// those it does not answer.
			pending := j == len(turns)
			var calls []openai.ChatCompletionMessageToolCallParam
			for _, c := range t.calls {
				if _, ok := results[c.ID]; ok || pending {
					calls = append(calls, c)
				} else {
					klog.V(2).Infof("openAIHistory: dropping tool call %q (%s) with no result", c.ID, c.Function.Name)
				}
			}
			if t.text != "" || len(calls) > 0 {
				msg := openai.ChatCompletionAssistantMessageParam{ToolCalls: calls}
				if t.text != "" {
					msg.Content.OfString = openai.String(t.text)
				}
				out = append(out, openai.ChatCompletionMessageParamUnion{OfAssistant: &msg})
			}
			answered := map[string]bool{}
			for _, c := range calls {
				answered[c.ID] = true
			}
			for _, id := range order {
				if answered[id] {
					out = append(out, openai.ToolMessage(results[id], id))
				} else {
					klog.V(2).Infof("openAIHistory: dropping a tool result with no tool call (id %q)", id)
				}
			}
			i = j - 1
		}
	}
	return out
}

// openAIToolCallsFromPayload reads the tool calls of a stored tool call request:
// {"id", "name", "arguments"}, {"tool_call": {...}} or {"tool_calls": [{...}]}.
func openAIToolCallsFromPayload(payload any) ([]openai.ChatCompletionMessageToolCallParam, error) {
	m, err := payloadAsMap(payload)
	if err != nil {
		return nil, err
	}
	var raw []map[string]any
	switch {
	case m["tool_call"] != nil:
		tc, ok := m["tool_call"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("tool_call is %T", m["tool_call"])
		}
		raw = append(raw, tc)
	case m["tool_calls"] != nil:
		list, ok := m["tool_calls"].([]any)
		if !ok {
			return nil, fmt.Errorf("tool_calls is %T", m["tool_calls"])
		}
		for _, item := range list {
			if tc, ok := item.(map[string]any); ok {
				raw = append(raw, tc)
			}
		}
	default:
		raw = append(raw, m)
	}

	var calls []openai.ChatCompletionMessageToolCallParam
	for _, tc := range raw {
		call, err := openAIToolCall(tc)
		if err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, nil
}

// openAIToolCall reads {"id", "name", "arguments"}; the name and arguments may also
// sit under "function", as the chat completions API sends them.
func openAIToolCall(tc map[string]any) (openai.ChatCompletionMessageToolCallParam, error) {
	id, _ := tc["id"].(string)
	name, _ := tc["name"].(string)
	args, hasArgs := tc["arguments"]
	if fn, ok := tc["function"].(map[string]any); ok {
		if name == "" {
			name, _ = fn["name"].(string)
		}
		if !hasArgs {
			args, hasArgs = fn["arguments"]
		}
	}
	if id == "" || name == "" {
		return openai.ChatCompletionMessageToolCallParam{}, fmt.Errorf("tool call without id or name")
	}
	arguments := "{}"
	switch a := args.(type) {
	case string:
		if a != "" {
			arguments = a
		}
	case nil:
	default:
		if hasArgs {
			b, err := json.Marshal(a)
			if err != nil {
				return openai.ChatCompletionMessageToolCallParam{}, fmt.Errorf("tool call %q arguments: %w", id, err)
			}
			arguments = string(b)
		}
	}
	return openai.ChatCompletionMessageToolCallParam{
		ID: id,
		Function: openai.ChatCompletionMessageToolCallFunctionParam{
			Name:      name,
			Arguments: arguments,
		},
	}, nil
}

// openAIToolResultFromPayload reads the call id ("id" or "tool_call_id") and the
// content ("result" or "output", as JSON unless it is a string) of a stored tool
// result.
func openAIToolResultFromPayload(payload any) (id, content string, err error) {
	m, err := payloadAsMap(payload)
	if err != nil {
		return "", "", err
	}
	id, _ = m["id"].(string)
	if id == "" {
		id, _ = m["tool_call_id"].(string)
	}
	if id == "" {
		return "", "", fmt.Errorf("tool result without id")
	}
	result, ok := m["result"]
	if !ok {
		result = m["output"]
	}
	switch r := result.(type) {
	case nil:
		return id, "", nil
	case string:
		return id, r, nil
	default:
		b, err := json.Marshal(r)
		if err != nil {
			return "", "", fmt.Errorf("tool result %q: %w", id, err)
		}
		return id, string(b), nil
	}
}
