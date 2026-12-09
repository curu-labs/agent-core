package loop

import (
	"encoding/json"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/loop/botcompat"
	"github.com/curu-labs/agent-core/policy"
)

// The v0.2 Bot API, forwarded to loop/botcompat so existing callers keep
// compiling. Everything here is removed in v0.4.

// Deprecated: use botcompat.Scenario.
type Scenario = botcompat.Scenario

// Deprecated: use botcompat.BotRuntimeProfile.
type BotRuntimeProfile = botcompat.BotRuntimeProfile

// Deprecated: implement scenario.ProfileResolver and use Engine.SetProfiles.
type BotHooks = botcompat.BotHooks

// Deprecated: use botcompat.ScopedMemoryHooks.
type ScopedMemoryHooks = botcompat.ScopedMemoryHooks

// Deprecated: use botcompat.UserProviderResolver; replaced by scenario.ModelResolver.
type UserProviderResolver = botcompat.UserProviderResolver

// Deprecated: use the botcompat constants.
const (
	ScenarioOffice = botcompat.ScenarioOffice
	ScenarioSWE    = botcompat.ScenarioSWE
)

// Deprecated: use the botcompat constants.
const (
	ToolMemorySave           = botcompat.ToolMemorySave
	ToolMemoryForget         = botcompat.ToolMemoryForget
	ToolMemoryList           = botcompat.ToolMemoryList
	ToolMemoryRecall         = botcompat.ToolMemoryRecall
	ToolWaitFor              = botcompat.ToolWaitFor
	ToolNoUpdate             = botcompat.ToolNoUpdate
	ToolDeliverFile          = botcompat.ToolDeliverFile
	ToolScheduleCreate       = botcompat.ToolScheduleCreate
	ToolNotifyFeishu         = botcompat.ToolNotifyFeishu
	ToolRequestTakeover      = botcompat.ToolRequestTakeover
	ToolSendMessage          = botcompat.ToolSendMessage
	ToolHandoff              = botcompat.ToolHandoff
	ToolSkillList            = botcompat.ToolSkillList
	ToolSkillLoad            = botcompat.ToolSkillLoad
	ToolSkillSave            = botcompat.ToolSkillSave
	ToolSkillDelete          = botcompat.ToolSkillDelete
	ToolBotExport            = botcompat.ToolBotExport
	ToolBotUpdateProfile     = botcompat.ToolBotUpdateProfile
	ToolCreateBot            = botcompat.ToolCreateBot
	ToolAppConnect           = botcompat.ToolAppConnect
	ToolAppGrant             = botcompat.ToolAppGrant
	ToolAppRevoke            = botcompat.ToolAppRevoke
	ToolRequestFeishuConnect = botcompat.ToolRequestFeishuConnect
	ToolRequestFeishuPair    = botcompat.ToolRequestFeishuPair
	ToolSetAway              = botcompat.ToolSetAway
	ToolRepoList             = botcompat.ToolRepoList
	ToolPRList               = botcompat.ToolPRList
	ToolPRFetch              = botcompat.ToolPRFetch
	ToolPRComment            = botcompat.ToolPRComment
	ToolPRResolveThread      = botcompat.ToolPRResolveThread
	ToolSWEProposePR         = botcompat.ToolSWEProposePR
	ToolBrowserOpen          = botcompat.ToolBrowserOpen
	ToolBrowserSnapshot      = botcompat.ToolBrowserSnapshot
	ToolBrowserClick         = botcompat.ToolBrowserClick
	ToolBrowserType          = botcompat.ToolBrowserType
	ToolBrowserPress         = botcompat.ToolBrowserPress
	ToolBrowserTabs          = botcompat.ToolBrowserTabs
	ToolBrowserScreenshot    = botcompat.ToolBrowserScreenshot
	ToolBrowserUpload        = botcompat.ToolBrowserUpload
	ToolCoderWorkspacesList  = botcompat.ToolCoderWorkspacesList
	ToolCoderWorkspaceWake   = botcompat.ToolCoderWorkspaceWake
	ToolVCoderTaskDispatch   = botcompat.ToolVCoderTaskDispatch
	ToolVCoderTaskStatus     = botcompat.ToolVCoderTaskStatus
	ToolVCoderTaskSteer      = botcompat.ToolVCoderTaskSteer
	ToolVCoderTaskCancel     = botcompat.ToolVCoderTaskCancel
)

// Deprecated: use botcompat.BotIntrinsicToolSpecs.
func BotIntrinsicToolSpecs() []llm.ToolSpec {
	return botcompat.BotIntrinsicToolSpecs()
}

// Deprecated: use botcompat.BotFeishuOnboardingToolSpecs.
func BotFeishuOnboardingToolSpecs() []llm.ToolSpec {
	return botcompat.BotFeishuOnboardingToolSpecs()
}

// Deprecated: use botcompat.BotForgeToolSpecs.
func BotForgeToolSpecs() []llm.ToolSpec {
	return botcompat.BotForgeToolSpecs()
}

// Deprecated: use botcompat.BotBrowserToolSpecs.
func BotBrowserToolSpecs() []llm.ToolSpec {
	return botcompat.BotBrowserToolSpecs()
}

// Deprecated: use botcompat.BotVCoderCloudToolSpecs.
func BotVCoderCloudToolSpecs() []llm.ToolSpec {
	return botcompat.BotVCoderCloudToolSpecs()
}

// Deprecated: use botcompat.IsVCoderCloudTool.
func IsVCoderCloudTool(toolName string) bool {
	return botcompat.IsVCoderCloudTool(toolName)
}

// Deprecated: use botcompat.IsBrowserTool.
func IsBrowserTool(toolName string) bool {
	return botcompat.IsBrowserTool(toolName)
}

// Deprecated: use botcompat.IsBotCloudDispatchedTool.
func IsBotCloudDispatchedTool(toolName string) bool {
	return botcompat.IsBotCloudDispatchedTool(toolName)
}

// Deprecated: use botcompat.FilterSpecsByBotProfile.
func FilterSpecsByBotProfile(specs []llm.ToolSpec, prof BotRuntimeProfile) []llm.ToolSpec {
	return botcompat.FilterSpecsByBotProfile(specs, prof)
}

// Deprecated: use botcompat.IsToolPermittedForBot.
func IsToolPermittedForBot(toolName string, prof BotRuntimeProfile) bool {
	return botcompat.IsToolPermittedForBot(toolName, prof)
}

// Deprecated: use botcompat.IsForgeCloudTool.
func IsForgeCloudTool(toolName string) bool {
	return botcompat.IsForgeCloudTool(toolName)
}

// Deprecated: use botcompat.ApplyBotApprovalOverlay.
func ApplyBotApprovalOverlay(eval policy.Evaluation, prof BotRuntimeProfile, toolName string, rawArgs json.RawMessage, tainted bool) policy.Evaluation {
	return botcompat.ApplyBotApprovalOverlay(eval, prof, toolName, rawArgs, tainted)
}
