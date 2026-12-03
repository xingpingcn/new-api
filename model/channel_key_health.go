package model

import (
	"context"

	"github.com/QuantumNous/new-api/common"
)

// GetKeyStatus returns the stored key status, defaulting to enabled.
func (channel *Channel) GetKeyStatus(index int) int {
	if status, ok := channel.ChannelInfo.MultiKeyStatusList[index]; ok {
		return status
	}
	return common.ChannelStatusEnabled
}

// ApplyChannelKeyTestResult commits a probe only while its credential and
// status still match. A manual disable or key edit always wins over a probe.
func ApplyChannelKeyTestResult(ctx context.Context, snapshot *Channel, index, status int, reason string) (*Channel, bool, error) {
	applied := false
	channel, err := UpdateScheduledChannelLocked(ctx, snapshot.Id, func(stored *Channel) error {
		keys := stored.GetKeys()
		if !stored.ChannelInfo.IsMultiKey || stored.Status == common.ChannelStatusManuallyDisabled ||
			snapshot.Status == common.ChannelStatusManuallyDisabled || stored.Key != snapshot.Key ||
			index < 0 || index >= len(keys) || stored.GetKeyStatus(index) != snapshot.GetKeyStatus(index) ||
			stored.ChannelInfo.MultiKeyDisabledTime[index] != snapshot.ChannelInfo.MultiKeyDisabledTime[index] {
			return nil
		}
		current := stored.GetKeyStatus(index)
		switch status {
		case common.ChannelStatusEnabled:
			if current != common.ChannelStatusAutoDisabled {
				return nil
			}
			delete(stored.ChannelInfo.MultiKeyStatusList, index)
			delete(stored.ChannelInfo.MultiKeyDisabledReason, index)
			delete(stored.ChannelInfo.MultiKeyDisabledTime, index)
		case common.ChannelStatusAutoDisabled:
			if current != common.ChannelStatusEnabled || !stored.GetAutoBan() {
				return nil
			}
			if stored.ChannelInfo.MultiKeyStatusList == nil {
				stored.ChannelInfo.MultiKeyStatusList = make(map[int]int)
			}
			if stored.ChannelInfo.MultiKeyDisabledReason == nil {
				stored.ChannelInfo.MultiKeyDisabledReason = make(map[int]string)
			}
			if stored.ChannelInfo.MultiKeyDisabledTime == nil {
				stored.ChannelInfo.MultiKeyDisabledTime = make(map[int]int64)
			}
			stored.ChannelInfo.MultiKeyStatusList[index] = status
			stored.ChannelInfo.MultiKeyDisabledReason[index] = reason
			stored.ChannelInfo.MultiKeyDisabledTime[index] = common.GetTimestamp()
		default:
			return nil
		}
		previousStatus := stored.Status
		if hasEnabledMultiKey(keys, stored.ChannelInfo.MultiKeyStatusList) {
			stored.Status = common.ChannelStatusEnabled
		} else {
			stored.Status = common.ChannelStatusAutoDisabled
		}
		if previousStatus != stored.Status {
			info := stored.GetOtherInfo()
			info["status_reason"] = ""
			if stored.Status == common.ChannelStatusAutoDisabled {
				info["status_reason"] = ChannelStatusReasonAllKeysDisabled
			}
			info["status_time"] = common.GetTimestamp()
			stored.SetOtherInfo(info)
		}
		applied = true
		return nil
	})
	return channel, applied && err == nil, err
}
