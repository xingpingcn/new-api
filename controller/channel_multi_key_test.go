package controller

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupMultiKeyProbeTest(t *testing.T) int {
	t.Helper()
	require.NoError(t, i18n.Init())
	previousRatios := ratio_setting.ModelRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"gpt-4o-mini":1}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios)) })
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousMaster, previousCache, previousRedis, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath
	previousEnable, previousDisable, previousLog := common.AutomaticEnableChannelEnabled, common.AutomaticDisableChannelEnabled, common.LogConsumeEnabled
	previousInterval := common.RequestInterval
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousType, previousLogType)
		common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath = previousMaster, previousCache, previousRedis, previousSQLite
		common.AutomaticEnableChannelEnabled, common.AutomaticDisableChannelEnabled, common.LogConsumeEnabled = previousEnable, previousDisable, previousLog
		common.RequestInterval = previousInterval
	})
	t.Setenv("SQL_DSN", os.Getenv("TEST_CHANNEL_SQL_DSN"))
	t.Setenv("LOG_SQL_DSN", "")
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.AutomaticEnableChannelEnabled, common.AutomaticDisableChannelEnabled, common.LogConsumeEnabled = true, true, false
	common.RequestInterval = 0
	common.SQLitePath = filepath.Join(t.TempDir(), "channel-probe.db")
	require.NoError(t, model.InitDB())
	db := model.DB
	model.LOG_DB = db
	common.SetLogDatabaseType(common.MainDatabaseType())
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}, &model.Log{}, &model.AuditLog{}, &model.SystemTask{}, &model.SystemTaskLock{}))
	user := model.User{Username: fmt.Sprintf("probe-%d", time.Now().UnixNano()), Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default", Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	t.Cleanup(func() {
		require.NoError(t, db.Unscoped().Delete(&user).Error)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})
	return user.Id
}

func TestMultiKeyHealthCheckRecoversAutoDisabledKeys(t *testing.T) {
	for _, cache := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cache), func(t *testing.T) {
			userID := setupMultiKeyProbeTest(t)
			var mu sync.Mutex
			var usedKeys []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				usedKeys = append(usedKeys, r.Header.Get("Authorization"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"probe","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
			}))
			t.Cleanup(upstream.Close)
			channel := &model.Channel{
				Name: t.Name(), Type: 1, Key: "probe-a\nprobe-b\nmanual-key", Status: common.ChannelStatusAutoDisabled,
				Models: "gpt-4o-mini", Group: "default", BaseURL: &upstream.URL, AutoBan: common.GetPointer(1),
				ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 3, MultiKeyMode: "polling", MultiKeyStatusList: map[int]int{0: 3, 1: 3, 2: 2}, MultiKeyDisabledReason: map[int]string{0: "quota", 1: "quota", 2: "manual"}, MultiKeyDisabledTime: map[int]int64{0: 10, 1: 10, 2: 20}},
			}
			require.NoError(t, channel.Insert())
			t.Cleanup(func() { require.NoError(t, channel.Delete()) })
			common.MemoryCacheEnabled = cache
			model.InitChannelCache()

			summary := testChannelForHealthCheck(context.Background(), channel, userID, false, 60000)

			mu.Lock()
			assert.Equal(t, []string{"Bearer probe-a", "Bearer probe-b"}, usedKeys)
			mu.Unlock()
			assert.Equal(t, channelTestSummary{Tested: 1, Succeeded: 1, Enabled: 1}, summary)
			stored, err := model.GetChannelById(channel.Id, true)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusEnabled, stored.Status)
			assert.Equal(t, map[int]int{2: common.ChannelStatusManuallyDisabled}, stored.ChannelInfo.MultiKeyStatusList)
			assert.Equal(t, map[int]string{2: "manual"}, stored.ChannelInfo.MultiKeyDisabledReason)
			assert.Equal(t, map[int]int64{2: 20}, stored.ChannelInfo.MultiKeyDisabledTime)
			selected, err := model.GetRandomSatisfiedChannel("default", "gpt-4o-mini", 0, nil)
			require.NoError(t, err)
			require.NotNil(t, selected, "a recovered channel must be routable immediately")
			assert.Equal(t, channel.Id, selected.Id)
		})
	}
}

