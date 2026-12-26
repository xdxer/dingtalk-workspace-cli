// Copyright 2026 Alibaba Group
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package helpers

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/auth"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/cli"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/corecmd/contract"
	apperrors "github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/errors"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/output"
	"github.com/spf13/cobra"
)

const (
	runnerOrganizationHelp = `

小钉只能查看同一账号在本企业的节点，也只能向这些节点派单。先用 dws profile list 核对小钉所在企业。
本机有多个登录身份时，新建默认绑定请显式选择 --profile，建议使用 corpId:userId。
--profile 只对本次命令生效。切换默认企业用 dws profile switch <corpId:userId>，已启动的连接不会随之切换。
换企业时，在目标企业重新 connect，省略 --binding-id。原企业的节点和会话不会迁移，解绑也不会转移 ID 归属。
每人跨企业合计最多 10 个 DWS Runner 绑定。离线仍占名额，同一绑定重连不重复计数。
达到上限后，在闲置节点所属企业查看并解绑，再连接新节点。列表里的 disabled 和 revoked 记录不占名额。
可对原企业的小钉说“看看我的本机节点”，核对并停止闲置节点后，再说“解绑节点「旧电脑」”。旧版可使用下方命令。

  dws --profile <corpId:userId> dev runner connect --type dq --channel orca --orca-agent codex --name my-mac
  dws --profile <corpId:userId> dev runner list --include-offline
  dws --profile <corpId:userId> dev runner unbind --binding-id <ID>`

	runnerGrayCommandID     = "dev.runner_connect"
	runnerDetectLocalReason = "扫描本机已安装的本地 Agent CLI 环境，不访问网络"
)

var (
	runnerPlanDryRun = &contract.DryRunSpec{
		PreviewKind: contract.DryRunPreviewPlan,
		RemoteReads: false,
	}
	runnerWorkerFunc = runRunnerWorker
)

func newDevRunnerCommand() *cobra.Command {
	root := &cobra.Command{
		Use:               "runner",
		Short:             "小钉 LocalRunner 本地执行节点管理",
		Long:              "管理本机 LocalRunner 节点。setup 一键接入，detect 探测可用 Agent，connect 接单（加 --daemon 在后台常驻），status 和 stop 管理本机后台连接，list 查看当前企业节点，unbind 解绑。" + runnerOrganizationHelp,
		Annotations:       map[string]string{cli.GrayCommand: runnerGrayCommandID},
		Args:              cobra.NoArgs,
		TraverseChildren:  true,
		DisableAutoGenTag: true,
		RunE:              groupRunE,
	}
	newGroupCommand(root)
	setup, connect, status, stop := newRunnerSetupCommand(), newRunnerConnectCommand(), newRunnerStatusCommand(), newRunnerStopCommand()
	// The supervisor only keeps the worker alive, also right after a login without
	// a network. The worker itself is checked. Setup has to run before the first
	// login, and the connect it starts is checked.
	for cmd, local := range map[*cobra.Command]string{setup: cli.GrayLocalAlways, connect: daemonSuperviseFlag, status: cli.GrayLocalAlways, stop: cli.GrayLocalAlways} {
		if cmd.Annotations == nil {
			cmd.Annotations = map[string]string{}
		}
		cmd.Annotations[cli.GrayLocal] = local
	}
	root.AddCommand(
		setup,
		newRunnerDetectCommand(),
		connect,
		newRunnerListCommand(),
		status,
		stop,
		newRunnerUnbindCommand(),
	)
	return root
}

// Several Orca Bots can work at once. Turns that wait for one Bot still queue.
const runnerOrcaMaxConcurrency = 8

