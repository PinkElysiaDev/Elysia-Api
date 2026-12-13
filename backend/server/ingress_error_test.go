package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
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

func TestCrossProtocolUpstreamErrorConversionMatrix(t *testing.T) {
	t.Parallel()
	type upstreamFixture struct {
		id         string
		httpStatus int
		body       string
		wantSubstr string
	}
	upstreams := []upstreamFixture{
		{
			id:         protocol.PresetAnthropicID,
			httpStatus: http.StatusTooManyRequests,
			body:       `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limit exceeded"},"request_id":"req_anthropic_429"}`,
			wantSubstr: "Rate limit exceeded",
		},
		{
			id:         protocol.PresetGeminiID,
			httpStatus: http.StatusBadRequest,
			body:       `{"error":{"code":400,"message":"User location is not supported","status":"FAILED_PRECONDITION","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`,
			wantSubstr: "User location is not supported",
		},
		{
			id:         protocol.PresetChatCompletionsID,
			httpStatus: http.StatusTooManyRequests,
			body:       `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`,
			wantSubstr: "You exceeded your current quota",
		},
		{
			id:         protocol.PresetResponsesID,
			httpStatus: http.StatusBadGateway,
			body:       `{"error":{"message":"Upstream relay boom","type":"new_api_error","param":"model","code":"relay_502"}}`,
			wantSubstr: "Upstream relay boom",
		},
	}

	type ingressFixture struct {
		id          string
		path        string
		requestBody string
	}
	ingresses := []ingressFixture{
		{
			id:          protocol.PresetChatCompletionsID,
			path:        "/gateway/" + protocol.PresetChatCompletionsID + "/v1/chat/completions",
			requestBody: `{"model":"group","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			id:          protocol.PresetResponsesID,
			path:        "/gateway/" + protocol.PresetResponsesID + "/v1/responses",
			requestBody: `{"model":"group","input":"hi"}`,
		},
		{
			id:          protocol.PresetAnthropicID,
			path:        "/gateway/" + protocol.PresetAnthropicID + "/v1/messages",
			requestBody: `{"model":"group","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			id:          protocol.PresetGeminiID,
			path:        "/gateway/" + protocol.PresetGeminiID + "/v1beta/models/group:generateContent",
			requestBody: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
	}

	assertIngressErrorEnvelope := func(t *testing.T, ingressID string, wantStatus int, wantMsg string, rawBody string) {
		t.Helper()
		for _, forbidden := range []string{"error conversion failed", "unsupported_capability", "wire:"} {
			if strings.Contains(rawBody, forbidden) {
				t.Fatalf("error body leaked internal detail %q: %s", forbidden, rawBody)
			}
		}
		var doc map[string]any
		if err := sonic.ConfigStd.Unmarshal([]byte(rawBody), &doc); err != nil {
			t.Fatalf("invalid JSON error body %q: %v", rawBody, err)
		}
		errObj, ok := doc["error"].(map[string]any)
		if !ok {
			t.Fatalf("missing error object: %s", rawBody)
		}
		msg, _ := errObj["message"].(string)
		if !strings.Contains(msg, wantMsg) {
			t.Fatalf("error.message=%q does not contain %q (raw=%s)", msg, wantMsg, rawBody)
		}
		switch ingressID {
		case protocol.PresetAnthropicID:
			if doc["type"] != "error" {
				t.Fatalf("expected Anthropic type=error, got %v (%s)", doc["type"], rawBody)
			}
			if _, hasModel := doc["model"]; hasModel {
				t.Fatalf("Anthropic error response must not inject model field: %s", rawBody)
			}
			if errType, _ := errObj["type"].(string); errType == "" {
				t.Fatalf("expected Anthropic error.type: %s", rawBody)
			}
		case protocol.PresetGeminiID:
			if statusText, _ := errObj["status"].(string); statusText == "" {
				t.Fatalf("expected Gemini error.status: %s", rawBody)
			}
			if codeNum, ok := errObj["code"].(float64); !ok || int(codeNum) != wantStatus {
				t.Fatalf("expected Gemini error.code=%d, got %v (%s)", wantStatus, errObj["code"], rawBody)
			}
		default:
			if errType, _ := errObj["type"].(string); errType == "" {
				t.Fatalf("expected OpenAI error.type: %s", rawBody)
			}
		}
	}

	for _, up := range upstreams {
		for _, in := range ingresses {
			name := fmt.Sprintf("%s_from_%s", in.id, up.id)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(up.httpStatus)
					_, _ = io.WriteString(w, up.body)
				}))
				defer provider.Close()

				s, _ := newProtocolAdminTestServer(t)
				activateDiscoveryPresets(t, s)
				service, err := s.protocolService()
				if err != nil {
					t.Fatal(err)
				}
				compiled, ok := service.Pin(up.id)
				if !ok {
					t.Fatalf("missing preset %s", up.id)
				}
				setupGatewayModel(t, s, compiled, provider.URL)

				req := httptest.NewRequest(http.MethodPost, in.path, strings.NewReader(in.requestBody))
				req.Header.Set("Authorization", "Bearer gateway-test-token")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				serveTestHTTP(s.engine, rec, req)

				if rec.Code != up.httpStatus {
					t.Fatalf("HTTP %d, want %d: %s", rec.Code, up.httpStatus, rec.Body.String())
				}
				assertIngressErrorEnvelope(t, in.id, up.httpStatus, up.wantSubstr, rec.Body.String())
			})
		}
	}

	t.Run("count_tokens_anthropic_from_gemini_error", func(t *testing.T) {
		t.Parallel()
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":400,"message":"Token count rejected by region","status":"FAILED_PRECONDITION","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"REGION_BLOCKED"}]}}`)
		}))
		defer provider.Close()

		s, _ := newProtocolAdminTestServer(t)
		activateDiscoveryPresets(t, s)
		service, err := s.protocolService()
		if err != nil {
			t.Fatal(err)
		}
		gemini, ok := service.Pin(protocol.PresetGeminiID)
		if !ok {
			t.Fatal("missing gemini preset")
		}
		setupGatewayModel(t, s, gemini, provider.URL)

		req := httptest.NewRequest(http.MethodPost, "/gateway/"+protocol.PresetAnthropicID+"/v1/messages/count_tokens", strings.NewReader(`{"model":"group","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer gateway-test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		serveTestHTTP(s.engine, rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("HTTP %d, want 400: %s", rec.Code, rec.Body.String())
		}
		assertIngressErrorEnvelope(t, protocol.PresetAnthropicID, http.StatusBadRequest, "Token count rejected by region", rec.Body.String())
	})
}
