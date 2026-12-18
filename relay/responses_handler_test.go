package relay

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	appconstant "github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type responsesRetryCaptureAdaptor struct {
	channel.Adaptor
	bodies [][]byte
}

func (a *responsesRetryCaptureAdaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	body, err := io.ReadAll(requestBody)
	if err != nil {
		return nil, err
	}
	a.bodies = append(a.bodies, append([]byte(nil), body...))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	}, nil
}

func responsesMessageText(item any) string {
	m, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	switch content := m["content"].(type) {
	case string:
		return content
	case []any:
		for _, part := range content {
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := pm["text"].(string); ok {
				return text
			}
		}
	}
	return ""
}

func TestFlattenResponsesContentArraysForRetry_NoChange(t *testing.T) {
	raw := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":"你好"}]}`)
	out, changed := flattenResponsesContentArraysForRetry(raw)
	if changed {
		t.Fatalf("expected unchanged, got changed=true body=%s", string(out))
	}
	if string(out) != string(raw) {
		t.Fatalf("expected identical body when unchanged")
	}
}

func TestFlattenResponsesContentArraysForRetry_FlattensMessageTextParts(t *testing.T) {
	raw := []byte(`{"input":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"},{"type":"output_text","text":"World"}]}]}`)
	out, changed := flattenResponsesContentArraysForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	item := input[0].(map[string]any)
	content, ok := item["content"].(string)
	if !ok {
		t.Fatalf("expected flattened string content, got %#v", item["content"])
	}
	if content != "Hello\nWorld" {
		t.Fatalf("unexpected flattened content: %q", content)
	}
}

func TestFlattenResponsesContentArraysForRetry_StripsReasoningContentKeepsSummary(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"internal"}],"encrypted_content":null}]}`)
	out, changed := flattenResponsesContentArraysForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	item := input[0].(map[string]any)
	if _, exists := item["content"]; exists {
		t.Fatalf("expected reasoning.content removed, got %#v", item["content"])
	}
	summary, exists := item["summary"]
	if !exists {
		t.Fatal("expected reasoning.summary to exist")
	}
	summaryArr, ok := summary.([]any)
	if !ok || len(summaryArr) != 0 {
		t.Fatalf("expected empty summary array, got %#v", summary)
	}
}

func TestSummarizeResponsesReasoningItemsForRetry_ConvertsSummaryToAssistantMessage(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"first"},{"type":"summary_text","text":"second"}]}]}`)
	out, changed := summarizeResponsesReasoningItemsForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected one converted input item, got %d", len(input))
	}
	item := input[0].(map[string]any)
	if item["type"] != "message" {
		t.Fatalf("expected converted item type=message, got %#v", item["type"])
	}
	if item["role"] != "assistant" {
		t.Fatalf("expected converted role=assistant, got %#v", item["role"])
	}
	content, _ := item["content"].(string)
	if content != "[Context Summary]\nfirst\n\nsecond" {
		t.Fatalf("unexpected summarized content: %q", content)
	}
}