func TestMultiKeyHealthCheckPolicy(t *testing.T) {
	for _, cache := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			mode       string
			status     int
			keyStatus  map[int]int
			fail       bool
			disableOff bool
			enableOff  bool
			autoBanOff bool
			wantStatus int
			wantKeys   map[int]int
			wantProbes []string
		}{
			{name: "passive recovers a disabled key in an enabled channel", mode: operation_setting.ChannelTestModePassiveRecovery, status: 1, keyStatus: map[int]int{1: 3}, wantStatus: 1, wantKeys: map[int]int{}, wantProbes: []string{"Bearer rejected"}},
			{name: "one healthy key keeps the channel enabled", status: 1, fail: true, wantStatus: 1, wantKeys: map[int]int{1: 3}, wantProbes: []string{"Bearer healthy", "Bearer rejected"}},
			{name: "last enabled key failing disables the channel", status: 1, keyStatus: map[int]int{0: 2}, fail: true, wantStatus: 3, wantKeys: map[int]int{0: 2, 1: 3}, wantProbes: []string{"Bearer rejected"}},
			{name: "failed disabled keys stay disabled", mode: operation_setting.ChannelTestModePassiveRecovery, status: 3, keyStatus: map[int]int{0: 2, 1: 3}, fail: true, wantStatus: 3, wantKeys: map[int]int{0: 2, 1: 3}, wantProbes: []string{"Bearer rejected"}},
			{name: "automatic enable switch is respected", mode: operation_setting.ChannelTestModePassiveRecovery, status: 1, keyStatus: map[int]int{1: 3}, enableOff: true, wantStatus: 1, wantKeys: map[int]int{1: 3}},
			{name: "automatic disable switch is respected", status: 1, fail: true, disableOff: true, wantStatus: 1, wantKeys: map[int]int{}, wantProbes: []string{"Bearer healthy", "Bearer rejected"}},
			{name: "auto ban switch is respected", status: 1, fail: true, autoBanOff: true, wantStatus: 1, wantKeys: map[int]int{}, wantProbes: []string{"Bearer healthy", "Bearer rejected"}},
			{name: "manual channel disable is protected", status: 2, keyStatus: map[int]int{1: 3}, wantStatus: 2, wantKeys: map[int]int{1: 3}},
		} {
			t.Run(fmt.Sprintf("cache=%t/%s", cache, tc.name), func(t *testing.T) {
				userID := setupMultiKeyProbeTest(t)
				common.AutomaticEnableChannelEnabled = !tc.enableOff
				common.AutomaticDisableChannelEnabled = !tc.disableOff
				var mu sync.Mutex
				var probes []string
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					key := r.Header.Get("Authorization")
					mu.Lock()
					probes = append(probes, key)
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					if tc.fail && key == "Bearer rejected" {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"id":"probe","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
				}))
				t.Cleanup(upstream.Close)
				autoBan := 1
				if tc.autoBanOff {
					autoBan = 0
				}
				channel := &model.Channel{Name: t.Name(), Type: 1, Key: "healthy\nrejected", Status: tc.status, Models: "gpt-4o-mini", Group: "default", BaseURL: &upstream.URL, AutoBan: &autoBan, ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: "polling", MultiKeyStatusList: tc.keyStatus}}
				require.NoError(t, channel.Insert())
				t.Cleanup(func() { require.NoError(t, channel.Delete()) })
				common.MemoryCacheEnabled = cache
				model.InitChannelCache()
				mode := tc.mode
				if mode == "" {
					mode = operation_setting.ChannelTestModeScheduledAll
				}
				selected := selectChannelsForAutomaticTest([]*model.Channel{channel}, mode)
				performChannelTests(context.Background(), selected, userID, mode != operation_setting.ChannelTestModePassiveRecovery, 1, nil)
				mu.Lock()
				assert.Equal(t, tc.wantProbes, probes)
				mu.Unlock()
				stored, err := model.GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, stored.Status)
				for index := range 2 {
					want := tc.wantKeys[index]
					if want == 0 {
						want = common.ChannelStatusEnabled
					}
					assert.Equal(t, want, stored.GetKeyStatus(index), "key index %d", index)
				}
				if stored.Status == common.ChannelStatusEnabled {
					for range 3 {
						key, _, probeErr := stored.GetNextEnabledKey()
						require.Nil(t, probeErr)
						if tc.wantKeys[1] == 3 {
							assert.Equal(t, "healthy", key)
						}
					}
				}
			})
		}
	}
}

