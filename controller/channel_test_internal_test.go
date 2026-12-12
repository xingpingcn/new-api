package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeChannelChatTestResponse(w http.ResponseWriter, stream bool) {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"probe\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"probe","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
}

func TestChannelTestStreamDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, query, body string
		multiKey, autoBan bool
		wantStream        bool
	}{
		{name: "manual default", wantStream: true},
		{name: "manual explicit stream", query: "?stream=true", wantStream: true},
		{name: "manual explicit non-stream", query: "?stream=false"},
		{name: "key default", multiKey: true, body: `{}`, wantStream: true},
		{name: "key explicit stream", multiKey: true, body: `{"stream":true}`, wantStream: true},
		{name: "key explicit non-stream", multiKey: true, body: `{"stream":false}`},
		{name: "automatic ban", autoBan: true, wantStream: true},
		{name: "automatic key ban", multiKey: true, autoBan: true, wantStream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userID := setupMultiKeyProbeTest(t)
			requests := make(chan bool, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Stream bool `json:"stream"`
				}
				assert.NoError(t, common.DecodeJson(r.Body, &request))
				requests <- request.Stream
				if tc.autoBan {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`)
					return
				}
				writeChannelChatTestResponse(w, request.Stream)
			}))
			t.Cleanup(upstream.Close)
			channel := &model.Channel{Name: t.Name(), Type: constant.ChannelTypeOpenAI, Key: "probe-key", Models: "gpt-4o-mini", Group: "default", Status: common.ChannelStatusEnabled, BaseURL: &upstream.URL, AutoBan: common.GetPointer(1)}
			if tc.multiKey {
				channel.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 1}
			}
			require.NoError(t, channel.Insert())
			t.Cleanup(func() { require.NoError(t, channel.Delete()) })
			model.InitChannelCache()
			if tc.autoBan {
				selected := selectChannelsForAutomaticTest([]*model.Channel{channel}, operation_setting.ChannelTestModeAutoBanOnly)
				summary := performChannelTests(context.Background(), selected, userID, true, 1, nil)
				assert.Equal(t, channelTestSummary{Tested: 1, Failed: 1, Disabled: 1}, summary)
				require.Eventually(t, func() bool {
					stored, err := model.GetChannelById(channel.Id, true)
					return err == nil && stored.Status == common.ChannelStatusAutoDisabled
				}, time.Second, 10*time.Millisecond)
			} else {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(channel.Id)}}
				c.Set("id", userID)
				c.Set("role", common.RoleRootUser)
				if tc.multiKey {
					c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/channel/%d/keys/test", channel.Id), strings.NewReader(tc.body))
					c.Request.Header.Set("Content-Type", "application/json")
					TestChannelKeys(c)
				} else {
					c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/channel/test/%d%s", channel.Id, tc.query), nil)
					TestChannel(c)
				}
				var response struct {
					Success bool `json:"success"`
					Data    struct {
						Results []channelKeyTestResult `json:"results"`
					} `json:"data"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				require.True(t, response.Success, recorder.Body.String())
				if tc.multiKey {
					require.Len(t, response.Data.Results, 1)
					assert.True(t, response.Data.Results[0].TestSuccess)
				}
			}
			require.Len(t, requests, 1)
			assert.Equal(t, tc.wantStream, <-requests)
		})
	}
}

func setChannelTestFallback(t *testing.T, endpoint string) {
	t.Helper()
	common.OptionMapRWMutex.Lock()
	previousOptions := common.OptionMap
	common.OptionMap = maps.Clone(previousOptions)
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptions
		common.OptionMapRWMutex.Unlock()
	})
	require.NoError(t, model.DB.AutoMigrate(&model.Option{}))
	key := operation_setting.ChannelTestEndpointTypeOptionKey
	previous := model.CurrentRequestPolicy().Options[key]
	require.NoError(t, model.UpdateOption(key, endpoint))
	t.Cleanup(func() { require.NoError(t, model.UpdateOption(key, previous)) })
}

func TestChannelConfiguredTestEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, global, settings, manual, wantPath string
		automatic, multiKey                      bool
	}{
		{name: "unchanged defaults", global: "auto", automatic: true, wantPath: "/v1/chat/completions"},
		{name: "global fallback", global: "openai-response", automatic: true, wantPath: "/v1/responses"},
		{name: "channel override", global: "openai", settings: `{"test_endpoint_type":"openai-response"}`, automatic: true, wantPath: "/v1/responses"},
		{name: "channel native default", global: "openai-response", settings: `{"test_endpoint_type":"auto"}`, automatic: true, wantPath: "/v1/chat/completions"},
		{name: "multi-key recovery inherits", global: "openai-response", automatic: true, multiKey: true, wantPath: "/v1/responses"},
		{name: "manual follows config", global: "openai-response", manual: "inherit", wantPath: "/v1/responses"},
		{name: "legacy manual omission", global: "openai-response", settings: `{"test_endpoint_type":"openai-response"}`, wantPath: "/v1/chat/completions"},
		{name: "manual explicit override", global: "openai-response", settings: `{"test_endpoint_type":"openai-response"}`, manual: "openai", wantPath: "/v1/chat/completions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			userID := setupMultiKeyProbeTest(t)
			setChannelTestFallback(t, tc.global)
			type probe struct {
				path string
				body map[string]any
			}
			probes := make(chan probe, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				data, readErr := io.ReadAll(r.Body)
				assert.NoError(t, readErr)
				assert.NoError(t, common.Unmarshal(data, &body))
				probes <- probe{r.URL.Path, body}
				stream, _ := body["stream"].(bool)
				if r.URL.Path == "/v1/responses" {
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-4o-mini\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"resp_test","object":"response","status":"completed","model":"gpt-4o-mini","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
					return
				}
				writeChannelChatTestResponse(w, stream)
			}))
			t.Cleanup(upstream.Close)
			channel := &model.Channel{Name: t.Name(), Type: constant.ChannelTypeOpenAI, Key: "probe-key", Models: "gpt-4o-mini", Group: "default", Status: common.ChannelStatusEnabled, BaseURL: &upstream.URL, OtherSettings: tc.settings}
			if tc.multiKey {
				channel.Status = common.ChannelStatusAutoDisabled
				channel.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 1, MultiKeyMode: "polling", MultiKeyStatusList: map[int]int{0: common.ChannelStatusAutoDisabled}}
			}
			require.NoError(t, channel.Insert())
			t.Cleanup(func() { require.NoError(t, channel.Delete()) })
			if tc.automatic {
				summary := testChannelForHealthCheck(context.Background(), channel, userID, false, 60000)
				require.Equal(t, 1, summary.Succeeded)
				if tc.multiKey {
					assert.Equal(t, 1, summary.Enabled)
				}
			} else {
				result := testChannel(context.Background(), channel, userID, "", tc.manual, true)
				require.NoError(t, result.localErr)
				require.Nil(t, result.newAPIError)
			}
			require.Len(t, probes, 1)
			actual := <-probes
			assert.Equal(t, tc.wantPath, actual.path)
			assert.Equal(t, true, actual.body["stream"])
			if tc.wantPath == "/v1/responses" {
				assert.Contains(t, actual.body, "input")
				assert.NotContains(t, actual.body, "messages")
			} else {
				assert.Contains(t, actual.body, "messages")
			}
		})
	}
}

func TestChannelTestGlobalFallbackPreservesNativeDetection(t *testing.T) {
	for _, tc := range []struct {
		name, model, settings, preference, wantEndpoint, wantPath string
		channelType                                               int
	}{
		{name: "ordinary model", model: "gpt-4o-mini", wantEndpoint: "anthropic", wantPath: "/v1/messages"},
		{name: "embedding", model: "text-embedding-3-small", wantPath: "/v1/embeddings"},
		{name: "rerank", model: "rerank-v1", wantPath: "/v1/rerank"},
		{name: "volcengine image", channelType: constant.ChannelTypeVolcEngine, model: "seedream", wantPath: "/v1/images/generations"},
		{name: "codex model", model: "gpt-5-codex", wantPath: "/v1/responses"},
		{name: "codex channel", channelType: constant.ChannelTypeCodex, model: "gpt-5", wantEndpoint: "openai-response", wantPath: "/v1/responses"},
		{name: "mokaai", channelType: constant.ChannelTypeMokaAI, model: "model", wantPath: "/v1/embeddings"},
		{name: "channel override beats model detection", model: "gpt-5-codex", settings: `{"test_endpoint_type":"openai"}`, wantEndpoint: "openai", wantPath: "/v1/chat/completions"},
		{name: "explicit native default", model: "gpt-4o-mini", preference: "auto", wantPath: "/v1/chat/completions"},
		{name: "invalid stored endpoint inherits", model: "gpt-4o-mini", settings: `{"test_endpoint_type":"invalid"}`, wantEndpoint: "anthropic", wantPath: "/v1/messages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preference := tc.preference
			if preference == "" {
				preference = "inherit"
			}
			channel := &model.Channel{Type: tc.channelType, OtherSettings: tc.settings}
			endpoint, path, _ := resolveChannelTestEndpoint(channel, tc.model, preference, "anthropic")
			assert.Equal(t, tc.wantEndpoint, endpoint)
			assert.Equal(t, tc.wantPath, path)
		})
	}
}