func TestStripResponsesReasoningItemsForRetry_RemovesReasoningItems(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"first"}]},{"type":"message","role":"user","content":"hello"}]}`)
	out, changed := stripResponsesReasoningItemsForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected one remaining input item, got %d", len(input))
	}
	item := input[0].(map[string]any)
	if item["type"] != "message" {
		t.Fatalf("expected remaining item type=message, got %#v", item["type"])
	}
}

func TestIsResponsesToolPairingError(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    bool
	}{
		{
			name:    "cooai no tool output found",
			message: "No tool output found for tool call call_02_9r7hnOiZfy9N67N7azD82137.",
			want:    true,
		},
		{
			name:    "no output found for function call",
			message: "No output found for function call call_abc123",
			want:    true,
		},
		{
			name:    "no function call found",
			message: "No function call found for function_call_output item with call_id fc_123",
			want:    true,
		},
		{
			name:    "missing tool output",
			message: "tool output missing for call call_abc123",
			want:    true,
		},
		{
			name:    "unrelated error",
			message: "The server had an error while processing your request.",
			want:    false,
		},
	}
	for _, tc := range cases {
		if got := isResponsesToolPairingError(tc.message); got != tc.want {
			t.Fatalf("%s: isResponsesToolPairingError(%q) = %v, want %v", tc.name, tc.message, got, tc.want)
		}
	}
}

func TestSanitizeResponsesToolPairingForRetry_FabricatesMissingOutput(t *testing.T) {
	raw := []byte(`{"input":[` +
		`{"type":"message","role":"user","content":"分析这张图"},` +
		`{"type":"function_call","call_id":"call_02_9r7hnOiZfy9N67N7azD82137","name":"analyze","arguments":"{}"},` +
		`{"type":"message","role":"user","content":"继续"}]}`)
	out, changed := sanitizeResponsesToolPairingForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 4 {
		t.Fatalf("expected 4 input items, got %d", len(input))
	}
	fabricated := input[2].(map[string]any)
	if fabricated["type"] != "function_call_output" {
		t.Fatalf("expected fabricated function_call_output at index 2, got %#v", fabricated)
	}
	if fabricated["call_id"] != "call_02_9r7hnOiZfy9N67N7azD82137" {
		t.Fatalf("unexpected fabricated call_id: %v", fabricated["call_id"])
	}
	if fabricated["output"] != responsesOmittedToolOutputPlaceholder {
		t.Fatalf("unexpected placeholder output: %v", fabricated["output"])
	}
}

func TestSanitizeResponsesToolPairingForRetry_DropsOrphanOutput(t *testing.T) {
	raw := []byte(`{"input":[` +
		`{"type":"function_call_output","call_id":"call_01","output":"orphan"},` +
		`{"type":"message","role":"user","content":"hello"}]}`)
	out, changed := sanitizeResponsesToolPairingForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected orphan output dropped, got %d items: %#v", len(input), input)
	}
	item := input[0].(map[string]any)
	if item["type"] != "message" {
		t.Fatalf("expected remaining message item, got %#v", item)
	}
}

func TestSanitizeResponsesToolPairingForRetry_KeepsParallelCalls(t *testing.T) {
	raw := []byte(`{"input":[` +
		`{"type":"message","role":"user","content":"hello"},` +
		`{"type":"function_call","call_id":"call_01","name":"a","arguments":"{}"},` +
		`{"type":"function_call","call_id":"call_02","name":"b","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_01","output":"out1"},` +
		`{"type":"function_call_output","call_id":"call_02","output":"out2"},` +
		`{"type":"message","role":"user","content":"继续"}]}`)
	out, changed := sanitizeResponsesToolPairingForRetry(raw)
	if changed {
		t.Fatalf("expected no change for well-paired parallel calls, body=%s", string(out))
	}
	if string(out) != string(raw) {
		t.Fatalf("expected identical body when unchanged")
	}
}

func TestSanitizeResponsesToolPairingForRetry_NoChangeWhenPaired(t *testing.T) {
	raw := []byte(`{"input":[` +
		`{"type":"message","role":"user","content":"hello"},` +
		`{"type":"function_call","call_id":"call_01","name":"a","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_01","output":"out1"}]}`)
	out, changed := sanitizeResponsesToolPairingForRetry(raw)
	if changed {
		t.Fatalf("expected no change for well-paired conversation, body=%s", string(out))
	}
	if string(out) != string(raw) {
		t.Fatalf("expected identical body when unchanged")
	}
}

func TestSanitizeResponsesToolPairingForRetry_KeepsOutputWithPreviousResponseID(t *testing.T) {
	// previous_response_id 续跑场景：input 中只有 function_call_output，
	// 其 function_call 位于上游服务端会话中，必须保留，不能当作孤儿输出删除
	raw := []byte(`{"previous_response_id":"resp_123","input":[` +
		`{"type":"function_call_output","call_id":"call_02_9r7hnOiZfy9N67N7azD82137","output":"real tool result"}]}`)
	out, changed := sanitizeResponsesToolPairingForRetry(raw)
	if changed {
		t.Fatalf("expected no change with previous_response_id, body=%s", string(out))
	}
	if string(out) != string(raw) {
		t.Fatalf("expected identical body when unchanged")
	}
}

func TestSanitizeResponsesToolPairingForRetry_StillFabricatesWithPreviousResponseID(t *testing.T) {
	// previous_response_id 场景下仍为当前 input 中缺失响应的 function_call 补占位
	raw := []byte(`{"previous_response_id":"resp_123","input":[` +
		`{"type":"function_call","call_id":"call_09","name":"a","arguments":"{}"},` +
		`{"type":"message","role":"user","content":"继续"}]}`)
	out, changed := sanitizeResponsesToolPairingForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("expected 3 input items, got %d", len(input))
	}
	fabricated := input[1].(map[string]any)
	if fabricated["type"] != "function_call_output" || fabricated["call_id"] != "call_09" {
		t.Fatalf("expected fabricated output for call_09, got %#v", fabricated)
	}
}

func TestIsResponsesEncryptedContentErrorMessage(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    bool
	}{
		{
			name:    "openai encrypted content unverifiable",
			message: "The encrypted content 7ea0...4c-0 could not be verified. Reason: Encrypted content could not be decrypted or parsed.",
			want:    true,
		},
		{
			name:    "decrypted only",
			message: "Encrypted content could not be decrypted.",
			want:    true,
		},
		{
			name:    "unrelated",
			message: "This model's maximum context length is 128000 tokens.",
			want:    false,
		},
	}
	for _, tc := range cases {
		if got := isResponsesEncryptedContentErrorMessage(tc.message); got != tc.want {
			t.Fatalf("%s: got=%v want=%v", tc.name, got, tc.want)
		}
	}
}

func TestSummarizeResponsesReasoningItemsForRetry_RemovesEncryptedContentByReplacement(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"abc","summary":[{"type":"summary_text","text":"safe summary"}]}]}`)
	out, changed := summarizeResponsesReasoningItemsForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected one converted item, got %d", len(input))
	}
	item := input[0].(map[string]any)
	if item["type"] != "message" || item["role"] != "assistant" {
		t.Fatalf("expected assistant summary message, got %#v", item)
	}
}

