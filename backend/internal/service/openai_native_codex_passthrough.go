package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
)

// nativeCodexDroppedRequestHeaders are the inbound headers that a native Codex
// passthrough request does not carry upstream: transport, hop-by-hop and proxy
// forwarding headers, which belong to the client-to-gateway connection, and the
// client's credentials, which the account's replace. Every other header reaches the
// upstream as sent.
var nativeCodexDroppedRequestHeaders = map[string]bool{
	"host":                true,
	"content-length":      true,
	"content-encoding":    true,
	"accept-encoding":     true,
	"connection":          true,
	"keep-alive":          true,
	"proxy-connection":    true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"via":                 true,
	"forwarded":           true,
	"x-forwarded-for":     true,
	"x-forwarded-host":    true,
	"x-forwarded-proto":   true,
	"x-real-ip":           true,
	"authorization":       true,
	"proxy-authorization": true,
	"x-api-key":           true,
	"x-goog-api-key":      true,
	"cookie":              true,
}

// isNativeCodexClient reports whether the inbound request comes from an official
// Codex client, by User-Agent or originator. Such a request already speaks the
// upstream protocol, so passthrough forwards it as sent: its body and headers get
// no compatibility, identity or session rewriting. The upstream credentials, the
// ChatGPT account header and the routing hint that Codex itself sends when signed
// in with ChatGPT are still added.
func isNativeCodexClient(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	return openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
}