func TestConfiguredChannelTestProtocolsReachUpstream(t *testing.T) {
	for _, tc := range []struct {
		endpoint, path, bodyKey string
		channelType             int
		stream                  bool
	}{
		{endpoint: "openai", path: "/v1/chat/completions", bodyKey: "messages", channelType: constant.ChannelTypeNewAPI},
		{endpoint: "openai-response", path: "/v1/responses", bodyKey: "input", channelType: constant.ChannelTypeNewAPI},
		{endpoint: "openai-response-compact", path: "/v1/responses/compact", bodyKey: "input", channelType: constant.ChannelTypeNewAPI, stream: true},
		{endpoint: "anthropic", path: "/v1/messages", bodyKey: "messages", channelType: constant.ChannelTypeNewAPI},
		{endpoint: "gemini", path: "/v1beta/models/gpt-4o-mini:generateContent", bodyKey: "contents", channelType: constant.ChannelTypeNewAPI},
		{endpoint: "gemini", path: "/v1beta/models/gpt-4o-mini:streamGenerateContent", bodyKey: "contents", channelType: constant.ChannelTypeNewAPI, stream: true},
		{endpoint: "embeddings", path: "/v1/embeddings", bodyKey: "input", channelType: constant.ChannelTypeOpenAI, stream: true},
		{endpoint: "jina-rerank", path: "/v1/rerank", bodyKey: "documents", channelType: constant.ChannelTypeJina, stream: true},
		{endpoint: "image-generation", path: "/v1/images/generations", bodyKey: "prompt", channelType: constant.ChannelTypeOpenAI, stream: true},
	} {
		t.Run(fmt.Sprintf("%s/stream=%t", tc.endpoint, tc.stream), func(t *testing.T) {
			userID := setupMultiKeyProbeTest(t)
			setChannelTestFallback(t, tc.endpoint)
			requests := make(chan map[string]any, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.path, r.URL.Path)
				var body map[string]any
				assert.NoError(t, common.DecodeJson(r.Body, &body))
				requests <- body
				// A provider rejection proves dispatch without conflating this test
				// with provider-specific success payloads or quota settlement.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"probe rejected","type":"invalid_request_error"}}`))
			}))
			t.Cleanup(upstream.Close)
			channel := &model.Channel{Name: t.Name(), Type: tc.channelType, Key: "probe-key", Models: "gpt-4o-mini", Group: "default", Status: common.ChannelStatusEnabled, BaseURL: &upstream.URL}
			require.NoError(t, channel.Insert())
			t.Cleanup(func() { require.NoError(t, channel.Delete()) })
			result := testChannel(context.Background(), channel, userID, "", "inherit", tc.stream)
			require.Len(t, requests, 1, "the configured protocol must reach the upstream")
			body := <-requests
			assert.Contains(t, body, tc.bodyKey)
			if tc.stream && tc.endpoint != "gemini" {
				assert.NotEqual(t, true, body["stream"])
			}
			require.NotNil(t, result.newAPIError)
			assert.Equal(t, http.StatusBadRequest, result.newAPIError.StatusCode)
		})
	}
}