const runnerConnectSchema = `{"type":"object","properties":{"organization":{"type":"string","description":"当前登录企业"},"bindingId":{"type":"string","description":"Runner 绑定 ID"},"deviceId":{"type":"string","description":"本机稳定设备标识"},"name":{"type":"string","description":"Runner 展示名称"},"target":{"type":"string","description":"云端编排宿主"},"channel":{"type":"string","description":"本地 Agent 渠道"},"workspaceName":{"type":"string","description":"脱敏工作区目录名（仅 basename）"},"tags":{"description":"节点路由标签","type":["array","null"],"items":{"type":"string"}},"maxConcurrency":{"type":"integer","description":"节点最大并发数"},"location":{"type":"string","description":"节点位置标识"},"status":{"type":"string","description":"运行结果状态"},"pid":{"type":"integer","description":"后台进程号，仅 --daemon"},"logPath":{"type":"string","description":"后台日志路径，仅 --daemon"},"autostart":{"type":"boolean","description":"登录后是否自动恢复，仅 --daemon"},"orcaNotify":{"type":"string","description":"Orca 主动通知 on 或 off，仅 --daemon"}}}`
const runnerStatusSchema = `{"type":"object","properties":{"items":{"description":"本机后台 Runner","type":"array","items":{"type":"object","description":"一个后台 Runner","properties":{"name":{"type":"string","description":"Runner 展示名称"},"bindingId":{"type":"string","description":"Runner 绑定 ID"},"channel":{"type":"string","description":"本地 Agent 渠道"},"state":{"type":"string","description":"connected 已连接，reconnecting 正在重连，stopped 未运行"},"pid":{"type":"integer","description":"后台进程号"},"uptimeSec":{"type":"integer","description":"后台已运行秒数"},"lastError":{"type":"string","description":"最近一次失败的错误码"},"logPath":{"type":"string","description":"日志路径"},"autostart":{"type":"boolean","description":"登录后是否自动恢复"},"orcaNotify":{"type":"string","description":"Orca 主动通知 on 或 off"}}}}}}`
const runnerStopSchema = `{"type":"object","properties":{"status":{"type":"string","description":"停止结果"},"name":{"type":"string","description":"Runner 展示名称"},"bindingId":{"type":"string","description":"Runner 绑定 ID"}}}`
const runnerListSchema = `{"type":"object","properties":{"organization":{"type":"string","description":"当前登录企业"},"includeOffline":{"description":"查询是否包含离线节点","type":"boolean"},"items":{"description":"符合查询条件的条目","type":"array","items":{"type":"object","properties":{"bindingId":{"type":"string","description":"Runner 绑定 ID"},"name":{"type":"string","description":"Runner 展示名称"},"channel":{"type":"string","description":"本地 Agent 渠道"},"location":{"type":"string","description":"节点位置标识"},"workspaceName":{"type":"string","description":"脱敏工作区目录名（仅 basename）"},"state":{"type":"string","description":"云端节点状态"},"online":{"type":"boolean","description":"是否在线就绪"},"activeTasks":{"type":"integer","description":"当前执行中的任务数量"},"maxConcurrency":{"type":"integer","description":"节点最大并发数"},"tags":{"description":"节点路由标签","type":["array","null"],"items":{"type":"string"}},"capabilities":{"description":"支持的任务能力","type":["array","null"],"items":{"type":"string"}},"lastHeartbeatMs":{"type":"integer","description":"最近云端心跳时间戳（毫秒）"}}}}}}`
const runnerDetectSchema = `{"type":"object","properties":{"detectedChannel":{"description":"识别到的 Agent 渠道","type":"string"},"detectedBy":{"description":"宿主环境识别来源","type":"string"},"installedChannels":{"description":"本机已安装的渠道","type":"array","items":{"description":"符合查询条件的条目","type":"string"}},"items":{"description":"符合查询条件的条目","type":"array","items":{"description":"符合查询条件的条目","type":"object","properties":{"channel":{"description":"本地 Agent 渠道","type":"string"},"installed":{"description":"是否已安装","type":"boolean"},"required":{"description":"所需程序或配置","type":"string"},"path":{"description":"本机可执行文件路径","type":"string"},"autoInstall":{"description":"是否可自动安装","type":"boolean"},"installHint":{"description":"安装或配置说明","type":"string"},"command":{"description":"自定义执行命令","type":"string"},"baseURL":{"description":"模型服务地址","type":"string"},"capabilities":{"description":"支持的任务能力","type":"array","items":{"description":"符合查询条件的条目","type":"string"}}}}}}}`
const runnerUnbindSchema = `{"type":"object","properties":{"organization":{"type":"string","description":"当前登录企业"},"bindingId":{"type":"string","description":"Runner 绑定 ID"},"name":{"type":"string","description":"节点展示名称"},"state":{"type":"string","description":"云端节点状态"},"unbound":{"type":"boolean","description":"解绑完成"}}}`

func runnerResultSpec(schema string) *contract.ResultSpec {
	return &contract.ResultSpec{Outcomes: []contract.ResultOutcome{"success"}, DataSchema: json.RawMessage(schema)}
}

// Pin the resolved profile selector for the full command lifecycle.
func withRunnerProfile(run func(*cobra.Command, *runnerIdentity) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		if devAppStringFlag(cmd, "token") != "" {
			return apperrors.NewValidation("Runner 需要可持续使用的本机登录身份，请使用 --profile")
		}
		owner, err := runnerCurrentOwner()
		if (cmd.Name() == "connect" || cmd.Name() == "unbind") && commandDryRun(cmd) {
			// A preview only reads local metadata and can run before login.
			return run(cmd, owner)
		}
		if err != nil {
			return err
		}
		previous := auth.RuntimeProfile()
		auth.SetRuntimeProfile(owner.selector)
		defer auth.SetRuntimeProfile(previous)
		return run(cmd, owner)
	}
}

func newRunnerDetectCommand() *cobra.Command {
	return NewLeafCommand(LeafSpec{
		PostMount:     deapAgentNoArgs,
		Use:           "detect",
		Short:         "探测本机已安装的本地 Agent",
		Long:          "只读扫描本机已安装的受支持本地 Agent CLI，输出可执行路径、安装状态与当前宿主环境识别结果。",
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "read", Risk: "low", Confirmation: "not_required", Idempotency: "idempotent"},
		RunE:          runRunnerDetect,
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_detect",
				CanonicalPath:  "dev.runner_detect",
				CLIPath:        runnerCLIPath + " detect",
				PrimaryCLIPath: runnerCLIPath + " detect",
			},
			Description: "只读扫描本机已安装的本地 Agent CLI 环境（codex/claudecode/opencode/opencode2/qoder 等），不执行安装或网络调用。",
			Result:      runnerResultSpec(runnerDetectSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeLocal, Availability: contract.InterfaceAvailable, Reason: runnerDetectLocalReason},
			Selection: contract.SelectionSpec{
				AgentSummary: "探测本机可用于 LocalRunner 的本地 Agent",
				UseWhen:      []string{"接入小钉 LocalRunner 前先探测本机安装了哪些本地 Agent CLI"},
				AvoidWhen:    []string{"查询已绑定 Runner 列表请使用 list"},
				Examples:     []string{fmt.Sprintf("dws %s detect --format json", runnerCLIPath)},
			},
		},
	})
}

