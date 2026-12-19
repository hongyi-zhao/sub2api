package service

import (
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIRequestArrayRewritesLargePayloadAllocation(t *testing.T) {
	const itemCount = 3000
	padding := strings.Repeat("p", 1<<20)

	t.Run("normalizeGPT6ResponsesSampling_many_includes", func(t *testing.T) {
		var b bytes.Buffer
		_, _ = b.WriteString(`{"model":"gpt-6-sol","include":["reasoning.encrypted_content"`)
		for i := 0; i < itemCount; i++ {
			_, _ = b.WriteString(`,"message.output_text.logprobs"`)
		}
		_, _ = b.WriteString(`],"input":"`)
		_, _ = b.WriteString(padding)
		_, _ = b.WriteString(`"}`)
		body := b.Bytes()

		var out []byte
		var changed bool
		var err error
		allocated := measureTotalAllocBytes(func() {
			out, changed, err = normalizeGPT6ResponsesSampling(body, "gpt-6-sol")
		})
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, `["reasoning.encrypted_content"]`, gjson.GetBytes(out, "include").Raw)
		require.Less(t, allocated, uint64(16*len(body)))
	})

	t.Run("removeOpenAIResponsesRejectedStatusAtIndex_many_items", func(t *testing.T) {
		var b bytes.Buffer
		_, _ = b.WriteString(`{"input":[`)
		for i := 0; i < itemCount; i++ {
			if i > 0 {
				_ = b.WriteByte(',')
			}
			_, _ = b.WriteString(`{"type":"function_call","status":"completed","name":"fn"}`)
		}
		_, _ = b.WriteString(`],"padding":"`)
		_, _ = b.WriteString(padding)
		_, _ = b.WriteString(`"}`)
		body := b.Bytes()

		var out []byte
		var ok bool
		var err error
		allocated := measureTotalAllocBytes(func() {
			out, _, ok, err = removeOpenAIResponsesRejectedStatusAtIndex(body, 0)
		})
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, gjson.ValidBytes(out))
		require.Zero(t, bytes.Count(out, []byte(`"status"`)))
		require.Less(t, allocated, uint64(16*len(body)))
	})

	t.Run("stripEmptyChatToolCallIdentity_many_tool_calls", func(t *testing.T) {
		var b bytes.Buffer
		_, _ = b.WriteString(`{"choices":[{"index":0,"delta":{"tool_calls":[`)
		for i := 0; i < itemCount; i++ {
			if i > 0 {
				_ = b.WriteByte(',')
			}
			_, _ = fmt.Fprintf(&b, `{"index":%d,"id":"","function":{"name":"","arguments":"x"}}`, i)
		}
		_, _ = b.WriteString(`]}}],"padding":"`)
		_, _ = b.WriteString(padding)
		_, _ = b.WriteString(`"}`)
		payload := b.Bytes()

		var out []byte
		var changed bool
		allocated := measureTotalAllocBytes(func() {
			out, changed = stripEmptyChatToolCallIdentity(payload)
		})
		require.True(t, changed)
		require.True(t, gjson.ValidBytes(out))
		require.False(t, gjson.GetBytes(out, "choices.0.delta.tool_calls.0.id").Exists())
		require.False(t, gjson.GetBytes(out, "choices.0.delta.tool_calls.0.function.name").Exists())
		require.Equal(t, "x", gjson.GetBytes(out, "choices.0.delta.tool_calls.0.function.arguments").String())
		require.Less(t, allocated, uint64(16*len(payload)))
	})

	t.Run("normalizeCompletedImageGenerationStatus_many_outputs", func(t *testing.T) {
		var b bytes.Buffer
		_, _ = b.WriteString(`{"type":"response.completed","response":{"output":[`)
		for i := 0; i < itemCount; i++ {
			if i > 0 {
				_ = b.WriteByte(',')
			}
			_, _ = fmt.Fprintf(&b, `{"type":"image_generation_call","id":"img_%d","status":"generating","result":"b64"}`, i)
		}
		_, _ = b.WriteString(`],"padding":"`)
		_, _ = b.WriteString(padding)
		_, _ = b.WriteString(`"}}`)
		data := b.Bytes()

		var out []byte
		var changed bool
		allocated := measureTotalAllocBytes(func() {
			out, changed = normalizeCompletedImageGenerationStatus(data)
		})
		require.True(t, changed)
		require.True(t, gjson.ValidBytes(out))
		require.Equal(t, "completed", gjson.GetBytes(out, "response.output.0.status").String())
		require.Less(t, allocated, uint64(16*len(data)))
	})
}
func measureTotalAllocBytes(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if after.TotalAlloc < before.TotalAlloc {
		return 0
	}
	return after.TotalAlloc - before.TotalAlloc
}