func TestStripResponsesReasoningItemsForRetry_RemovesEncryptedContentReasoning(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"abc","summary":[]},{"type":"message","role":"user","content":"hello"}]}`)
	out, changed := stripResponsesReasoningItemsForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected reasoning removed, got %d items", len(input))
	}
	if input[0].(map[string]any)["type"] != "message" {
		t.Fatalf("expected remaining message, got %#v", input[0])
	}
}

func TestSummarizeResponsesReasoningItemsForRetry_DropsEncryptedContentWithoutSummary(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"abc","summary":[]},{"type":"message","role":"user","content":"hello"}]}`)
	out, changed := summarizeResponsesReasoningItemsForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("expected encrypted reasoning dropped, got %d items", len(input))
	}
	if input[0].(map[string]any)["type"] != "message" {
		t.Fatalf("expected remaining message, got %#v", input[0])
	}
}

func TestFlattenResponsesContentArraysForRetry_RemovesEncryptedContent(t *testing.T) {
	raw := []byte(`{"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"abc"},{"type":"message","role":"user","content":"hello"}]}`)
	out, changed := flattenResponsesContentArraysForRetry(raw)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var req map[string]any
	if err := common.Unmarshal(out, &req); err != nil {
		t.Fatal(err)
	}
	input := req["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("expected two items, got %d", len(input))
	}
	item := input[0].(map[string]any)
	if _, exists := item["encrypted_content"]; exists {
		t.Fatalf("expected encrypted_content removed, got %#v", item["encrypted_content"])
	}
	if _, exists := item["summary"]; !exists {
		t.Fatal("expected reasoning.summary to exist after encrypted_content removal")
	}
}

func TestHasResponsesReasoningItems(t *testing.T) {
	withReasoning := []byte(`{"input":[{"type":"message","role":"user","content":"hi"},{"type":"reasoning","encrypted_content":"abc"}]}`)
	if !hasResponsesReasoningItems(withReasoning) {
		t.Fatal("expected reasoning items detected")
	}
	withoutReasoning := []byte(`{"input":[{"type":"message","role":"user","content":"hi"}]}`)
	if hasResponsesReasoningItems(withoutReasoning) {
		t.Fatal("expected no reasoning items")
	}
}

func TestStripResponsesPreviousResponseIDForRetry(t *testing.T) {
	withPrev := []byte(`{"model":"gpt-5.4","previous_response_id":"resp_123","input":[{"type":"message","role":"user","content":"hi"}]}`)
	newBody, changed := stripResponsesPreviousResponseIDForRetry(withPrev)
	if !changed {
		t.Fatal("expected previous_response_id stripped")
	}
	var reqMap map[string]any
	if err := common.Unmarshal(newBody, &reqMap); err != nil {
		t.Fatal(err)
	}
	if _, exists := reqMap["previous_response_id"]; exists {
		t.Fatal("expected previous_response_id removed")
	}
	if _, exists := reqMap["input"]; !exists {
		t.Fatal("expected input preserved")
	}

	withoutPrev := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":"hi"}]}`)
	if _, changed := stripResponsesPreviousResponseIDForRetry(withoutPrev); changed {
		t.Fatal("expected no change without previous_response_id")
	}

	emptyPrev := []byte(`{"model":"gpt-5.4","previous_response_id":"","input":[{"type":"message","role":"user","content":"hi"}]}`)
	if _, changed := stripResponsesPreviousResponseIDForRetry(emptyPrev); changed {
		t.Fatal("expected no change with empty previous_response_id")
	}
}