func newRunnerConnectCommand() *cobra.Command {
	channels := append([]string{"auto"}, runnerSupportedChannels()...)
	return NewLeafCommand(LeafSpec{
		PostMount: deapAgentNoArgs,
		Use:       "connect",
		Short:     "注册并连接本机 Runner 到小钉云端",
		Long:      "注册本机 Runner 并接单。默认占用当前窗口，加 --daemon 在后台常驻，断线自动重连，macOS 登录后自动恢复。--dry-run 只预览新绑定，实际连接优先复用当前身份已有的对应绑定。" + runnerOrganizationHelp,
		Example: "  dws dev runner connect --type dq --channel codex --agent-workdir .\n" +
			"  dws dev runner connect --channel orca --orca-bot 'My Bot' --name Orca-Home --agent-workdir .\n" +
			"  dws dev runner connect --channel orca --orca-bot 'My Bot' --max-concurrency 8 --daemon\n" +
			"  dws dev runner connect --channel orca --orca-agent codex --name Orca-Codex --agent-workdir .\n" +
			"  dws dev runner connect --channel orca --orca-agent opencode2 --name Orca-OpenCode --agent-workdir .",
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "write", Risk: "high", Confirmation: "user_required", Idempotency: "idempotent"},
		Validate:      validateRunnerConnect,
		RunE: func(cmd *cobra.Command, args []string) error {
			if commandBoolFlag(cmd, daemonSuperviseFlag) {
				return superviseRunner(cmd)
			}
			return withRunnerProfile(runRunnerConnect)(cmd, args)
		},
		Flags: []LeafFlag{
			{Name: "name", Usage: "在云端展示的 Runner 节点名称；省略时默认为 <hostname>-<channel>", Trim: true},
			{Name: "type", Default: runnerTypeDQ, Enum: []string{runnerTypeDQ}, Usage: "Runner 接入类型；dq 表示接入小钉", Trim: true},
			{Name: "tags", Usage: "能力路由标签（逗号分隔，如 macos,dws-repo）", Trim: true},
			{Name: "device-id", Usage: "稳定设备 ID；省略时复用 DWS 配置目录持久化的本机 UUID", Trim: true},
			{Name: "binding-id", Usage: "原样使用指定 ID，不可跨账号或企业复用。省略时按企业、账号、设备、名称和渠道稳定推导，兼容本企业旧绑定", Trim: true},
			{Name: "location", Usage: "可选设备位置标识（如 office-mac）", Trim: true},
			{Name: "max-concurrency", Kind: LeafInt, Default: "1", Usage: "单 Runner 最大并发执行任务数（>=1），orca 渠道不填时为 8"},
			{Name: "channel", Default: "auto", Enum: channels, Usage: "本地 Agent 渠道（默认 auto 自动识别）", Trim: true},
			{Name: "orca-bot", Usage: "仅 orca 渠道。指定默认主 Orca Bot（名称或 ID，也可通过 DWS_ORCA_BOT 指定），默认复用其 Home 会话与默认模型，同时保留本机多 Bot 发现与按需调度。未指定 Bot 时使用普通 Orca Chat", Trim: true},
			{Name: "orca-agent", Usage: "仅 orca 渠道。默认走普通 Orca Chat（传 orca agent installed 中的 Agent ID，或设置 DWS_ORCA_AGENT），不可与 --orca-bot 同时指定。工作目录须已在本机 Orca 打开，审批由 Orca 管理", Trim: true},
			{Name: "agent-workdir", Usage: "Agent 工作目录；省略时默认取当前工作目录，仅向云端上报脱敏目录名", Trim: true},
			{Name: "agent-cmd", Usage: "custom 渠道可执行命令（无头一次性模式：问题作为末参，stdout 作为输出）", Trim: true},
			{Name: "agent-model", Usage: "默认使用本机 Agent 配置的模型。此参数优先于 DWS_AGENT_MODEL。Gemini API 需要具体模型名，可设置 GEMINI_MODEL 或本机 settings.json 的 model.name", Trim: true},
			{Name: "agent-timeout", Kind: LeafInt, Usage: "单次任务超时秒数（0 表示不限制，仍受任务 deadlineMs 约束）"},
			{Name: "agent-memory", Kind: LeafBool, Default: "true", Usage: "启用按会话持久化上下文以支持多轮续聊"},
			{Name: "agent-permission-mode", Enum: []string{"ask", "auto", "bypass"}, Usage: "Agent 权限模式。ask 为受限模式。auto 在工作目录里直接做，超出范围的操作由 Agent 自带的审核决定，适用于 codex、claudecode、qoder、qoderwork。bypass 不做检查"},
			{Name: "agent-approval-mode", Enum: []string{"ask", "yolo"}, Usage: "Agent 审批模式（ask 或 yolo）"},
			{Name: "yolo", Kind: LeafBool, Usage: "显式启用 Agent 最高本地执行权限模式"},
			{Name: daemonFlag, Kind: LeafBool, Usage: "在后台常驻：断线自动重连，macOS 登录后自动恢复。重复执行会用新参数替换原来的后台连接"},
			{Name: daemonSuperviseFlag, Kind: LeafBool, Usage: "internal", Hidden: true},
			{Name: daemonWorkerFlag, Kind: LeafBool, Usage: "internal", Hidden: true},
		},
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_connect",
				CanonicalPath:  "dev.runner_connect",
				CLIPath:        runnerCLIPath + " connect",
				PrimaryCLIPath: runnerCLIPath + " connect",
			},
			DryRun:      runnerPlanDryRun,
			Description: "向小钉注册本机 Runner、订阅非公开任务唤醒事件并在前台启动心跳与本地 Agent 执行闭环；执行前需用户明确确认。",
			Result:      runnerResultSpec(runnerConnectSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeComposite, Availability: contract.InterfaceAvailable, Reason: "向小钉云端注册本机 Runner、订阅内部任务唤醒事件并托管本地 Agent 执行与回传"},
			Selection: contract.SelectionSpec{
				AgentSummary: "注册并启动本机 LocalRunner 连接小钉云端",
				UseWhen:      []string{"把本机 Codex/Claude Code/OpenCode v1 和 v2/Qoder 等接入小钉云端调度"},
				AvoidWhen:    []string{"仅探测环境用 detect"},
				Examples:     []string{fmt.Sprintf("dws %s connect --type dq --channel codex --name WorkMac-Codex --dry-run --format json", runnerCLIPath)},
			},
		},
	})
}