func TestMultiKeyManualTestContract(t *testing.T) {
	userID := setupMultiKeyProbeTest(t)
	var probes []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Authorization")
		probes = append(probes, key)
		w.Header().Set("Content-Type", "application/json")
		if key == "Bearer synthetic-secret-b" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid synthetic-secret-b at ` + r.Host + `","type":"invalid_request_error","code":"invalid_api_key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"probe","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(upstream.Close)
	channel := &model.Channel{Name: t.Name(), Type: 1, Key: "synthetic-secret-a\nsynthetic-secret-b\nsynthetic-secret-manual", Status: 1, Models: "gpt-4o-mini", Group: "default", BaseURL: &upstream.URL, AutoBan: common.GetPointer(1), ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 3, MultiKeyStatusList: map[int]int{0: 3, 2: 2}, MultiKeyDisabledReason: map[int]string{0: "quota", 2: "manual"}, MultiKeyDisabledTime: map[int]int64{0: 10, 2: 20}}}
	require.NoError(t, channel.Insert())
	t.Cleanup(func() { require.NoError(t, channel.Delete()) })
	model.InitChannelCache()
	for _, tc := range []struct {
		name        string
		body        string
		wantSuccess bool
		wantIndices []int
		wantSummary map[string]int
	}{
		{name: "all includes manually disabled keys", body: `{"model":"gpt-4o-mini","endpoint_type":"openai","stream":false}`, wantSuccess: true, wantIndices: []int{0, 1, 2}, wantSummary: map[string]int{"total": 3, "succeeded": 2, "failed": 1, "auto_enabled": 1, "auto_disabled": 1}},
		{name: "index zero inherits the configured protocol", body: `{"key_index":0,"endpoint_type":"inherit"}`, wantSuccess: true, wantIndices: []int{0}, wantSummary: map[string]int{"total": 1, "succeeded": 1, "failed": 0, "auto_enabled": 0, "auto_disabled": 0}},
		{name: "failed key is an executed test", body: `{"key_index":1}`, wantSuccess: true, wantIndices: []int{1}, wantSummary: map[string]int{"total": 1, "succeeded": 0, "failed": 1, "auto_enabled": 0, "auto_disabled": 0}},
		{name: "negative index is rejected", body: `{"key_index":-1}`},
		{name: "out of bounds index is rejected", body: `{"key_index":3}`},
		{name: "invalid endpoint is rejected", body: `{"endpoint_type":"invalid"}`},
		{name: "invalid stream type is rejected", body: `{"stream":"invalid"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(channel.Id)}}
			c.Set("id", userID)
			c.Set("role", common.RoleRootUser)
			c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/channel/%d/keys/test", channel.Id), strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			TestChannelKeys(c)
			var response struct {
				Success bool `json:"success"`
				Data    struct {
					Results []channelKeyTestResult `json:"results"`
					Summary map[string]int         `json:"summary"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, tc.wantSuccess, response.Success, recorder.Body.String())
			assert.Equal(t, tc.wantSummary, response.Data.Summary)
			indices := make([]int, 0, len(response.Data.Results))
			for _, result := range response.Data.Results {
				indices = append(indices, result.KeyIndex)
				assert.Equal(t, result.KeyIndex != 1, result.TestSuccess)
				if result.KeyIndex == 1 {
					assert.Equal(t, http.StatusUnauthorized, result.StatusCode)
				}
				if result.KeyIndex == 2 {
					assert.Equal(t, "unchanged", result.Action)
				}
			}
			assert.Equal(t, tc.wantIndices, append([]int(nil), indices...))
			assert.NotContains(t, recorder.Body.String(), "synthetic-secret")
		})
	}
	assert.Equal(t, []string{"Bearer synthetic-secret-a", "Bearer synthetic-secret-b", "Bearer synthetic-secret-manual", "Bearer synthetic-secret-a", "Bearer synthetic-secret-b"}, probes)
	stored, err := model.GetChannelById(channel.Id, true)
	require.NoError(t, err)
	assert.Equal(t, common.ChannelStatusEnabled, stored.Status)
	assert.Equal(t, common.ChannelStatusEnabled, stored.GetKeyStatus(0))
	assert.Equal(t, common.ChannelStatusAutoDisabled, stored.GetKeyStatus(1))
	assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.GetKeyStatus(2))
	assert.Equal(t, "manual", stored.ChannelInfo.MultiKeyDisabledReason[2])
	assert.Equal(t, int64(20), stored.ChannelInfo.MultiKeyDisabledTime[2])
	t.Run("manual channel disable is preserved even after a successful probe", func(t *testing.T) {
		_, err := model.UpdateScheduledChannelLocked(context.Background(), channel.Id, func(stored *model.Channel) error {
			stored.Status = common.ChannelStatusManuallyDisabled
			stored.ChannelInfo.MultiKeyStatusList[0] = common.ChannelStatusAutoDisabled
			return nil
		})
		require.NoError(t, err)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(channel.Id)}}
		c.Set("id", userID)
		c.Set("role", common.RoleRootUser)
		c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/channel/%d/keys/test", channel.Id), strings.NewReader(`{"key_index":0}`))
		c.Request.Header.Set("Content-Type", "application/json")
		TestChannelKeys(c)
		var response struct {
			Success bool `json:"success"`
			Data    struct {
				Results []channelKeyTestResult `json:"results"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		require.True(t, response.Success)
		require.Len(t, response.Data.Results, 1)
		assert.True(t, response.Data.Results[0].TestSuccess)
		assert.Equal(t, "unchanged", response.Data.Results[0].Action)
		stored, err := model.GetChannelById(channel.Id, true)
		require.NoError(t, err)
		assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.Status)
		assert.Equal(t, common.ChannelStatusAutoDisabled, stored.GetKeyStatus(0))
	})
	var audits []model.AuditLog
	require.NoError(t, model.LOG_DB.Where("action = ? AND user_id = ?", "channel.keys_test", userID).Find(&audits).Error)
	require.Len(t, audits, 4)
	auditJSON, err := common.Marshal(audits)
	require.NoError(t, err)
	assert.NotContains(t, string(auditJSON), "synthetic-secret")
}

func TestMultiKeyTestResponsesRedactCredentialComponents(t *testing.T) {
	userID := setupMultiKeyProbeTest(t)
	for _, tc := range []struct {
		name, key, message, wantFragment string
		secrets                          []string
		escapeSlashes                    bool
	}{
		{name: "AWS credential components", key: "synthetic-access|synthetic-secret|us-east-1", message: "upstream rejected synthetic-access / synthetic-secret; please retry later", wantFragment: "upstream rejected *** / ***; please retry later", secrets: []string{"synthetic-access", "synthetic-secret"}},
		{name: "nested JSON strings", key: `{"data":{"tokens":[{"access_token":"nested-access","refresh_token":"nested-refresh"}]}}`, message: "upstream rejected nested-access / nested-refresh; please retry later", wantFragment: "upstream rejected *** / ***; please retry later", secrets: []string{"nested-access", "nested-refresh"}},
		{name: "JSON serialized inside a credential field", key: `{"data":"{\"tokens\":{\"access_token\":\"encoded-access\"}}"}`, message: "upstream rejected encoded-access; please retry later", wantFragment: "upstream rejected ***; please retry later", secrets: []string{"encoded-access"}},
		{name: "overlapping keys", key: "overlap-token\nprefix-overlap-token-suffix", message: "prefix-overlap-token-suffix invalid, overlap-token expired; please retry later", wantFragment: "*** invalid, *** expired; please retry later", secrets: []string{"overlap-token", "prefix-", "-suffix"}},
		{name: "raw and JSON escaped strings", key: `{"data":{"token":"quote\"slash\\line\nend"}}`, message: "upstream rejected quote\"slash\\line\nend; please retry later", wantFragment: "upstream rejected ***; please retry later", secrets: []string{"quote", "slash", "line", "end"}},
		{name: "optional JSON slash escaping", key: `{"data":{"token":"slash/token-secret"}}`, message: "upstream rejected slash/token-secret; please retry later", wantFragment: "upstream rejected ***; please retry later", secrets: []string{"token-secret"}, escapeSlashes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := common.Marshal(map[string]any{"error": map[string]any{"message": tc.message, "type": "invalid_request_error", "code": "invalid_api_key"}})
				assert.NoError(t, err)
				if tc.escapeSlashes {
					body = bytes.ReplaceAll(body, []byte("/"), []byte(`\/`))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write(body)
			}))
			t.Cleanup(upstream.Close)
			channel := &model.Channel{Name: t.Name(), Type: 1, Key: tc.key, Status: common.ChannelStatusEnabled, Models: "gpt-4o-mini", Group: "default", BaseURL: &upstream.URL, AutoBan: common.GetPointer(0), ChannelInfo: model.ChannelInfo{IsMultiKey: true}}
			require.NoError(t, channel.Insert())
			t.Cleanup(func() { require.NoError(t, channel.Delete()) })
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(channel.Id)}}
			c.Set("id", userID)
			c.Set("role", common.RoleRootUser)
			c.Request = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/channel/%d/keys/test", channel.Id), strings.NewReader(`{"key_index":0}`))
			c.Request.Header.Set("Content-Type", "application/json")
			TestChannelKeys(c)
			var response struct {
				Success bool `json:"success"`
				Data    struct {
					Results []channelKeyTestResult `json:"results"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			require.True(t, response.Success)
			require.Len(t, response.Data.Results, 1)
			result := response.Data.Results[0]
			assert.False(t, result.TestSuccess)
			assert.Contains(t, result.Message, tc.wantFragment)
			for _, secret := range tc.secrets {
				assert.NotContains(t, result.Message, secret)
			}
		})
	}
}