func TestParseResponsesContextOverflowTokens(t *testing.T) {
	tests := []struct {
		name      string
		msg       string
		wantMax   int
		wantAsked int
	}{
		{
			name:      "deepseek requested",
			msg:       "This model's maximum context length is 1048576 tokens. However, you requested 1099963 tokens (1099962 in the messages, 1 in the completion).",
			wantMax:   1048576,
			wantAsked: 1099963,
		},
		{
			name:      "openai resulted in",
			msg:       "This model's maximum context length is 128000 tokens. However, your messages resulted in 130000 tokens.",
			wantMax:   128000,
			wantAsked: 130000,
		},
		{
			name:      "kimi requested colon",
			msg:       "Invalid request: Your request exceeded model token limit: 262144 (requested: 1055340)",
			wantMax:   262144,
			wantAsked: 1055340,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			maxTokens, ok := parseResponsesContextOverflowMaxTokens(tc.msg)
			require.True(t, ok)
			assert.Equal(t, tc.wantMax, maxTokens)
			assert.Equal(t, tc.wantAsked, parseResponsesContextOverflowReportedTokens(tc.msg))
		})
	}
}

func TestTruncateResponsesInputForContextRetry_DropsOldestTurnAndKeepsLatestToolPair(t *testing.T) {
	const model = "deepseek-v4-flash-vision-exp"
	body, err := common.Marshal(map[string]any{
		"model":        model,
		"instructions": "Keep these system instructions",
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": "Developer rules"},
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": strings.Repeat("旧会话内容 ", 5000)},
			}},
			map[string]any{"type": "message", "role": "assistant", "content": []any{
				map[string]any{"type": "output_text", "text": "旧回复"},
			}},
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "继续处理最新任务"},
			}},
			map[string]any{"type": "function_call", "call_id": "call_latest", "name": "exec_command", "arguments": `{"cmd":"pwd"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_latest", "output": "最新工具结果"},
		},
	})
	require.NoError(t, err)

	out, before, after, changed := truncateResponsesInputForContextRetry(body, 2000, 6000, model)
	require.True(t, changed)
	assert.Less(t, after, before)

	var req map[string]any
	require.NoError(t, common.Unmarshal(out, &req))
	assert.Equal(t, "Keep these system instructions", req["instructions"])
	assert.NotContains(t, string(out), "旧会话内容")

	input := req["input"].([]any)
	require.GreaterOrEqual(t, len(input), 4)
	require.Equal(t, "developer", responsesItemRole(input[0]))
	require.Equal(t, "继续处理最新任务", responsesMessageText(input[1]))
	assert.Equal(t, "call_latest", responsesItemCallID(input[2]))
	assert.Equal(t, "call_latest", responsesItemCallID(input[3]))
}

func TestTruncateResponsesInputForContextRetry_ElidesOversizedLatestToolOutput(t *testing.T) {
	const model = "deepseek-v4-flash-vision-exp"
	output := strings.Repeat("huge-tool-output-", 10000)
	body, err := common.Marshal(map[string]any{
		"model": model,
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "分析这个输出"},
			}},
			map[string]any{"type": "function_call", "call_id": "call_huge", "name": "exec_command", "arguments": `{"cmd":"cat huge.log"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_huge", "output": output},
		},
	})
	require.NoError(t, err)

	out, before, after, changed := truncateResponsesInputForContextRetry(body, 2000, 200000, model)
	require.True(t, changed)
	assert.Less(t, after, before)

	var req map[string]any
	require.NoError(t, common.Unmarshal(out, &req))
	input := req["input"].([]any)
	require.Len(t, input, 3)
	assert.Equal(t, "call_huge", responsesItemCallID(input[1]))
	assert.Equal(t, "call_huge", responsesItemCallID(input[2]))
	outputItem, ok := input[2].(map[string]any)
	require.True(t, ok)
	truncated, ok := outputItem["output"].(string)
	require.True(t, ok)
	assert.Contains(t, truncated, responsesContextTextElisionMarker)
	assert.Less(t, len([]rune(truncated)), 1000)
}