func newRunnerListCommand() *cobra.Command {
	return NewLeafCommand(LeafSpec{
		PostMount:     deapAgentNoArgs,
		Use:           "list",
		Short:         "查看当前账号在所选企业的 Runner",
		Long:          "默认仅列出当前企业的在线节点，--include-offline 也显示离线和已停用的绑定。" + runnerOrganizationHelp,
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "read", Risk: "low", Confirmation: "not_required", Idempotency: "idempotent"},
		RunE:          withRunnerProfile(runRunnerList),
		Flags: []LeafFlag{
			{Name: "include-offline", Kind: LeafBool, Default: "false", Usage: "是否包含云端离线 Runner"},
		},
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_list",
				CanonicalPath:  "dev.runner_list",
				CLIPath:        runnerCLIPath + " list",
				PrimaryCLIPath: runnerCLIPath + " list",
			},
			Description: "查询当前账号在所选企业的 Runner 及其在线状态。",
			Result:      runnerResultSpec(runnerListSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeComposite, Availability: contract.InterfaceAvailable, Reason: "查询小钉云端已登记的 Runner 列表"},
			Parameters:  []contract.ParamDecl{{Name: "include-offline", Property: "includeOffline"}},
			Selection: contract.SelectionSpec{
				AgentSummary: "列出当前账号在所选企业的 Runner",
				UseWhen:      []string{"查看当前已注册的所有 Runner 在线状态或查找 bindingId"},
				AvoidWhen:    []string{"探测本机已安装 Agent 请使用 detect"},
				Examples:     []string{fmt.Sprintf("dws %s list --include-offline --format json", runnerCLIPath)},
			},
		},
	})
}

func newRunnerStatusCommand() *cobra.Command {
	return NewLeafCommand(LeafSpec{
		PostMount:     deapAgentNoArgs,
		Use:           "status",
		Short:         "查看本机后台常驻的 Runner",
		Long:          "列出这台电脑上用 connect --daemon 启动的 Runner。只读本机状态，不访问网络。",
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "read", Risk: "low", Confirmation: "not_required", Idempotency: "idempotent"},
		RunE:          runRunnerStatus,
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_status",
				CanonicalPath:  "dev.runner_status",
				CLIPath:        runnerCLIPath + " status",
				PrimaryCLIPath: runnerCLIPath + " status",
			},
			Description: "查看本机后台常驻 Runner 的连接状态、日志位置和登录后自动恢复设置。",
			Result:      runnerResultSpec(runnerStatusSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeComposite, Availability: contract.InterfaceAvailable, Reason: "读取本机后台 Runner 的状态文件"},
			Selection: contract.SelectionSpec{
				AgentSummary: "查看本机后台 Runner 的连接状态",
				UseWhen:      []string{"小钉找不到本机节点，或要确认后台连接是否正常"},
				AvoidWhen:    []string{"查看云端登记的所有节点用 list"},
				Examples:     []string{fmt.Sprintf("dws %s status --format json", runnerCLIPath)},
			},
		},
	})
}

func newRunnerStopCommand() *cobra.Command {
	return NewLeafCommand(LeafSpec{
		PostMount:     deapAgentNoArgs,
		Use:           "stop",
		Short:         "停止本机后台常驻的 Runner",
		Long:          "停止 connect --daemon 启动的 Runner，并取消登录后自动恢复。云端绑定保留，需要释放名额时用 unbind。",
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "write", Risk: "medium", Confirmation: "user_required", Idempotency: "idempotent"},
		RunE:          runRunnerStop,
		Flags: []LeafFlag{
			{Name: "name", Usage: "要停止的 Runner 名称；本机只有一个时可省略", Trim: true},
			{Name: "binding-id", Usage: "要停止的 Runner 绑定 ID；重名时使用", Trim: true},
		},
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_stop",
				CanonicalPath:  "dev.runner_stop",
				CLIPath:        runnerCLIPath + " stop",
				PrimaryCLIPath: runnerCLIPath + " stop",
			},
			DryRun:      runnerPlanDryRun,
			Description: "停止本机后台常驻的 Runner，并取消登录后自动恢复。",
			Result:      runnerResultSpec(runnerStopSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeComposite, Availability: contract.InterfaceAvailable, Reason: "停止本机后台 Runner 进程"},
			Parameters:  []contract.ParamDecl{{Name: "name", Property: "name"}, {Name: "binding-id", Property: "bindingId"}},
			Selection: contract.SelectionSpec{
				AgentSummary: "停止本机后台 Runner",
				UseWhen:      []string{"不再让小钉调度这台电脑"},
				AvoidWhen:    []string{"释放云端绑定名额用 unbind"},
				Examples:     []string{fmt.Sprintf("dws %s stop --name WorkMac-Orca --dry-run --format json", runnerCLIPath)},
			},
		},
	})
}

