/*
Copyright 2024 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// This is an external test package: it checks the gateway package's ErrorCode*
// constants, and gateway imports util, so an in-package test would be an
// import cycle.
package util_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	extProcPb "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/stretchr/testify/assert"

	"github.com/vllm-project/aibrix/pkg/plugins/gateway"
	"github.com/vllm-project/aibrix/pkg/plugins/gateway/util"
)

func TestGenerateErrorMessage(t *testing.T) {
	testCases := []struct {
		name      string
		message   string
		errorType string
		errorCode string
		param     string
		wantJSON  string
	}{
		{
			name:      "error with all fields",
			message:   "Invalid API key",
			errorType: util.ErrorTypeAuthentication,
			errorCode: gateway.ErrorCodeInvalidAPIKey,
			param:     "api_key",
			wantJSON:  `{"error":{"code":"invalid_api_key","message":"Invalid API key","param":"api_key","type":"authentication_error"}}`,
		},
		{
			name:      "error without code and param (null values)",
			message:   "Server error occurred",
			errorType: util.ErrorTypeApi,
			errorCode: "",
			param:     "",
			wantJSON:  `{"error":{"code":null,"message":"Server error occurred","param":null,"type":"api_error"}}`,
		},
		{
			name:      "error with code but no param",
			message:   "Model not found",
			errorType: util.ErrorTypeInvalidRequest,
			errorCode: gateway.ErrorCodeModelNotFound,
			param:     "",
			wantJSON:  `{"error":{"code":"model_not_found","message":"Model not found","param":null,"type":"invalid_request_error"}}`,
		},
		{
			name:      "error with param but no code",
			message:   "Invalid parameter value",
			errorType: util.ErrorTypeInvalidRequest,
			errorCode: "",
			param:     "temperature",
			wantJSON:  `{"error":{"code":null,"message":"Invalid parameter value","param":"temperature","type":"invalid_request_error"}}`,
		},
		{
			name:      "rate limit error",
			message:   "Rate limit exceeded",
			errorType: util.ErrorTypeRateLimit,
			errorCode: gateway.ErrorCodeRateLimitExceeded,
			param:     "",
			wantJSON:  `{"error":{"code":"rate_limit_exceeded","message":"Rate limit exceeded","param":null,"type":"rate_limit_error"}}`,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			result := util.GenerateErrorMessage(tt.message, tt.errorType, tt.errorCode, tt.param)
			assert.JSONEq(t, tt.wantJSON, result, "Error message JSON should match expected format")
		})
	}
}

func TestGenerateErrorMessageWithHTTPCode(t *testing.T) {
	testCases := []struct {
		name           string
		message        string
		httpStatusCode int
		errorCode      string
		param          string
		wantType       string
	}{
		{
			name:           "400 Bad Request maps to invalid_request_error",
			message:        "Missing required parameter",
			httpStatusCode: 400,
			errorCode:      "",
			param:          "model",
			wantType:       util.ErrorTypeInvalidRequest,
		},
		{
			name:           "401 Unauthorized maps to authentication_error",
			message:        "Invalid API key",
			httpStatusCode: 401,
			errorCode:      gateway.ErrorCodeInvalidAPIKey,
			param:          "",
			wantType:       util.ErrorTypeAuthentication,
		},
		{
			name:           "429 Too Many Requests maps to rate_limit_error",
			message:        "Rate limit exceeded",
			httpStatusCode: 429,
			errorCode:      gateway.ErrorCodeRateLimitExceeded,
			param:          "",
			wantType:       util.ErrorTypeRateLimit,
		},
		{
			name:           "500 Internal Server Error maps to api_error",
			message:        "Internal server error",
			httpStatusCode: 500,
			errorCode:      "",
			param:          "",
			wantType:       util.ErrorTypeApi,
		},
		{
			name:           "503 Service Unavailable maps to overloaded_error",
			message:        "Service unavailable",
			httpStatusCode: 503,
			errorCode:      gateway.ErrorCodeServiceUnavailable,
			param:          "",
			wantType:       util.ErrorTypeOverloaded,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			result := util.GenerateErrorMessageWithHTTPCode(tt.message, tt.httpStatusCode, tt.errorCode, tt.param)

			// Parse JSON to verify structure
			var errResponse map[string]interface{}
			err := sonic.Unmarshal([]byte(result), &errResponse)
			assert.NoError(t, err, "Result should be valid JSON")

			errObj, ok := errResponse["error"].(map[string]interface{})
			assert.True(t, ok, "Response should have 'error' object")

			assert.Equal(t, tt.message, errObj["message"], "Message should match")
			assert.Equal(t, tt.wantType, errObj["type"], "Error type should be correctly mapped from HTTP status code")

			// Verify code field
			if tt.errorCode != "" {
				assert.Equal(t, tt.errorCode, errObj["code"], "Error code should match when provided")
			} else {
				assert.Nil(t, errObj["code"], "Error code should be null when not provided")
			}

			// Verify param field
			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"], "Param should match when provided")
			} else {
				assert.Nil(t, errObj["param"], "Param should be null when not provided")
			}
		})
	}
}

func TestBuildErrorResponse(t *testing.T) {
	testCases := []struct {
		name       string
		statusCode envoyTypePb.StatusCode
		errBody    string
		errorCode  string
		param      string
		headers    []string
	}{
		{
			name:       "400 error with model_not_found code",
			statusCode: envoyTypePb.StatusCode_BadRequest,
			errBody:    "Model 'gpt-5' does not exist",
			errorCode:  gateway.ErrorCodeModelNotFound,
			param:      "model",
			headers:    []string{"X-Error-Type", "model_not_found"},
		},
		{
			name:       "401 error with invalid_api_key code",
			statusCode: envoyTypePb.StatusCode_Unauthorized,
			errBody:    "Incorrect API key provided",
			errorCode:  gateway.ErrorCodeInvalidAPIKey,
			param:      "",
			headers:    []string{},
		},
		{
			name:       "429 rate limit error",
			statusCode: envoyTypePb.StatusCode_TooManyRequests,
			errBody:    "Rate limit exceeded for requests",
			errorCode:  gateway.ErrorCodeRateLimitExceeded,
			param:      "",
			headers:    []string{"X-RateLimit-Limit", "100"},
		},
		{
			name:       "503 service unavailable",
			statusCode: envoyTypePb.StatusCode_ServiceUnavailable,
			errBody:    "No available pods for model",
			errorCode:  gateway.ErrorCodeServiceUnavailable,
			param:      "",
			headers:    []string{},
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			resp := util.BuildErrorResponse(tt.statusCode, tt.errBody, tt.errorCode, tt.param, tt.headers...)

			assert.NotNil(t, resp, "Response should not be nil")
			assert.NotNil(t, resp.GetImmediateResponse(), "Should have immediate response")
			assert.Equal(t, tt.statusCode, resp.GetImmediateResponse().GetStatus().GetCode(), "Status code should match")

			// Verify error body is valid JSON with correct structure
			body := resp.GetImmediateResponse().GetBody()
			var errResponse map[string]interface{}
			err := sonic.Unmarshal([]byte(body), &errResponse)
			assert.NoError(t, err, "Response body should be valid JSON")

			errObj, ok := errResponse["error"].(map[string]interface{})
			assert.True(t, ok, "Response should have 'error' object")
			assert.Equal(t, tt.errBody, errObj["message"], "Error message should match")

			// Verify error type is correctly inferred from status code
			var expectedType string
			switch tt.statusCode {
			case envoyTypePb.StatusCode_BadRequest:
				expectedType = util.ErrorTypeInvalidRequest
			case envoyTypePb.StatusCode_Unauthorized:
				expectedType = util.ErrorTypeAuthentication
			case envoyTypePb.StatusCode_TooManyRequests:
				expectedType = util.ErrorTypeRateLimit
			case envoyTypePb.StatusCode_ServiceUnavailable:
				expectedType = util.ErrorTypeOverloaded
			case envoyTypePb.StatusCode_InternalServerError:
				expectedType = util.ErrorTypeApi
			default:
				expectedType = util.ErrorTypeApi
			}
			assert.Equal(t, expectedType, errObj["type"], "Error type should match status code")

			// Verify code and param
			if tt.errorCode != "" {
				assert.Equal(t, tt.errorCode, errObj["code"], "Error code should match")
			} else {
				assert.Nil(t, errObj["code"], "Error code should be null")
			}

			if tt.param != "" {
				assert.Equal(t, tt.param, errObj["param"], "Param should match")
			} else {
				assert.Nil(t, errObj["param"], "Param should be null")
			}
		})
	}
}

// Envoy's ext_proc filter reads RawValue and ignores Value, so a Content-Type set
// through Value reaches the client empty, and a missing one becomes text/plain.
func TestErrorResponsesSetJSONContentType(t *testing.T) {
	const badRequest = envoyTypePb.StatusCode_BadRequest
	testCases := []struct {
		name string
		resp *extProcPb.ProcessingResponse
	}{
		{"GenerateErrorResponse", util.GenerateErrorResponse(badRequest, util.BuildEnvoyProxyHeaders(nil, "x-error", "true"), "bad", "", "")},
		{"BuildErrorResponse", util.BuildErrorResponse(badRequest, "bad", "", "", "x-error", "true")},
		{"BuildErrorResponseWithType", util.BuildErrorResponseWithType(badRequest, "bad", util.ErrorTypeApi, "", "", "x-error", "true")},
		{"BuildErrorResponseWithBody", util.BuildErrorResponseWithBody(badRequest, `{}`, util.BuildEnvoyProxyHeaders(nil, "x-error", "true"))},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			got := map[string][]string{}
			for _, h := range tt.resp.GetImmediateResponse().GetHeaders().GetSetHeaders() {
				assert.Empty(t, h.GetHeader().GetValue(), "Envoy ignores Value")
				key := strings.ToLower(h.GetHeader().GetKey())
				got[key] = append(got[key], string(h.GetHeader().GetRawValue()))
			}
			assert.Equal(t, map[string][]string{
				"content-type": {"application/json"},
				"x-error":      {"true"},
			}, got)
		})
	}
}