func TestGetChannelDefaultBaseURLsUsesBuiltInDefaults(t *testing.T) {
	originalBaseURLs := constant.ChannelBaseURLs
	constant.ChannelBaseURLs = append([]string(nil), originalBaseURLs...)
	constant.ChannelBaseURLs[constant.ChannelTypeDeepSeek] = "https://deepseek.server.example"
	t.Cleanup(func() {
		constant.ChannelBaseURLs = originalBaseURLs
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/channel/default_base_urls", nil)
	GetChannelDefaultBaseURLs(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool           `json:"success"`
		Data    map[int]string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.Equal(t, "https://deepseek.server.example", response.Data[constant.ChannelTypeDeepSeek])
	assert.Equal(t, "https://api.openai.com", response.Data[constant.ChannelTypeOpenAI])
	assert.NotContains(t, response.Data, constant.ChannelTypeAzure)
	assert.NotContains(t, response.Data, constant.ChannelTypeNewAPI)
	assert.NotContains(t, response.Data, constant.ChannelTypeTaskPlugin)
}

func TestValidateChannelProxy(t *testing.T) {
	tests := []struct {
		name    string
		proxy   string
		wantErr bool
	}{
		{name: "empty"},
		{name: "http", proxy: "http://proxy.example:8080"},
		{name: "https", proxy: "https://proxy.example:8443"},
		{name: "socks5", proxy: "socks5://proxy.example"},
		{name: "socks5h", proxy: "socks5h://proxy.example:1080/"},
		{name: "unsupported", proxy: "ftp://proxy.example", wantErr: true},
		{name: "path", proxy: "socks5://proxy.example:1080/path", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setting, err := common.Marshal(dto.ChannelSettings{Proxy: test.proxy})
			require.NoError(t, err)
			channel := &model.Channel{
				Type:    constant.ChannelTypeOpenAI,
				Setting: common.GetPointer(string(setting)),
			}

			err = validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "invalid channel proxy")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateChannelRequiresNewAPIBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		baseURL *string
		wantErr bool
	}{
		{name: "missing", wantErr: true},
		{name: "blank", baseURL: common.GetPointer("  "), wantErr: true},
		{name: "configured", baseURL: common.GetPointer("https://new-api.example")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			channel := &model.Channel{
				Type:    constant.ChannelTypeNewAPI,
				BaseURL: test.baseURL,
			}

			err := validateChannel(channel, false)

			if test.wantErr {
				require.ErrorContains(t, err, "New API channel base URL cannot be empty")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestNewAPIChannelRegistration(t *testing.T) {
	apiType, ok := common.ChannelType2APIType(constant.ChannelTypeNewAPI)

	require.True(t, ok)
	assert.Equal(t, constant.APITypeNewAPI, apiType)
	assert.Equal(t, "New API", constant.GetChannelTypeName(constant.ChannelTypeNewAPI))
	require.Greater(t, len(constant.ChannelBaseURLs), constant.ChannelTypeNewAPI)
	assert.Empty(t, constant.ChannelBaseURLs[constant.ChannelTypeNewAPI])
}

func TestResponsesCompactChannelSupport(t *testing.T) {
	tests := []struct {
		name        string
		channelType int
		apiType     int
		want        bool
	}{
		{name: "OpenAI", channelType: constant.ChannelTypeOpenAI, apiType: constant.APITypeOpenAI, want: true},
		{name: "Azure", channelType: constant.ChannelTypeAzure, apiType: constant.APITypeOpenAI, want: true},
		{name: "Codex", channelType: constant.ChannelTypeCodex, apiType: constant.APITypeCodex, want: true},
		{name: "Advanced Custom", channelType: constant.ChannelTypeAdvancedCustom, apiType: constant.APITypeAdvancedCustom, want: true},
		{name: "Sub2API", channelType: constant.ChannelTypeSub2API, apiType: constant.APITypeSub2API, want: true},
		{name: "New API", channelType: constant.ChannelTypeNewAPI, apiType: constant.APITypeNewAPI, want: true},
		{name: "Anthropic", channelType: constant.ChannelTypeAnthropic, apiType: constant.APITypeAnthropic, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, common.SupportsResponsesCompact(test.channelType, test.apiType))
		})
	}
}

func TestMultiprotocolGatewayEndpointTypes(t *testing.T) {
	want := []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
		constant.EndpointTypeOpenAIResponseCompact,
		constant.EndpointTypeAnthropic,
		constant.EndpointTypeGemini,
		constant.EndpointTypeOpenAIAlphaSearch,
	}

	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeNewAPI, "gpt-5"))
	assert.Equal(t, want, common.GetEndpointTypesByChannelType(constant.ChannelTypeSub2API, "gpt-5"))
}

func TestCopyChannelRejectsInvalidLegacyProxySettings(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	settingBytes, err := common.Marshal(dto.ChannelSettings{
		Proxy: "socks5://proxy.example/legacy-path",
	})
	require.NoError(t, err)
	setting := string(settingBytes)
	origin := &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		Name:    "legacy proxy channel",
		Key:     "test-key",
		Models:  "gpt-test",
		Group:   "default",
		Setting: &setting,
	}
	require.NoError(t, db.Create(origin).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", origin.Id)}}
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/copy", nil)

	CopyChannel(ctx)

	assert.Contains(t, recorder.Body.String(), "invalid channel settings")
	var channelCount int64
	require.NoError(t, db.Model(&model.Channel{}).Count(&channelCount).Error)
	assert.Equal(t, int64(1), channelCount)
}

func TestDeleteChannelResetsProxyCacheWhenPreReadFails(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	service.ResetProxyClientCache()
	t.Cleanup(service.ResetProxyClientCache)

	proxyURL := "http://proxy.example:8080"
	beforeDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: "999999"}}
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/api/channel/999999", nil)

	DeleteChannel(ctx)

	assert.Contains(t, recorder.Body.String(), `"success":true`)
	afterDelete, err := service.GetHttpClientWithProxy(proxyURL)
	require.NoError(t, err)
	assert.NotSame(t, beforeDelete, afterDelete)
}