func newRunnerUnbindCommand() *cobra.Command {
	return NewLeafCommand(LeafSpec{
		PostMount:     deapAgentNoArgs,
		Use:           "unbind",
		Short:         "停用当前企业的 Runner 并释放名额",
		Long:          "用 --binding-id 或 --name 解绑节点。云端保留停用记录，同一账号在原企业可以重新连接。" + runnerOrganizationHelp,
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "destructive", Risk: "medium", Confirmation: "user_required", Idempotency: "idempotent"},
		RunE:          withRunnerProfile(runRunnerUnbind),
		Flags: []LeafFlag{
			{Name: "name", Usage: "要注销的 Runner 展示名称（从云端列表匹配）", Trim: true},
			{Name: "binding-id", Usage: "要注销的 Runner bindingId", Trim: true},
			{Name: "reason", Default: "unbind", Usage: "注销原因说明", Trim: true},
		},
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_unbind",
				CanonicalPath:  "dev.runner_unbind",
				CLIPath:        runnerCLIPath + " unbind",
				PrimaryCLIPath: runnerCLIPath + " unbind",
			},
			DryRun:      runnerPlanDryRun,
			Description: "向小钉云端注销指定 Runner；支持通过 --binding-id 或 --name 指定节点。",
			Result:      runnerResultSpec(runnerUnbindSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeComposite, Availability: contract.InterfaceAvailable, Reason: "调用小钉云端注销指定 Runner 绑定"},
			Parameters: []contract.ParamDecl{
				{Name: "binding-id", Property: "bindingId"},
				{Name: "reason", Property: "reason"},
			},
			Selection: contract.SelectionSpec{
				AgentSummary: "解绑并注销指定 Runner",
				UseWhen:      []string{"停用当前企业的闲置节点并释放名额"},
				AvoidWhen:    []string{"仅查询节点列表请使用 list"},
				Examples:     []string{fmt.Sprintf("dws %s unbind --name WorkMac-Codex --dry-run --format json", runnerCLIPath)},
			},
		},
	})
}

// ── Command implementations ──────────────────────────────────────────────────

func runRunnerDetect(cmd *cobra.Command, _ []string) error {
	detectedChannel, detectedBy := resolveConnectChannel("")
	channels := runnerSupportedChannels()
	if !slices.Contains(channels, detectedChannel) {
		detectedChannel = ""
		detectedBy = "undetected"
	}
	items := make([]map[string]any, 0, len(channels))
	installedChannels := make([]string, 0, len(channels))
	for _, ch := range channels {
		info := connectCliStatus(ch)
		info["channel"] = ch
		info["capabilities"] = runnerChannelCapabilities(ch)
		if installed, _ := info["installed"].(bool); installed {
			installedChannels = append(installedChannels, ch)
		}
		items = append(items, info)
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{
		"detectedChannel":   detectedChannel,
		"detectedBy":        detectedBy,
		"installedChannels": installedChannels,
		"items":             items,
	})
}

func resolveRunnerChannel(cmd *cobra.Command) (string, error) {
	requested := devAppStringFlag(cmd, "channel")
	if (requested == "" || requested == "auto") && devAppStringFlag(cmd, "agent-cmd") != "" {
		requested = "custom"
	}
	ch, _ := resolveConnectChannel(requested)
	if slices.Contains(runnerSupportedChannels(), ch) {
		return ch, nil
	}
	if requested == "" || requested == "auto" {
		for _, candidate := range []string{"codex", "claudecode", "opencode", "opencode2", "qoder", "qoderwork", "codebuddy", "workbuddy", "pi"} {
			info := connectCliStatus(candidate)
			if installed, _ := info["installed"].(bool); installed {
				// Only a real auto-connect may resolve the ambiguous alias.
				// Explicit channels retain their own version checks.
				if bin, ok := info["path"].(string); candidate == "opencode" && ok && !commandDryRun(cmd) && isOpencode2(bin) {
					return "opencode2", nil
				}
				return candidate, nil
			}
		}
	}
	return "", apperrors.NewValidation(fmt.Sprintf("未检测到受支持的本地 Agent，请通过 --channel 指定（可选：%s）", strings.Join(runnerSupportedChannels(), "|")))
}

// runnerAutoChannels can review risky steps themselves.
var runnerAutoChannels = []string{"codex", "claudecode", "qoder", "qoderwork"}

