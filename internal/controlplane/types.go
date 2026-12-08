package controlplane

import "github.com/zwhu/memlane/core/wire"

type (
	ConnectionCapability       = wire.ConnectionCapability
	AgentHookError             = wire.AgentHookError
	AgentConnection            = wire.AgentConnection
	AgentCaptureState          = wire.AgentCaptureState
	AgentEnvironment           = wire.AgentEnvironment
	ConnectionsDirectory       = wire.ConnectionsDirectory
	GenerationRef              = wire.GenerationRef
	GenerationProfile          = wire.GenerationProfile
	GenerationRow              = wire.GenerationRow
	GenerationValidation       = wire.GenerationValidation
	AgentModelDefaults         = wire.AgentModelDefaults
	GenerationDirectory        = wire.GenerationDirectory
	MonitoredProcess           = wire.MonitoredProcess
	DiskMonitorState           = wire.DiskMonitorState
	MonitorHookError           = wire.MonitorHookError
	MonitorRecallQueryStats    = wire.MonitorRecallQueryStats
	MonitorProjectQueueSummary = wire.MonitorProjectQueueSummary
	MonitorBusinessSummary     = wire.MonitorBusinessSummary
	MonitorInboxSummary        = wire.MonitorInboxSummary
	ServiceMonitorSnapshot     = wire.ServiceMonitorSnapshot
	ConnectionActionResult     = wire.ConnectionActionResult
	BlockerDetail              = wire.BlockerDetail
	ConnectionPreview          = wire.ConnectionPreview
)
