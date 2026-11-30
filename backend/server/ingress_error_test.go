package server

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
)

// 每种错误类别经四个预置入口回给客户端时，状态码与该协议原生的错误信封保持一致。
func TestGatewayErrorClassesReachEveryClientProtocol(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	const openAIError = `{"error":{"code":%s,"message":"boom","param":%s,"type":%q}}`
	openAI := map[builtin.ErrorClass]string{
		builtin.ErrorClassInvalidRequest: fmt.Sprintf(openAIError, "null", "null", "invalid_request_error"),
		builtin.ErrorClassAuthentication: `{"error":{"code":"invalid_api_key","message":"boom","param":null,"type":"invalid_request_error"}}`,
		builtin.ErrorClassPermission:     fmt.Sprintf(openAIError, "null", "null", "invalid_request_error"),
		builtin.ErrorClassModelNotFound:  `{"error":{"code":"model_not_found","message":"boom","param":"model","type":"invalid_request_error"}}`,
		builtin.ErrorClassRateLimit:      fmt.Sprintf(openAIError, "null", "null", "rate_limit_error"),
		builtin.ErrorClassOverloaded:     `{"error":{"code":"server_is_overloaded","message":"boom","param":null,"type":"service_unavailable_error"}}`,
		builtin.ErrorClassUpstream:       fmt.Sprintf(openAIError, "null", "null", "api_error"),
		builtin.ErrorClassServer:         `{"error":{"code":"server_error","message":"boom","param":null,"type":"api_error"}}`,
	}
	anthropic := map[builtin.ErrorClass]string{
		builtin.ErrorClassInvalidRequest: "invalid_request_error", builtin.ErrorClassAuthentication: "authentication_error",
		builtin.ErrorClassPermission: "permission_error", builtin.ErrorClassModelNotFound: "not_found_error",
		builtin.ErrorClassRateLimit: "rate_limit_error", builtin.ErrorClassOverloaded: "overloaded_error",
		builtin.ErrorClassUpstream: "api_error", builtin.ErrorClassServer: "api_error",
	}
	gemini := map[builtin.ErrorClass]string{
		builtin.ErrorClassInvalidRequest: "INVALID_ARGUMENT", builtin.ErrorClassAuthentication: "UNAUTHENTICATED",
		builtin.ErrorClassPermission: "PERMISSION_DENIED", builtin.ErrorClassModelNotFound: "NOT_FOUND",
		builtin.ErrorClassRateLimit: "RESOURCE_EXHAUSTED", builtin.ErrorClassOverloaded: "UNAVAILABLE",
		builtin.ErrorClassUpstream: "UNAVAILABLE", builtin.ErrorClassServer: "INTERNAL",
	}
	statuses := map[builtin.ErrorClass]int{
		builtin.ErrorClassInvalidRequest: http.StatusBadRequest, builtin.ErrorClassAuthentication: http.StatusUnauthorized,
		builtin.ErrorClassPermission: http.StatusForbidden, builtin.ErrorClassModelNotFound: http.StatusNotFound,
		builtin.ErrorClassRateLimit: http.StatusTooManyRequests, builtin.ErrorClassOverloaded: http.StatusServiceUnavailable,
		builtin.ErrorClassUpstream: http.StatusBadGateway, builtin.ErrorClassServer: http.StatusInternalServerError,
	}
	ingresses := []struct {
		id, path string
		want     func(builtin.ErrorClass) string
	}{
		{protocol.PresetChatCompletionsID, "/v1/chat/completions", func(class builtin.ErrorClass) string { return openAI[class] }},
		{protocol.PresetResponsesID, "/v1/responses", func(class builtin.ErrorClass) string { return openAI[class] }},
		{protocol.PresetAnthropicID, "/v1/messages", func(class builtin.ErrorClass) string {
			return fmt.Sprintf(`{"error":{"message":"boom","type":%q},"type":"error"}`, anthropic[class])
		}},
		{protocol.PresetGeminiID, "/v1beta/models/smoke:generateContent", func(class builtin.ErrorClass) string {
			return fmt.Sprintf(`{"error":{"code":%d,"message":"boom","status":%q}}`, statuses[class], gemini[class])
		}},
	}
	for _, ingress := range ingresses {
		for class := range statuses {
			c, _ := adminProtocolContext(http.MethodPost, "/gateway/"+ingress.id+ingress.path, "{}")
			addTestParam(c, "protocolId", ingress.id)
			err := s.writeIngressError(t.Context(), c, &builtin.GatewayError{Class: class, Message: "boom"})
			if status, body := c.Response.StatusCode(), string(c.Response.Body()); err != nil || status != statuses[class] || body != ingress.want(class) {
				t.Fatalf("%s %s: %d %s (err %v), want %d %s", ingress.id, class, status, body, err, statuses[class], ingress.want(class))
			}
		}
	}
}