func parseRunnerAgentOptions(cmd *cobra.Command, channel string) (connectAgentOptions, error) {
	var opts connectAgentOptions
	var err error
	switch channel {
	case "paseo":
		opts, err = paseoOptions(cmd)
	case "agy":
		opts, err = agyOptions(cmd)
	default:
		if auto := devAppStringFlag(cmd, "agent-permission-mode") == "auto"; !auto {
			opts, err = connectAgentOptionsFromCommand(cmd)
		} else if !slices.Contains(runnerAutoChannels, channel) {
			err = apperrors.NewValidation("--agent-permission-mode auto 仅适用于 " + strings.Join(runnerAutoChannels, "、"))
		} else {
			opts = readConnectAgentOptions(cmd, false)
			opts.Auto = true
		}
	}
	if err != nil {
		return opts, apperrors.NormalizeValidation(err)
	}
	opts.Command = devAppStringFlag(cmd, "agent-cmd")
	if opts.Command == "" {
		opts.Command = strings.TrimSpace(os.Getenv("DWS_AGENT_CMD"))
	}
	permission := devAppStringFlag(cmd, "agent-permission-mode")
	approval := devAppStringFlag(cmd, "agent-approval-mode")
	if channel != "agy" {
		switch {
		case cmd.Flags().Changed("yolo") && !commandBoolFlag(cmd, "yolo"):
			opts.Yolo = false
		case permission != "":
			opts.Yolo = permission == "bypass"
		case approval != "":
			opts.Yolo = approval == "yolo"
		case cmd.Flags().Changed("yolo"):
			opts.Yolo = true
		case strings.TrimSpace(os.Getenv("DWS_AGENT_PERMISSION_MODE")) == "" && strings.TrimSpace(os.Getenv("DWS_AGENT_APPROVAL_MODE")) == "":
			opts.Yolo = false
		}
	}
	opts.CodexInitialPermissionMode = "ask"
	if channel == "paseo" {
		opts.CodexInitialPermissionMode = "paseo"
	} else if opts.Yolo {
		opts.CodexInitialPermissionMode = "bypass"
	} else if opts.Auto {
		opts.CodexInitialPermissionMode = "auto"
	}
	if channel == "custom" && opts.Command == "" {
		return opts, apperrors.NewValidation("custom 渠道必须通过 --agent-cmd 或 DWS_AGENT_CMD 指定可执行命令")
	}
	if channel != "custom" && opts.Command != "" {
		return opts, apperrors.NewValidation("指定 --agent-cmd 时请使用 --channel custom")
	}
	if opts.Timeout < 0 {
		return opts, apperrors.NewValidation("--agent-timeout 不能为负数")
	}
	if agent := devAppStringFlag(cmd, "orca-agent"); agent != "" {
		if channel != "orca" {
			return opts, apperrors.NewValidation("--orca-agent 仅适用于 --channel orca")
		}
		opts.OrcaAgent = agent
	}
	if bot := devAppStringFlag(cmd, "orca-bot"); bot != "" {
		if channel != "orca" {
			return opts, apperrors.NewValidation("--orca-bot 仅适用于 --channel orca")
		}
		opts.OrcaBot = bot
	}
	if channel == "orca" {
		if opts.OrcaTerminal != "" {
			return opts, apperrors.NewValidation("Runner 直接在 Orca 聊天里收发，不需要 DWS_ORCA_TERMINAL，请取消")
		}
		if opts.OrcaBot != "" && opts.OrcaAgent != "" {
			return opts, apperrors.NewValidation("请只选择 --orca-bot（默认主 Bot）或 --orca-agent（普通 Orca Chat），不要同时指定")
		}
		if opts.OrcaBot != "" && (!opts.Memory || opts.Model != "") {
			return opts, apperrors.NewValidation("Orca Bot 使用自己的默认模型并复用 Home 续聊，请移除 --agent-model / DWS_AGENT_MODEL 并保留 --agent-memory=true")
		}
		if cmd.Flags().Changed("yolo") || permission != "" || approval != "" || os.Getenv("DWS_AGENT_PERMISSION_MODE") != "" || os.Getenv("DWS_AGENT_APPROVAL_MODE") != "" {
			return opts, apperrors.NewValidation("Orca（含 Chat 与 Bots）的执行权限由本机 Orca 管理，请取消 DWS 权限参数")
		}
		opts.CodexInitialPermissionMode = "orca"
	}
	if channel == "t3code" {
		if err := rejectT3CodeOverrideFlags(cmd); err != nil {
			return opts, err
		}
		opts.CodexInitialPermissionMode = "t3code"
	}
	if opts.WorkDir == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			opts.WorkDir = wd
		}
	}
	if opts.WorkDir != "" {
		abs, absErr := filepath.Abs(opts.WorkDir)
		info, statErr := os.Stat(abs)
		if absErr != nil || statErr != nil || !info.IsDir() {
			return opts, apperrors.NewValidation("--agent-workdir 必须是存在的目录")
		}
		opts.WorkDir = abs
	}
	opts.ReplyCard = false
	opts.PrivateDiagnostics = true
	if channel == "orca" {
		return opts, validateOrcaOptions(opts)
	}
	if channel == "t3code" {
		return opts, validateT3CodeOptions(opts)
	}
	return opts, nil
}

func validateRunnerConnect(cmd *cobra.Command, _ []string) error {
	maxConc, _ := cmd.Flags().GetInt("max-concurrency")
	if maxConc <= 0 {
		return apperrors.NewValidation("--max-concurrency 必须大于等于 1")
	}
	if explicitDevice := devAppStringFlag(cmd, "device-id"); explicitDevice != "" && !validMachineString(explicitDevice) {
		return apperrors.NewValidation("无效的 --device-id")
	}
	if explicitBinding := devAppStringFlag(cmd, "binding-id"); explicitBinding != "" && !validMachineString(explicitBinding) {
		return apperrors.NewValidation("无效的 --binding-id")
	}
	channel, err := resolveRunnerChannel(cmd)
	if err != nil {
		return err
	}
	opts, err := parseRunnerAgentOptions(cmd, channel)
	if err == nil && !commandBoolFlag(cmd, "yes") && !commandDryRun(cmd) {
		fmt.Fprintf(cmd.ErrOrStderr(), "Runner 渠道 %s，权限 %s，工作目录 %q\n", channel, opts.CodexInitialPermissionMode, opts.WorkDir)
	}
	return err
}

