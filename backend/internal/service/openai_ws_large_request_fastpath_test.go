//go:build unit

package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSHTTPBridgeRawFieldFastPath(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"hello"}],"tools":[{"type":"function","name":"shell"}]}`)
	tools, ok := openAIWSHTTPBridgeRawField(body, "tools")
	require.True(t, ok)
	require.JSONEq(t, `[{"type":"function","name":"shell"}]`, string(tools))

	_, ok = openAIWSHTTPBridgeRawField(body, "missing")
	require.False(t, ok)
}

func TestOpenAIWSRawItemsHasPrefixRejectsDifferentJSONKinds(t *testing.T) {
	require.False(t, openAIWSRawItemsHasPrefix(
		[]json.RawMessage{json.RawMessage(`{"content":"hello"}`)},
		[]json.RawMessage{json.RawMessage(`"hello"`)},
	))
	require.True(t, openAIWSRawItemsHasPrefix(
		[]json.RawMessage{json.RawMessage(` { "b": 2, "a": 1 } `)},
		[]json.RawMessage{json.RawMessage(`{"a":1,"b":2}`)},
	))
}