func TestTruncateResponsesInputForContextRetry_KeepsOnlyLatestImage(t *testing.T) {
	const model = "deepseek-v4-flash-vision-exp"
	body, err := common.Marshal(map[string]any{
		"model": model,
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "比较这些图片"},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AAAA"},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64,BBBB"},
			}},
		},
	})
	require.NoError(t, err)

	out, before, after, changed := truncateResponsesInputForContextRetry(body, 4000, 12000, model)
	require.True(t, changed)
	assert.Less(t, after, before)

	var req map[string]any
	require.NoError(t, common.Unmarshal(out, &req))
	input := req["input"].([]any)
	content := input[0].(map[string]any)["content"].([]any)
	removedPart, ok := content[1].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "input_text", removedPart["type"])
	assert.Equal(t, responsesContextImageOmittedText, removedPart["text"])
	keptPart, ok := content[2].(map[string]any)
	require.True(t, ok)
	assert.True(t, responsesIsImagePart(keptPart))
}

func TestTryResponsesContextOverflowRecovery_RetriesTruncatedResponsesInput(t *testing.T) {
	const model = "deepseek-v4-flash-vision-exp"
	body, err := common.Marshal(map[string]any{
		"model": model,
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": "Developer rules"},
			map[string]any{"type": "message", "role": "user", "content": strings.Repeat("旧内容 ", 5000)},
			map[string]any{"type": "message", "role": "user", "content": "最新问题"},
		},
	})
	require.NoError(t, err)

	previousRecovery := appconstant.ContextOverflowAutoRecovery
	appconstant.ContextOverflowAutoRecovery = true
	t.Cleanup(func() { appconstant.ContextOverflowAutoRecovery = previousRecovery })

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", http.NoBody)
	info := &relaycommon.RelayInfo{
		OriginModelName: model,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: model,
		},
	}
	adaptor := &responsesRetryCaptureAdaptor{}
	apiErr := relaytypes.NewErrorWithStatusCode(
		errors.New("This model's maximum context length is 2000 tokens. However, you requested 6000 tokens."),
		relaytypes.ErrorCodeBadResponseStatusCode,
		http.StatusBadRequest,
	)

	resp, retryErr := tryResponsesContextOverflowRecovery(c, info, adaptor, body, apiErr)
	require.Nil(t, retryErr)
	require.NotNil(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, adaptor.bodies, 1)
	assert.NotEqual(t, string(body), string(adaptor.bodies[0]))
	assert.NotEmpty(t, recorder.Header().Get("X-Context-Truncated"))
}

func TestIsResponsesContextLengthExceededError(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{"zhipu code", `{"error":{"code":"context_length_exceeded","message":"Prompt exceeds max length"}}`, true},
		{"zhipu message only", "Prompt exceeds max length", true},
		{"openai style", "This model's maximum context length is 128000 tokens", false},
		{"image unsupported", "this model does not support images", false},
		{"unrelated", "upstream timeout", false},
		{"empty", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isResponsesContextLengthExceededError(tc.msg))
		})
	}
}

func TestIsTextOnlyResponsesModel(t *testing.T) {
	base := func(channelType int, upstream, origin string) *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			ChannelMeta:     &relaycommon.ChannelMeta{ChannelType: channelType, UpstreamModelName: upstream},
			OriginModelName: origin,
		}
	}
	tests := []struct {
		name string
		info *relaycommon.RelayInfo
		want bool
	}{
		{"zhipu-v4 glm-5.3", base(appconstant.ChannelTypeZhipu_v4, "glm-5.3", "glm-5.3"), true},
		{"zhipu-v4 glm-5.3 suffix", base(appconstant.ChannelTypeZhipu_v4, "glm-5.3-20260827", "glm-5.3"), true},
		{"zhipu-v4 upper case", base(appconstant.ChannelTypeZhipu_v4, "GLM-5.3", "glm-5.3"), true},
		{"zhipu-v4 upstream empty falls back to origin", base(appconstant.ChannelTypeZhipu_v4, "", "glm-5.3"), true},
		{"zhipu-v4 glm-5 (vision unknown)", base(appconstant.ChannelTypeZhipu_v4, "glm-5", "glm-5"), false},
		{"zhipu-v4 glm-4.5", base(appconstant.ChannelTypeZhipu_v4, "glm-4.5", "glm-4.5"), false},
		{"non-zhipu channel glm-5.3", base(appconstant.ChannelTypeOpenAI, "glm-5.3", "glm-5.3"), false},
		{"nil info", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isTextOnlyResponsesModel(tc.info))
		})
	}
}