func defaultRunnerDisplayName(channel string) string {
	host, err := runnerHostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "local"
	}
	host = strings.Split(strings.TrimSpace(host), ".")[0]
	return host + "-" + channel
}

func rejectRunnerWriteMock(cmd *cobra.Command) error {
	if commandBoolFlag(cmd, "mock") {
		return apperrors.NewValidation("dev runner 写操作不支持 --mock，请使用 --dry-run 预览计划",
			apperrors.WithReason("mock_not_supported"), apperrors.WithExecutionStarted(false))
	}
	return nil
}

// runnerMaxConcurrency also runs in the background worker, which replays the
// flags as they were typed, so a changed default reaches existing runners.
func runnerMaxConcurrency(cmd *cobra.Command, channel string) int {
	if channel == "orca" && !cmd.Flags().Changed("max-concurrency") {
		return runnerOrcaMaxConcurrency
	}
	maxConc, _ := cmd.Flags().GetInt("max-concurrency")
	return max(maxConc, 1)
}

func runRunnerConnect(cmd *cobra.Command, owner *runnerIdentity) (err error) {
	daemonWorker, connecting, reason := commandBoolFlag(cmd, daemonWorkerFlag), false, ""
	defer func() {
		if err != nil && daemonWorker && !connecting {
			if reason == "" {
				reason = runnerDaemonFailure(err)
			}
			noteRunnerStartFailure(runnerBinding{BindingID: devAppStringFlag(cmd, "binding-id")}, reason)
		}
	}()
	if err := rejectRunnerWriteMock(cmd); err != nil {
		return err
	}
	channel, err := resolveRunnerChannel(cmd)
	if err != nil {
		return err
	}
	opts, err := parseRunnerAgentOptions(cmd, channel)
	if err != nil {
		return err
	}
	name := devAppStringFlag(cmd, "name")
	if name == "" {
		name = defaultRunnerDisplayName(channel)
		if channel == "orca" && opts.OrcaBot != "" {
			name += "-home"
		} else if channel == "orca" && opts.OrcaAgent != "" {
			name += "-" + opts.OrcaAgent
		}
	}
	tags := splitCommaList(devAppStringFlag(cmd, "tags"))
	maxConc := runnerMaxConcurrency(cmd, channel)
	location := devAppStringFlag(cmd, "location")

	if commandDryRun(cmd) {
		deviceID := devAppStringFlag(cmd, "device-id")
		if deviceID == "" {
			deviceID = "<persisted-device-id>"
		}
		bindingID := devAppStringFlag(cmd, "binding-id")
		steps := []string{"register_runner", "subscribe_internal_event", "start_heartbeat_and_claim_loop"}
		if commandBoolFlag(cmd, daemonFlag) {
			steps = append(steps, "keep_running_in_background", "restore_after_login")
		}
		if bindingID == "" {
			bindingID = "<generated-at-connect>"
			steps = append([]string{"check_existing_binding_in_profile"}, steps...)
			if owner != nil && devAppStringFlag(cmd, "device-id") != "" {
				bindingID = deriveRunnerBindingID(owner.selector, deviceID, name, channel)
			}
		}
		return writeDWSMachinePlan(cmd, map[string]any{
			"organization":   owner.organization(),
			"profileHint":    "用 dws profile list 核对小钉企业，多个身份首次连接用 --profile <corpId:userId>。预览不查云端，默认 ID 实际连接时可能复用本企业旧绑定。",
			"status":         "planned",
			"permissionMode": opts.CodexInitialPermissionMode,
			"bindingId":      bindingID,
			"deviceId":       deviceID,
			"name":           name,
			"type":           devAppStringFlag(cmd, "type"),
			"target":         xiaodingRunnerTarget,
			"channel":        channel,
			"workspaceName":  sanitizeRunnerWorkspaceName(opts.WorkDir),
			"tags":           tags,
			"operations":     runnerChannelOperations(channel),
			"capabilities":   runnerChannelCapabilities(channel),
			"maxConcurrency": maxConc,
			"steps":          steps,
		})
	}

	if owner == nil {
		return apperrors.NewValidation("Runner 需要登录身份，请指定 --profile")
	}
	if channel == "orca" && opts.OrcaBot != "" {
		bot, err := resolveDefaultOrcaBot(cmd.Context(), opts)
		if err != nil {
			reason = "找不到 Orca 主 Bot，请确认 Orca 已打开"
			return err
		}
		opts.OrcaBot = bot.ID
		fmt.Fprintf(cmd.ErrOrStderr(), "Orca 默认主 Bot %q（Home · 默认模型），同时支持本机多 Bot 发现与按需调度。\n", bot.Name)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Runner 当前企业 %s。请与小钉所在企业核对，切换时用 dws profile list 查看并指定 --profile <corpId:userId>。\n", owner.organization())
	deviceID, err := employeeDeviceID(cmd.Context(), devAppStringFlag(cmd, "device-id"))
	if err != nil {
		return err
	}
	bindingID := devAppStringFlag(cmd, "binding-id")
	if bindingID == "" {
		bindingID, err = resolveDefaultRunnerBinding(cmd.Context(), owner, deviceID, name, channel)
		if err != nil {
			return err
		}
	}
	binding := runnerBinding{
		BindingID:      bindingID,
		DeviceID:       deviceID,
		Name:           name,
		Target:         xiaodingRunnerTarget,
		Channel:        channel,
		Location:       location,
		Tags:           tags,
		MaxConcurrency: maxConc,
		Profile:        owner.selector,
		Options:        opts,
	}

	if commandBoolFlag(cmd, daemonFlag) {
		return startRunnerDaemon(cmd, binding)
	}
	binding.Hello = newRunnerHello()
	if daemonWorker {
		binding.Health = newRunnerDaemonHealth(binding)
		binding.Hello = binding.Health.hello()
		clearDaemonEnv(runnerDaemonKey(binding.BindingID))
	}
	connecting = true

	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err = runnerWorkerFunc(ctx, binding)
	if daemonWorker {
		err = endRunnerDaemonWorker(binding, err)
	}
	if err != nil {
		return err
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{
		"organization":   owner.organization(),
		"bindingId":      binding.BindingID,
		"deviceId":       binding.DeviceID,
		"name":           binding.Name,
		"target":         binding.Target,
		"channel":        binding.Channel,
		"workspaceName":  sanitizeRunnerWorkspaceName(binding.Options.WorkDir),
		"tags":           binding.Tags,
		"maxConcurrency": binding.MaxConcurrency,
		"location":       binding.Location,
		"status":         "stopped",
	})
}

func runRunnerList(cmd *cobra.Command, owner *runnerIdentity) error {
	includeOffline := commandBoolFlag(cmd, "include-offline")
	remote, err := runnerNewBridgeClient().List(cmd.Context(), runnerListRequest{IncludeOffline: includeOffline})
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(remote.Runners))
	for _, r := range remote.Runners {
		items = append(items, map[string]any{
			"bindingId":       r.BindingID,
			"name":            r.Name,
			"channel":         r.Channel,
			"location":        r.Location,
			"workspaceName":   r.WorkspaceName,
			"state":           r.State,
			"online":          r.Online,
			"activeTasks":     r.ActiveTasks,
			"maxConcurrency":  r.MaxConcurrency,
			"tags":            r.Tags,
			"capabilities":    r.Capabilities,
			"lastHeartbeatMs": r.LastHeartbeatMs,
		})
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{
		"organization":   owner.organization(),
		"includeOffline": includeOffline,
		"items":          items,
	})
}

