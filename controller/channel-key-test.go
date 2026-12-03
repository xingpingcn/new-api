package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

type channelKeyTestRequest struct {
	KeyIndex     *int   `json:"key_index"`
	Model        string `json:"model"`
	EndpointType string `json:"endpoint_type"`
	Stream       bool   `json:"stream"`
}

// TestChannelKeys is protected by ChannelOperate in the management router.
// A successful batch response describes execution; each result reports whether
// its upstream probe succeeded. Manual status overrides are never changed.
func TestChannelKeys(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid channel ID")
		return
	}
	var request channelKeyTestRequest
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiErrorT(c, "Invalid request parameters")
		return
	}
	switch constant.EndpointType(request.EndpointType) {
	case "", constant.EndpointTypeOpenAI, constant.EndpointTypeOpenAIResponse, constant.EndpointTypeOpenAIResponseCompact,
		constant.EndpointTypeAnthropic, constant.EndpointTypeGemini, constant.EndpointTypeEmbeddings,
		constant.EndpointTypeJinaRerank, constant.EndpointTypeImageGeneration:
	default:
		common.ApiErrorT(c, "Invalid request parameters")
		return
	}
	channel, err := model.GetChannelById(id, true)
	if err != nil {
		common.ApiErrorT(c, "Channel does not exist")
		return
	}
	if !channel.ChannelInfo.IsMultiKey {
		common.ApiErrorT(c, "This channel is not in multi-key mode")
		return
	}
	indices := make([]int, len(channel.GetKeys()))
	for index := range indices {
		indices[index] = index
	}
	if request.KeyIndex != nil {
		if *request.KeyIndex < 0 || *request.KeyIndex >= len(indices) {
			common.ApiErrorT(c, "Invalid request parameters")
			return
		}
		indices = []int{*request.KeyIndex}
	}
	userID, err := resolveChannelTestUserID(c)
	if err != nil {
		common.ApiErrorT(c, "Failed to test channel")
		return
	}
	ctx := c.Request.Context()
	results := make([]channelKeyTestResult, 0, len(indices))
	threshold := int64(common.ChannelDisableThreshold * 1000)
	defer func() {
		recordManageAudit(c, "channel.keys_test", map[string]any{
			"id": id, "key_index": request.KeyIndex, "tested": len(results),
		})
	}()
	for position, index := range indices {
		if ctx.Err() != nil {
			return
		}
		if position > 0 && common.RequestInterval > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(common.RequestInterval):
			}
		}
		fresh, err := model.GetChannelById(id, true)
		if err != nil || fresh.Key != channel.Key {
			common.ApiErrorT(c, "Channel credentials changed during testing. Please retry")
			return
		}
		result, err := testChannelKeyAndUpdate(ctx, fresh, index, userID, request.Model, request.EndpointType, request.Stream, true, threshold)
		if err != nil {
			if ctx.Err() == nil {
				common.ApiErrorT(c, "Failed to test channel")
			}
			return
		}
		results = append(results, result)
		fresh.UpdateResponseTime(result.LatencyMS)
	}
	summary := struct {
		Total        int `json:"total"`
		Succeeded    int `json:"succeeded"`
		Failed       int `json:"failed"`
		AutoEnabled  int `json:"auto_enabled"`
		AutoDisabled int `json:"auto_disabled"`
	}{Total: len(results)}
	for _, result := range results {
		if result.TestSuccess {
			summary.Succeeded++
		} else {
			summary.Failed++
		}
		switch result.Action {
		case "auto_enabled":
			summary.AutoEnabled++
		case "auto_disabled":
			summary.AutoDisabled++
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"results": results, "summary": summary}})
}