func TestStripResponsesImagesForUnsupportedRetry_StripsInputImages(t *testing.T) {
	raw := []byte(`{"model":"glm-5.3","input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"分析这张图"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]},
		{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_image","image_url":"data:image/png;base64,BBBB"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"好的"}]}
	]}`)
	out, removed, changed := stripResponsesImagesForUnsupportedRetry(raw)
	require.True(t, changed)
	require.Equal(t, 2, removed)
	var reqMap map[string]any
	require.NoError(t, common.Unmarshal(out, &reqMap))
	input := reqMap["input"].([]any)
	require.Len(t, input, 3)

	msg := input[0].(map[string]any)
	content := msg["content"].([]any)
	require.Len(t, content, 2)
	part, ok := content[1].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "input_text", part["type"])
	require.Equal(t, responsesImageRemovedPlaceholder, part["text"])

	fco := input[1].(map[string]any)
	fcoOut := fco["output"].([]any)
	require.Len(t, fcoOut, 1)
	fcoPart, ok := fcoOut[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "input_text", fcoPart["type"])
	require.Equal(t, responsesImageRemovedPlaceholder, fcoPart["text"])

	// 纯文本请求不应有任何改动
	plain := []byte(`{"model":"glm-5.3","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	_, removed, changed = stripResponsesImagesForUnsupportedRetry(plain)
	require.False(t, changed)
	require.Equal(t, 0, removed)
}

func TestNormalizeResponsesToolSchemas_RewritesGeneratedSchema(t *testing.T) {
	params := `{
		"$defs": {"s": {"type": "string"}},
		"oneOf": [
			{"type": "object", "properties": {"mode": {"enum": ["view"], "type": "string"}}, "required": ["mode"], "additionalProperties": false},
			{"type": "object", "properties": {"mode": {"enum": ["create"], "type": "string"}}, "required": ["mode"], "additionalProperties": false}
		],
		"properties": {},
		"required": [],
		"type": "object"
	}`
	// Real Responses tool wire shape: "parameters" sits directly on the tool
	// object, not nested under "function" (that nesting belongs to Chat
	// Completions). The Codex app sends automation_update this way, and also
	// nested inside a "mcp__codex_app" namespace tool's "tools" array.
	raw := []byte(`[` +
		`{"type":"function","name":"automation_update","parameters":` + params + `},` +
		`{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}},` +
		`{"type":"namespace","name":"mcp__codex_app","tools":[` +
		`{"name":"automation_update","parameters":` + params + `}` +
		`]}` +
		`]`)
	out, n := normalizeResponsesToolSchemas(raw)
	require.Equal(t, 2, n, "the top-level and namespaced generated schemas are both rewritten")
	var tools []map[string]any
	require.NoError(t, common.Unmarshal(out, &tools))
	require.Len(t, tools, 3)
	norm, _ := tools[0]["parameters"].(map[string]any)
	require.NotNil(t, norm)
	require.NotContains(t, norm, "$defs")
	require.NotContains(t, norm, "oneOf")
	require.Equal(t, "object", norm["type"])
	require.Equal(t, "create", norm["properties"].(map[string]any)["mode"].(map[string]any)["enum"].([]any)[1])
	plain, _ := tools[1]["parameters"].(map[string]any)
	require.Equal(t, map[string]any{"type": "string"}, plain["properties"].(map[string]any)["cmd"])
	namespaceTools, _ := tools[2]["tools"].([]any)
	require.Len(t, namespaceTools, 1)
	namespaceMember, _ := namespaceTools[0].(map[string]any)
	namespaceNorm, _ := namespaceMember["parameters"].(map[string]any)
	require.NotNil(t, namespaceNorm)
	require.NotContains(t, namespaceNorm, "$defs")
	require.NotContains(t, namespaceNorm, "oneOf")
}

func TestNormalizeResponsesToolSchemas_PlainSchemasUntouched(t *testing.T) {
	raw := []byte(`[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}]`)
	out, n := normalizeResponsesToolSchemas(raw)
	require.Equal(t, 0, n)
	require.Equal(t, string(raw), string(out), "original bytes must be returned when nothing changed")
}