func runRunnerUnbind(cmd *cobra.Command, owner *runnerIdentity) error {
	if err := rejectRunnerWriteMock(cmd); err != nil {
		return err
	}
	name := devAppStringFlag(cmd, "name")
	bindingID := devAppStringFlag(cmd, "binding-id")
	reason := devAppStringFlag(cmd, "reason")
	if reason == "" {
		reason = "unbind"
	}
	if bindingID == "" && name == "" {
		return apperrors.NewValidation("请通过 --binding-id 或 --name 指定要解绑的 Runner")
	}

	if commandDryRun(cmd) {
		plannedID := bindingID
		steps := []string{"unregister_remote_runner"}
		if plannedID == "" {
			plannedID = "<resolved-from-remote>"
			steps = []string{"resolve_remote_binding_by_name", "unregister_remote_runner"}
		}
		return writeDWSMachinePlan(cmd, map[string]any{
			"organization": owner.organization(),
			"status":       "planned",
			"action":       "unbind",
			"bindingId":    plannedID,
			"name":         name,
			"reason":       reason,
			"steps":        steps,
		})
	}

	client := runnerNewBridgeClient()
	if bindingID == "" {
		remote, err := client.List(cmd.Context(), runnerListRequest{IncludeOffline: true})
		if err != nil {
			return err
		}
		var matched []runnerRemoteInfo
		for _, r := range remote.Runners {
			if r.Name == name {
				matched = append(matched, r)
			}
		}
		if len(matched) == 0 {
			return apperrors.NewValidation(fmt.Sprintf("未找到名为 %q 的 Runner", name), apperrors.WithReason("runner_not_found"))
		}
		if len(matched) > 1 {
			return apperrors.NewValidation(fmt.Sprintf("存在多个名为 %q 的 Runner，请改用 --binding-id 精确指定", name))
		}
		bindingID = matched[0].BindingID
	}

	resp, err := client.Unregister(cmd.Context(), runnerUnregisterRequest{
		BindingID: bindingID,
		Reason:    reason,
	})
	if err != nil && runnerErrorCode(err) != runnerErrRunnerNotFound {
		return err
	}
	state := resp.State
	if state == "" {
		state = "unregistered"
	}
	// A background runner on this computer would connect the node again.
	useRunnerDaemonDir()
	if _, statErr := os.Stat(filepath.Join(connectBaseDir(), runnerDaemonKey(bindingID))); statErr == nil {
		if _, err := stopRunnerDaemon(cmd.ErrOrStderr(), runnerDaemonKey(bindingID)); err != nil {
			return err
		}
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{
		"organization": owner.organization(),
		"bindingId":    bindingID,
		"name":         name,
		"state":        state,
		"unbound":      true,
	})
}