type channelKeyTestResult struct {
	KeyIndex    int    `json:"key_index"`
	TestSuccess bool   `json:"test_success"`
	LatencyMS   int64  `json:"latency_ms"`
	StatusCode  int    `json:"status_code,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	Message     string `json:"message,omitempty"`
	OldStatus   int    `json:"old_status"`
	NewStatus   int    `json:"new_status"`
	Action      string `json:"action"`
}

func redactChannelTestMessage(channel *model.Channel, message string) string {
	// A key may hold AWS credential parts or a plugin/Vertex JSON object.
	// Upstream errors can echo a single field rather than the stored key line.
	values := make(map[string]struct{})
	seenValues := make(map[string]struct{})
	var pending []any
	for _, key := range channel.GetKeys() {
		pending = append(pending, key)
	}
	for len(pending) > 0 {
		last := len(pending) - 1
		value := pending[last]
		pending = pending[:last]
		switch value := value.(type) {
		case string:
			if value == "" {
				continue
			}
			if _, seen := seenValues[value]; seen {
				continue
			}
			seenValues[value] = struct{}{}
			values[value] = struct{}{}
			// Relay errors also carry the original JSON response body, where
			// quotes, backslashes and control characters remain escaped.
			if encoded, err := common.Marshal(value); err == nil {
				escaped := string(encoded[1 : len(encoded)-1])
				values[escaped] = struct{}{}
				values[strings.ReplaceAll(escaped, "/", `\/`)] = struct{}{}
			}
			if strings.Contains(value, "|") {
				for part := range strings.SplitSeq(value, "|") {
					pending = append(pending, part)
				}
			}
			var decoded any
			if common.UnmarshalJsonStr(value, &decoded) == nil {
				pending = append(pending, decoded)
			}
		case map[string]any:
			for _, field := range value {
				pending = append(pending, field)
			}
		case []any:
			pending = append(pending, value...)
		}
	}
	secrets := make([]string, 0, len(values))
	for value := range values {
		secrets = append(secrets, value)
	}
	// One pass with longest matches first prevents a shorter key from
	// revealing the prefix or suffix of an overlapping credential.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	replacements := make([]string, 0, len(secrets)*2)
	for _, secret := range secrets {
		replacements = append(replacements, secret, "***")
	}
	message = strings.NewReplacer(replacements...).Replace(message)
	return common.MaskSensitiveInfo(message, channel.GetBaseURL())
}

func testChannelKeyAndUpdate(ctx context.Context, channel *model.Channel, index, userID int, testModel, endpoint string, stream, allowDisable bool, disableThreshold int64) (channelKeyTestResult, error) {
	result := channelKeyTestResult{KeyIndex: index, OldStatus: channel.GetKeyStatus(index), NewStatus: channel.GetKeyStatus(index), Action: "unchanged"}
	started := time.Now()
	test := testChannelWithKey(ctx, channel, userID, testModel, endpoint, stream, &index)
	result.LatencyMS = time.Since(started).Milliseconds()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// The latency policy applies to successful responses too, just as it does
	// in single-key health checks. Passive recovery never disables a key.
	if allowDisable && common.AutomaticDisableChannelEnabled && disableThreshold > 0 && result.LatencyMS > disableThreshold {
		err := errors.New(i18n.Translate("", i18n.MsgChannelResponseTimeExceeded, map[string]any{
			"Seconds":   fmt.Sprintf("%.2f", float64(result.LatencyMS)/1000),
			"Threshold": fmt.Sprintf("%.2f", float64(disableThreshold)/1000),
		}))
		test.newAPIError = types.NewOpenAIError(err, types.ErrorCodeChannelResponseTimeExceeded, 408)
	}
	result.TestSuccess = test.localErr == nil && test.newAPIError == nil
	if test.newAPIError != nil {
		result.StatusCode = test.newAPIError.StatusCode
		result.ErrorCode = string(test.newAPIError.GetErrorCode())
		result.Message = test.newAPIError.Error()
	} else if test.localErr != nil {
		result.Message = test.localErr.Error()
	}
	result.Message = redactChannelTestMessage(channel, result.Message)
	result.ErrorCode = redactChannelTestMessage(channel, result.ErrorCode)
	status := result.OldStatus
	if result.TestSuccess && common.AutomaticEnableChannelEnabled && status == common.ChannelStatusAutoDisabled {
		status = common.ChannelStatusEnabled
	} else if !result.TestSuccess && allowDisable && common.AutomaticDisableChannelEnabled && channel.GetAutoBan() &&
		service.ShouldDisableChannel(test.newAPIError) {
		status = common.ChannelStatusAutoDisabled
	}
	if status != result.OldStatus && channel.Status != common.ChannelStatusManuallyDisabled {
		stored, applied, err := model.ApplyChannelKeyTestResult(ctx, channel, index, status, result.Message)
		if err != nil {
			return result, err
		}
		result.NewStatus = stored.GetKeyStatus(index)
		if applied {
			result.Action = "auto_disabled"
			if status == common.ChannelStatusEnabled {
				result.Action = "auto_enabled"
			}
		} else {
			result.Action = "stale"
		}
		if applied && stored.Status != channel.Status {
			params := map[string]any{"Name": channel.Name, "Id": channel.Id, "Reason": result.Message}
			if stored.Status == common.ChannelStatusAutoDisabled {
				service.CloseActiveWebSocketsForChannel(channel.Id, service.ChannelDisabledCloseReason)
			}
			service.NotifyChannelWatchers(fmt.Sprintf("%s_%d_%d", dto.NotifyTypeChannelUpdate, channel.Id, stored.Status), func(lang string) (string, string) {
				if stored.Status == common.ChannelStatusEnabled {
					return i18n.Translate(lang, i18n.MsgChannelNotifyEnabledSubject, params), i18n.Translate(lang, i18n.MsgChannelNotifyEnabledContent, params)
				}
				return i18n.Translate(lang, i18n.MsgChannelNotifyDisabledSubject, params), i18n.Translate(lang, i18n.MsgChannelNotifyDisabledContent, params)
			})
		}
	}
	common.SysLog(common.LogText("multi-key test: channel_id=%d key_index=%d success=%t action=%s", channel.Id, index, result.TestSuccess, result.Action))
	return result, nil
}

func testMultiKeyChannelHealth(ctx context.Context, channel *model.Channel, userID int, allowDisable bool, disableThreshold int64) channelTestSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	summary := channelTestSummary{}
	if channel.Status == common.ChannelStatusManuallyDisabled {
		return summary
	}
	anySuccess := false
	for index := range channel.GetKeys() {
		status := channel.GetKeyStatus(index)
		if status == common.ChannelStatusManuallyDisabled ||
			status == common.ChannelStatusAutoDisabled && !common.AutomaticEnableChannelEnabled ||
			!allowDisable && status != common.ChannelStatusAutoDisabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			break
		}
		if summary.Tested > 0 && common.RequestInterval > 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(common.RequestInterval):
			}
			if ctx.Err() != nil {
				break
			}
		}
		fresh, err := model.GetChannelById(channel.Id, true)
		if err != nil || fresh.Key != channel.Key || fresh.Status == common.ChannelStatusManuallyDisabled {
			break
		}
		if fresh.GetKeyStatus(index) != status {
			continue
		}
		result, err := testChannelKeyAndUpdate(ctx, fresh, index, userID, "", "", shouldUseStreamForAutomaticChannelTest(fresh), allowDisable, disableThreshold)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				common.SysError(fmt.Sprintf("multi-key test failed: channel_id=%d key_index=%d", channel.Id, index))
			}
			break
		}
		summary.Tested = 1
		anySuccess = anySuccess || result.TestSuccess
		channel.UpdateResponseTime(result.LatencyMS)
	}
	if summary.Tested == 0 {
		return summary
	}
	if anySuccess {
		summary.Succeeded = 1
	} else {
		summary.Failed = 1
	}
	stored, err := model.GetChannelById(channel.Id, true)
	if err == nil && stored.Status != channel.Status {
		if stored.Status == common.ChannelStatusEnabled {
			summary.Enabled = 1
		} else if stored.Status == common.ChannelStatusAutoDisabled {
			summary.Disabled = 1
		}
	}
	return summary
}