func TestDeleteChannelBatchReportsAndAuditsActualDeletedCount(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	channel := &model.Channel{Name: "existing", Key: "test-key"}
	require.NoError(t, db.Create(channel).Error)

	requestBody, err := common.Marshal(ChannelBatch{Ids: []int{channel.Id, 999999}})
	require.NoError(t, err)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodDelete, "/api/channel/batch", bytes.NewReader(requestBody))
	ctx.Request.Header.Set("Content-Type", "application/json")

	DeleteChannelBatch(ctx)

	var response struct {
		Success bool  `json:"success"`
		Data    int64 `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Equal(t, int64(1), response.Data)

	var auditLog model.AuditLog
	require.NoError(t, db.Order("id desc").First(&auditLog).Error)
	var auditData struct {
		Operation struct {
			Params map[string]any `json:"params"`
		} `json:"op"`
	}
	encodedAudit, err := common.Marshal(auditLog.Other)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(encodedAudit, &auditData))
	assert.Equal(t, float64(1), auditData.Operation.Params["count"])
}

func TestSettleTestQuotaUsesTieredBilling(t *testing.T) {
	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode:   "tiered_expr",
			ExprString:    `param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`,
			ExprHash:      billingexpr.ExprHashString(`param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`),
			GroupRatio:    1,
			EstimatedTier: "stream",
			QuotaPerUnit:  common.QuotaPerUnit,
			ExprVersion:   1,
		},
		BillingRequestInput: &billingexpr.RequestInput{
			Body: []byte(`{"stream":true}`),
		},
	}

	quota, result := settleTestQuota(info, types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 2,
	}, &dto.Usage{
		PromptTokens: 1000,
	})

	require.Equal(t, 1500, quota)
	require.NotNil(t, result)
	require.Equal(t, "stream", result.MatchedTier)
}

func TestBuildTestLogOtherInjectsTieredInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	info := &relaycommon.RelayInfo{
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode: "tiered_expr",
			ExprString:  `tier("base", p * 2)`,
		},
		ChannelMeta: &relaycommon.ChannelMeta{},
	}
	priceData := types.PriceData{
		GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1},
	}
	usage := &dto.Usage{
		PromptTokensDetails: dto.InputTokenDetails{
			CachedTokens: 12,
		},
	}

	requestRules := []billingexpr.RequestRuleTrace{{
		Cond:       `param("service_tier") == "fast"`,
		Multiplier: 2,
		Matched:    true,
	}}
	other := buildTestLogOther(ctx, info, priceData, usage, &billingexpr.TieredResult{
		MatchedTier:  "base",
		RequestRules: requestRules,
	})

	fields := other.Snapshot()
	require.Equal(t, "tiered_expr", fields["billing_mode"])
	require.Equal(t, "base", fields["matched_tier"])
	require.Equal(t, requestRules, fields["request_rules"])
	require.NotEmpty(t, fields["expr_b64"])
}

func TestResolveChannelTestUserIDUsesRequestUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("id", 2)

	userID, err := resolveChannelTestUserID(ctx)

	require.NoError(t, err)
	require.Equal(t, 2, userID)
}

func TestSelectChannelsForAutomaticTestPassiveRecoveryOnlyUsesAutoDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModePassiveRecovery)

	require.Len(t, selected, 1)
	require.Equal(t, 2, selected[0].Id)
}

func TestSelectChannelsForAutomaticTestScheduledSkipsManualDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeScheduledAll)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 2, selected[1].Id)
}

func TestSelectChannelsForAutomaticTestAutoBanOnlyUsesEligibleChannels(t *testing.T) {
	autoBanEnabled := 1
	autoBanDisabled := 0
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled, AutoBan: &autoBanEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled, AutoBan: &autoBanDisabled},
		{Id: 3, Status: common.ChannelStatusAutoDisabled, AutoBan: &autoBanEnabled},
		{Id: 4, Status: common.ChannelStatusManuallyDisabled, AutoBan: &autoBanEnabled},
		{Id: 5, Status: common.ChannelStatusEnabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeAutoBanOnly)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 3, selected[1].Id)
}

func TestRunChannelTestWorkersHonorsConfiguredConcurrency(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	release := make(chan struct{})
	var active atomic.Int32
	var maxActive atomic.Int32
	progress := make([]int, 0, len(channels)+1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			context.Background(),
			channels,
			2,
			func(_ context.Context, _ *model.Channel) channelTestSummary {
				current := active.Add(1)
				defer active.Add(-1)
				for {
					observed := maxActive.Load()
					if current <= observed || maxActive.CompareAndSwap(observed, current) {
						break
					}
				}
				started <- struct{}{}
				<-release
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	select {
	case <-started:
		t.Fatal("started more channel tests than the configured concurrency")
	default:
	}
	close(release)

	summary := <-summaryResult

	assert.Equal(t, int32(2), maxActive.Load())
	assert.Equal(t, channelTestSummary{Tested: 4, Succeeded: 4}, summary)
	assert.Equal(t, []int{0, 1, 2, 3, 4}, progress)
}

func TestRunChannelTestWorkersStopsAfterCancellation(t *testing.T) {
	originalInterval := common.RequestInterval
	common.RequestInterval = 0
	t.Cleanup(func() { common.RequestInterval = originalInterval })

	ctx, cancel := context.WithCancel(context.Background())
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusEnabled},
		{Id: 3, Status: common.ChannelStatusEnabled},
		{Id: 4, Status: common.ChannelStatusEnabled},
	}
	started := make(chan struct{}, len(channels))
	progress := make([]int, 0, 1)
	summaryResult := make(chan channelTestSummary, 1)

	go func() {
		summaryResult <- runChannelTestWorkers(
			ctx,
			channels,
			2,
			func(ctx context.Context, _ *model.Channel) channelTestSummary {
				started <- struct{}{}
				<-ctx.Done()
				return channelTestSummary{Tested: 1, Succeeded: 1}
			},
			func(processed, _ int) {
				progress = append(progress, processed)
			},
		)
	}()

	<-started
	<-started
	cancel()

	summary := <-summaryResult

	select {
	case <-started:
		t.Fatal("started another channel test after cancellation")
	default:
	}
	assert.Equal(t, channelTestSummary{Tested: 2, Succeeded: 2}, summary)
	assert.Equal(t, []int{0}, progress)
}

func TestTestAllChannelsRejectsExistingActiveTask(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))

	existing, err := model.CreateSystemTask(model.SystemTaskTypeChannelTest, nil, nil)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/test", nil)

	TestAllChannels(ctx)

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), existing.TaskID)
	require.Contains(t, recorder.Body.String(), "A channel test task is already running or queued")
}
