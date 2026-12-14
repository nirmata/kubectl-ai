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
	"testing"

	"github.com/GoogleCloudPlatform/kubectl-ai/pkg/api"
)

// A resumed conversation must keep its tool_use / tool_result pairs. Without them the model
// never sees what its tools returned and calls the same tool again on every request.
func TestAnthropicInitializeKeepsToolCallsAndResults(t *testing.T) {
	history := []*api.Message{
		{ID: "msg-1", Source: api.MessageSourceUser, Type: api.MessageTypeText, Payload: "read the skill"},
		{ID: "msg-2", Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest, Payload: map[string]any{
			"id": "toolu_1", "name": "read_file", "arguments": map[string]any{"path": "/skills/SKILL.md"},
		}},
		{ID: "msg-3", Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse, Payload: map[string]any{
			"id": "toolu_1", "result": map[string]any{"content": "# compliance-scan"}, "status": "success",
		}},
		{ID: "msg-4", Source: api.MessageSourceModel, Type: api.MessageTypeToolCallRequest,
			Payload: `{"id":"toolu_2","name":"list_directory","arguments":{"path":"/skills"}}`},
		{ID: "msg-5", Source: api.MessageSourceUser, Type: api.MessageTypeToolCallResponse,
			Payload: `{"tool_call_id":"toolu_2","result":"SKILL.md"}`},
	}

	c := &anthropicChat{}
	if err := c.Initialize(history); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if len(c.messages) != 5 {
		t.Fatalf("got %d messages, want 5 (tool calls and results were dropped): %+v", len(c.messages), c.messages)
	}

	use := c.messages[1].Content[0]
	if use.Type != "tool_use" || use.ID != "toolu_1" || use.Name != "read_file" {
		t.Fatalf("message 2 = %+v, want tool_use toolu_1 read_file", use)
	}
	if path, _ := use.Input["path"].(string); path != "/skills/SKILL.md" {
		t.Fatalf("tool_use input = %#v", use.Input)
	}
	res := c.messages[2].Content[0]
	if res.Type != "tool_result" || res.ToolUseID != "toolu_1" {
		t.Fatalf("message 3 = %+v, want tool_result for toolu_1", res)
	}
	if c.messages[3].Content[0].ID != "toolu_2" || c.messages[4].Content[0].ToolUseID != "toolu_2" {
		t.Fatalf("JSON string payloads not decoded: %+v / %+v", c.messages[3].Content[0], c.messages[4].Content[0])
	}
}