func TestMultiKeyProbeDiscardsStaleResults(t *testing.T) {
	for _, change := range []string{"replace", "delete", "manual-key", "manual-channel", "cancel", "duplicate"} {
		t.Run(change, func(t *testing.T) {
			userID := setupMultiKeyProbeTest(t)
			channel := &model.Channel{Name: t.Name(), Type: 1, Key: "duplicate-key\nduplicate-key", Status: 3, Models: "gpt-4o-mini", Group: "default", AutoBan: common.GetPointer(1), ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyStatusList: map[int]int{0: 3, 1: 3}, MultiKeyDisabledTime: map[int]int64{0: 10, 1: 10}}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if change == "cancel" {
					cancel()
				} else if change != "duplicate" {
					_, err := model.UpdateScheduledChannelLocked(context.Background(), channel.Id, func(stored *model.Channel) error {
						switch change {
						case "replace":
							stored.Key = "replacement-key\nduplicate-key"
						case "delete":
							stored.Key = "duplicate-key"
						case "manual-key":
							stored.ChannelInfo.MultiKeyStatusList[1] = 2
						case "manual-channel":
							stored.Status = 2
						}
						return nil
					})
					assert.NoError(t, err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"probe","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
			}))
			t.Cleanup(upstream.Close)
			channel.BaseURL = &upstream.URL
			require.NoError(t, channel.Insert())
			t.Cleanup(func() { require.NoError(t, channel.Delete()) })
			model.InitChannelCache()
			result, err := testChannelKeyAndUpdate(ctx, channel, 1, userID, "", "", false, true, 60000)
			if change == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			stored, err := model.GetChannelById(channel.Id, true)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusAutoDisabled, stored.GetKeyStatus(0), "duplicate credentials must still be updated by index")
			if change == "duplicate" {
				assert.Equal(t, "auto_enabled", result.Action)
				assert.Equal(t, common.ChannelStatusEnabled, stored.GetKeyStatus(1))
			} else if change == "manual-key" {
				assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.GetKeyStatus(1))
			} else {
				assert.Equal(t, common.ChannelStatusAutoDisabled, stored.GetKeyStatus(1))
			}
		})
	}
}

func TestMultiKeyEnableRestoresOnlyExhaustedChannels(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousMaster, previousCache, previousRedis, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousType, previousLogType)
		common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled, common.SQLitePath = previousMaster, previousCache, previousRedis, previousSQLite
	})
	t.Setenv("SQL_DSN", os.Getenv("TEST_CHANNEL_SQL_DSN"))
	t.Setenv("LOG_SQL_DSN", "")
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "channel.db")
	require.NoError(t, model.InitDB())
	database := model.DB
	sqlDB, err := database.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	model.LOG_DB = database
	common.SetLogDatabaseType(common.MainDatabaseType())
	require.NoError(t, database.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}, &model.Log{}, &model.AuditLog{}))
	root := &model.User{Username: "multi-key-review-root", Role: common.RoleRootUser, Status: common.UserStatusEnabled}
	require.NoError(t, database.Create(root).Error)
	t.Cleanup(func() { require.NoError(t, database.Unscoped().Delete(root).Error) })
	versionQuery := "SELECT VERSION()"
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		versionQuery = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, database.Raw(versionQuery).Scan(&version).Error)
	t.Logf("database=%s version=%s", common.MainDatabaseType(), version)

	for _, cacheEnabled := range []bool{false, true} {
		for _, action := range []string{"enable_key", "enable_all_keys"} {
			for _, tc := range []struct {
				name           string
				initialStatus  int
				autoExhaust    bool
				manualOverride string
				wantStatus     int
			}{
				{name: "key exhaustion restores", initialStatus: common.ChannelStatusEnabled, wantStatus: common.ChannelStatusEnabled},
				{name: "manual disable is preserved", initialStatus: common.ChannelStatusManuallyDisabled, wantStatus: common.ChannelStatusManuallyDisabled},
				{name: "manual disable after exhaustion is preserved", initialStatus: common.ChannelStatusEnabled, manualOverride: "status", wantStatus: common.ChannelStatusManuallyDisabled},
				{name: "tag disable after exhaustion is preserved", initialStatus: common.ChannelStatusEnabled, manualOverride: "tag", wantStatus: common.ChannelStatusManuallyDisabled},
				{name: "auto key exhaustion restores", initialStatus: common.ChannelStatusEnabled, autoExhaust: true, wantStatus: common.ChannelStatusEnabled},
				{name: "auto disable for another reason is preserved", initialStatus: common.ChannelStatusAutoDisabled, wantStatus: common.ChannelStatusAutoDisabled},
				{name: "manual disable after auto exhaustion is preserved", initialStatus: common.ChannelStatusEnabled, autoExhaust: true, manualOverride: "status", wantStatus: common.ChannelStatusManuallyDisabled},
				{name: "tag disable after auto exhaustion is preserved", initialStatus: common.ChannelStatusEnabled, autoExhaust: true, manualOverride: "tag", wantStatus: common.ChannelStatusManuallyDisabled},
			} {
				t.Run(fmt.Sprintf("cache=%t/%s/%s", cacheEnabled, action, tc.name), func(t *testing.T) {
					common.MemoryCacheEnabled = cacheEnabled
					tag := t.Name()
					channel := &model.Channel{Name: t.Name(), Type: 1, Key: "key-one\nkey-two", Status: tc.initialStatus, Models: "test-model", Group: "default", Tag: &tag,
						ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyStatusList: map[int]int{1: common.ChannelStatusManuallyDisabled}},
					}
					require.NoError(t, channel.Insert())
					t.Cleanup(func() {
						require.NoError(t, channel.Delete())
						model.InitChannelCache()
					})
					operations := []string{"disable_key", action}
					if tc.autoExhaust {
						// Key two is already disabled, so a request failure on key
						// one disables the whole channel automatically.
						model.InitChannelCache()
						require.True(t, model.UpdateChannelStatus(channel.Id, "key-one", common.ChannelStatusAutoDisabled, "provider rejected key"))
						exhausted, err := model.GetChannelById(channel.Id, true)
						require.NoError(t, err)
						require.Equal(t, common.ChannelStatusAutoDisabled, exhausted.Status)
						operations = []string{action}
					}
					for _, operation := range operations {
						if operation == action {
							if tc.manualOverride == "status" {
								model.UpdateChannelStatus(channel.Id, "", common.ChannelStatusManuallyDisabled, "manual operation")
							} else if tc.manualOverride == "tag" {
								require.NoError(t, model.DisableChannelByTag(tag))
							}
						}
						payload, err := common.Marshal(MultiKeyManageRequest{ChannelId: channel.Id, Action: operation, KeyIndex: common.GetPointer(0)})
						require.NoError(t, err)
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", root.Id)
						c.Set("role", common.RoleRootUser)
						c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/multi_key", bytes.NewReader(payload))
						c.Request.Header.Set("Content-Type", "application/json")
						ManageMultiKeys(c)
						var result struct {
							Success bool `json:"success"`
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
						require.True(t, result.Success, recorder.Body.String())
					}
					loaded, err := model.GetChannelById(channel.Id, true)
					require.NoError(t, err)
					assert.Equal(t, tc.wantStatus, loaded.Status)
					if tc.wantStatus == common.ChannelStatusEnabled {
						assert.Equal(t, "", loaded.GetOtherInfo()["status_reason"])
					}
					assert.NotContains(t, loaded.ChannelInfo.MultiKeyStatusList, 0)
					assert.NotContains(t, loaded.ChannelInfo.MultiKeyDisabledReason, 0)
					assert.NotContains(t, loaded.ChannelInfo.MultiKeyDisabledTime, 0)
					var ability model.Ability
					require.NoError(t, database.Where("channel_id = ?", channel.Id).First(&ability).Error)
					assert.Equal(t, tc.wantStatus == common.ChannelStatusEnabled, ability.Enabled)
				})
			}
		}
	}
}
