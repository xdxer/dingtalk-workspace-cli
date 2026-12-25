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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/auth"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/corecmd/contract"
	apperrors "github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/errors"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/output"
)

// `runner setup` is the one command a new user needs. It decides what `connect`
// asks for and then runs the ordinary commands, so there is one way to connect.
// Running it again repairs the node, or moves it to an upgraded dws, with the
// settings it had.

const (
	runnerSkillName      = "dingtalk-runner"
	runnerSetupOpenOrca  = 60 * time.Second
	runnerSetupTries     = 3
	runnerSetupRetryWait = 5 * time.Second
	runnerSetupTrialWait = 2 * time.Minute
	runnerSetupFolder    = "Xiaoding"
)

// Settings of other channels that `connect` refuses for an Orca Bot, which uses
// its own model and permissions.
var runnerSetupOrcaConflicts = []string{
	"DWS_AGENT_MODEL", "DWS_AGENT_PERMISSION_MODE", "DWS_AGENT_APPROVAL_MODE", "DWS_ORCA_TERMINAL", orcaAgentEnv,
}

var (
	// /dev/null, which agents and scripts pass, is a device but nobody answers.
	runnerSetupInteractive = func() bool { return isatty.IsTerminal(os.Stdin.Fd()) }
	runnerSetupHome        = os.UserHomeDir
	runnerSetupInstalled   = func(channel string) bool {
		installed, _ := connectCliStatus(channel)["installed"].(bool)
		return installed
	}
	// runnerSetupTrial asks the Agent for one word, the way a task will reach it.
	runnerSetupTrial = func(ctx context.Context, channel, workDir string) error {
		ctx, cancel := context.WithTimeout(context.WithValue(ctx, runnerTurnKey{}, runnerTurn{}), runnerSetupTrialWait)
		defer cancel()
		fwd, err := runnerNewForwarder(ctx, runnerBinding{Channel: channel, BindingID: "setup-trial",
			Options: connectAgentOptions{WorkDir: workDir, Auto: true, CodexInitialPermissionMode: "auto"}})
		if err != nil {
			return err
		}
		if closer, ok := fwd.(forwarderCloser); ok {
			defer func() { _ = closer.close() }()
		}
		_, err = fwd.forward(ctx, "", "连接测试。不要使用工具，只回复 ok")
		return err
	}
	// runnerSetupDWS runs this same dws binary.
	runnerSetupDWS = func(ctx context.Context, env []string, in io.Reader, errOut io.Writer, args ...string) error {
		exe, err := daemonExecutable()
		if err != nil {
			return err
		}
		c := exec.CommandContext(ctx, exe, args...)
		c.Env, c.Stdin, c.Stderr = env, in, errOut
		return c.Run()
	}
)

const runnerSetupSchema = `{"type":"object","properties":{"name":{"type":"string","description":"Runner 展示名称"},"bindingId":{"type":"string","description":"Runner 绑定 ID"},"channel":{"type":"string","description":"本地 Agent 渠道"},"workDir":{"type":"string","description":"Agent 工作目录，仅首次接入"},"state":{"type":"string","description":"connected 已连接，reconnecting 正在重连，stopped 前台连接已结束"},"lastError":{"type":"string","description":"还没连上的原因"},"autostart":{"type":"boolean","description":"登录后是否自动恢复"},"orcaNotify":{"type":"string","description":"Orca 主动通知 on 或 off"},"skill":{"type":"boolean","description":"本机 Agent 的小钉技能是否装好"},"logPath":{"type":"string","description":"日志路径"}}}`

func newRunnerSetupCommand() *cobra.Command {
	channels := append([]string{"auto"}, runnerSupportedChannels()...)
	return NewLeafCommand(LeafSpec{
		PostMount: deapAgentNoArgs,
		Use:       "setup",
		Short:     "一键把这台电脑接入小钉",
		Long: "自动选择本机 Agent（装了 Orca 就用 Orca Bot，否则用第一个能正常回答的 Codex、Claude Code 或 Qoder），在后台连接小钉，并安装技能。没有登录时会先引导登录，Orca 没打开时会先打开它。\n" +
			"在项目目录里执行，Agent 就在这个项目里工作。在别处执行，用主目录下的 Xiaoding 文件夹。Windows 上连接占用当前窗口。\n" +
			"可以重复执行：连接异常、升级 dws 之后再执行一次，会沿用原来的节点和设置。" + runnerOrganizationHelp,
		Example: "  dws dev runner setup\n" +
			"  dws dev runner setup --orca-bot '<主 Bot 名>'\n" +
			"  dws dev runner setup --channel codex",
		OutputRollout: output.RolloutUnifiedActive,
		Safety:        contract.SafetySpec{Effect: "write", Risk: "high", Confirmation: "user_required", Idempotency: "idempotent"},
		Validate:      validateRunnerSetup,
		RunE:          runRunnerSetup,
		Flags: []LeafFlag{
			{Name: "channel", Default: "auto", Enum: channels, Usage: "本地 Agent 渠道，默认自动选择", Trim: true},
			{Name: "orca-bot", Usage: "默认主 Orca Bot（名称或 ID），有多个 Bot 时用它指定", Trim: true},
			{Name: "agent-workdir", Usage: "Agent 工作目录。默认用当前项目，不在项目里时用 ~/Xiaoding", Trim: true},
			{Name: "name", Usage: "节点名称，这台电脑上有多个后台连接时用它指定", Trim: true},
		},
		Contract: LeafContract{
			Identity: contract.ToolIdentitySpec{
				ProductID:      "dev",
				Name:           "runner_setup",
				CanonicalPath:  "dev.runner_setup",
				CLIPath:        runnerCLIPath + " setup",
				PrimaryCLIPath: runnerCLIPath + " setup",
			},
			DryRun:      runnerPlanDryRun,
			Description: "自动选择本机 Agent，在后台把这台电脑接入小钉，并安装技能。可重复执行，用来修复连接或在升级 dws 后更新后台进程。",
			Result:      runnerResultSpec(runnerSetupSchema),
			Interface:   &contract.InterfaceSpec{Mode: contract.InterfaceModeComposite, Availability: contract.InterfaceAvailable, Reason: "编排登录、后台连接和技能安装"},
			Parameters: []contract.ParamDecl{
				{Name: "channel", Property: "channel"}, {Name: "orca-bot", Property: "orcaBot"}, {Name: "agent-workdir", Property: "agentWorkdir"}, {Name: "name", Property: "name"},
			},
			Selection: contract.SelectionSpec{
				AgentSummary: "一键把这台电脑接入小钉",
				UseWhen:      []string{"第一次接入小钉，或连接异常、升级 dws 后要重新连上"},
				AvoidWhen:    []string{"要自定义工作目录、模型或权限时用 connect"},
				Examples:     []string{fmt.Sprintf("dws %s setup --dry-run --format json", runnerCLIPath)},
			},
		},
	})
}

func validateRunnerSetup(cmd *cobra.Command, _ []string) error {
	if os.Getenv(runnerTaskEnv) != "" {
		return apperrors.NewValidation("这里正在执行小钉派来的任务，重新接入会中断它。请主人在自己的终端里执行")
	}
	if channel := devAppStringFlag(cmd, "channel"); devAppStringFlag(cmd, "orca-bot") != "" && channel != "auto" && channel != "orca" {
		return apperrors.NewValidation("--orca-bot 仅适用于 --channel orca")
	}
	return nil
}

func runRunnerSetup(cmd *cobra.Command, _ []string) error {
	if err := rejectRunnerWriteMock(cmd); err != nil {
		return err
	}
	channel, bot, name := devAppStringFlag(cmd, "channel"), devAppStringFlag(cmd, "orca-bot"), devAppStringFlag(cmd, "name")
	if channel == "auto" {
		channel = ""
	}
	if bot != "" {
		channel = "orca"
	}
	saved, err := savedRunner(channel, name)
	if err != nil {
		return err
	}
	if saved != nil {
		channel = saved.Channel
	}
	workDir := devAppStringFlag(cmd, "agent-workdir")
	if workDir == "" && saved == nil {
		workDir = runnerSetupWorkDir()
	}
	if saved == nil && channel != "orca" {
		if channel, err = runnerSetupChannel(cmd, channel, workDir); err != nil {
			return err
		}
	}
	if commandDryRun(cmd) {
		steps := []string{"sign_in_if_needed", "connect_in_background", "restore_after_login", "install_skills"}
		if !daemonDetachEnabled {
			steps = []string{"sign_in_if_needed", "install_skills", "connect_in_this_window"}
		}
		if channel == "orca" {
			steps = append([]string{"open_orca_if_needed", "choose_default_bot"}, steps...)
		}
		return writeDWSMachinePlan(cmd, map[string]any{
			"status": "planned", "channel": channel, "reusesNode": saved != nil, "steps": steps,
		})
	}

	args := []string{"dev", "runner", "connect", "--channel=" + channel}
	switch {
	case saved != nil && len(saved.Args) > 0:
		args = runnerReconnectArgs(saved.Args)
	case saved != nil:
		// Started by a dws that did not keep its arguments.
		args = append(args, "--binding-id="+saved.ClientID, "--name="+saved.Name)
	case name != "":
		args = append(args, "--name="+name)
	}
	env := os.Environ()
	if channel == "orca" {
		bots, err := runnerSetupBots(cmd)
		if err != nil {
			return err
		}
		// A node that runs plain Orca chats keeps doing so unless a Bot is named.
		if bot != "" || saved == nil || len(saved.Args) == 0 {
			chosen, err := chooseRunnerSetupBot(cmd, bots, bot)
			if err != nil {
				return err
			}
			args = append(args, "--orca-agent=", "--orca-bot="+chosen.ID)
		}
		if hasRunnerArg(args, "orca-bot") {
			env = slices.DeleteFunc(env, func(kv string) bool {
				key, _, _ := strings.Cut(kv, "=")
				return slices.Contains(runnerSetupOrcaConflicts, key)
			})
		}
		// Bots work in their own folders. This one outlives the folder the command
		// happens to run in.
		if home, err := runnerSetupHome(); err == nil && saved == nil && !cmd.Flags().Changed("agent-workdir") {
			workDir = ""
			if orca := filepath.Join(home, ".orca"); isDir(orca) {
				workDir = orca
			}
		}
	} else if saved == nil && slices.Contains(runnerAutoChannels, channel) {
		args = append(args, "--agent-permission-mode=auto")
		fmt.Fprintf(cmd.ErrOrStderr(), "%s 会在 %s 里直接干活，超出范围的操作由它自带的审核决定。\n", agentSpecs[channel].app, workDir)
	}
	if workDir != "" {
		args = append(args, "--agent-workdir="+workDir)
	}
	if profile := auth.RuntimeProfile(); profile != "" {
		args = append(args, "--profile="+profile)
	}
	args = append(args, "--yes")
	if daemonDetachEnabled {
		args = append(args, "--daemon")
	}

	skill := installRunnerSkill(cmd, env)
	if err := runnerSetupConnect(cmd, env, args); err != nil {
		return err
	}
	if !daemonDetachEnabled {
		return writeDWSMachineEnvelope(cmd, map[string]any{"channel": channel, "workDir": workDir, "state": "stopped", "autostart": false, "skill": skill})
	}
	node, err := connectedRunner(channel, args)
	if err != nil {
		return err
	}
	if node.State != "connected" && node.LastError != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "还没连上的原因：%s。处理后会自动连上，不用再执行一次。\n", node.LastError)
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{
		"name": node.Name, "bindingId": node.BindingID, "channel": channel, "workDir": workDir, "state": node.State, "lastError": node.LastError,
		"autostart": node.Autostart, "orcaNotify": node.Notify, "skill": skill, "logPath": node.LogPath,
	})
}

// savedRunner finds the background node that setup should repair.
func savedRunner(channel, name string) (*daemonState, error) {
	useRunnerDaemonDir()
	entries, err := os.ReadDir(connectBaseDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, apperrors.NewInternal("read runner daemons: " + err.Error())
	}
	var found []*daemonState
	for _, entry := range entries {
		st, err := readDaemonState(filepath.Join(connectBaseDir(), entry.Name()))
		if err != nil || st == nil || st.ClientID == "" || channel != "" && st.Channel != channel || name != "" && st.Name != name {
			continue
		}
		found = append(found, st)
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	}
	return nil, apperrors.NewValidation("这台电脑上有多个后台连接，请用 --name 指定要修复的那个，名称看 dws dev runner status")
}

// runnerReconnectArgs turns the supervisor's arguments back into the command that
// started it. Every start pins the settings once more, so only the last one of
// each stays.
func runnerReconnectArgs(args []string) []string {
	var out []string
	for i, a := range args {
		key, _, pinned := strings.Cut(a, "=")
		if a == "--"+daemonSuperviseFlag || a == "--yes" || pinned && strings.HasPrefix(key, "--") &&
			slices.ContainsFunc(args[i+1:], func(later string) bool { return strings.HasPrefix(later, key+"=") }) {
			continue
		}
		out = append(out, a)
	}
	return out
}

func hasRunnerArg(args []string, name string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return a == "--"+name || strings.HasPrefix(a, "--"+name+"=") })
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// runnerSetupChannel settles which Agent takes the tasks. An installed Agent may
// be signed out or cut off from its model, which would only show with the first
// task, so the first one that answers wins.
func runnerSetupChannel(cmd *cobra.Command, named, workDir string) (string, error) {
	if named == "" && orcaBotLocalEnabled() && runnerSetupInstalled("orca") {
		return "orca", nil
	}
	if cmd.Flags().Changed("agent-workdir") && !isDir(workDir) {
		return "", apperrors.NewValidation("--agent-workdir 必须是存在的目录")
	}
	if !commandDryRun(cmd) {
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			return "", apperrors.NewValidation("工作目录建不出来：" + err.Error())
		}
	}
	candidates := []string{named}
	if named == "" {
		candidates = slices.DeleteFunc(slices.Clone(runnerAutoChannels), func(ch string) bool { return !runnerSetupInstalled(ch) })
		// The Agent that runs this command comes first.
		if host, _ := resolveConnectChannel(""); slices.Contains(candidates, host) {
			candidates = append([]string{host}, slices.DeleteFunc(candidates, func(ch string) bool { return ch == host })...)
		} else if host != "" || len(candidates) == 0 {
			ch, err := resolveRunnerChannel(cmd)
			if err != nil {
				return "", apperrors.NewValidation("没有找到能用的本机 Agent。请先装好并登录 Codex、Qoder 或 Claude Code 中的一个，再执行一次 dws dev runner setup")
			}
			return ch, nil
		}
	}
	if commandDryRun(cmd) || !slices.Contains(runnerAutoChannels, candidates[0]) {
		return candidates[0], nil
	}
	for _, ch := range candidates {
		app := agentSpecs[ch].app
		fmt.Fprintf(cmd.ErrOrStderr(), "正在确认 %s 能正常回答…\n", app)
		if err := runnerSetupTrial(cmd.Context(), ch, workDir); err == nil {
			return ch, nil
		} else if cmd.Context().Err() != nil {
			return "", cmd.Context().Err()
		}
		bin, _ := connectCliStatus(ch)["path"].(string)
		if bin == "" {
			bin = agentSpecs[ch].bins[0]
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "%s 没有回答。请在终端运行 %s，登录并确认能正常对话。\n", app, bin)
	}
	return "", apperrors.NewValidation("本机 Agent 还不能回答，处理办法见上面。好了再执行一次 dws dev runner setup")
}

// runnerSetupWorkDir is the project the command runs in. Anywhere else, most
// often the home folder, the Agent gets a folder of its own instead of
// everything the owner has.
func runnerSetupWorkDir() string {
	home, _ := runnerSetupHome()
	if dir, err := os.Getwd(); err == nil {
		for ; dir != home && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
				return dir
			}
		}
	}
	return filepath.Join(home, runnerSetupFolder)
}

// runnerSetupBots lists the local Bots and opens Orca first when it is closed.
func runnerSetupBots(cmd *cobra.Command) ([]runnerOrcaBotInfo, error) {
	argv, env, err := orcaResolveExecAgent("orca")
	if err != nil {
		return nil, err
	}
	f := &orcaForwarder{localRunner: true, bin: argv[0], env: env}
	status, bots := f.listAllLocalBots(cmd.Context())
	if status == "unavailable" {
		fmt.Fprintln(cmd.ErrOrStderr(), "Orca 还没打开，正在打开…")
		ctx, cancel := context.WithTimeout(cmd.Context(), runnerSetupOpenOrca)
		f.call(ctx, []string{"open"})
		cancel()
		status, bots = f.listAllLocalBots(cmd.Context())
	}
	switch status {
	case "unavailable":
		return nil, apperrors.NewValidation("Orca 没有响应。请打开 Orca，再执行一次 dws dev runner setup")
	case "disabled":
		return nil, apperrors.NewValidation("Orca 还没启用 Bots。请在 Orca 的 Settings › Bots 里打开并创建一个 Bot，再执行一次 dws dev runner setup")
	}
	return bots, nil
}

// chooseRunnerSetupBot settles which Bot answers by default. It never guesses
// between several.
func chooseRunnerSetupBot(cmd *cobra.Command, bots []runnerOrcaBotInfo, selector string) (runnerOrcaBotInfo, error) {
	active := slices.DeleteFunc(slices.Clone(bots), func(b runnerOrcaBotInfo) bool { return b.Paused })
	if selector == "" && len(active) > 1 && runnerSetupInteractive() {
		return askRunnerSetupBot(cmd, active)
	}
	bot, err := chooseDefaultOrcaBot(bots, selector)
	if err != nil {
		return bot, apperrors.NewValidation(err.Error())
	}
	return bot, nil
}

func askRunnerSetupBot(cmd *cobra.Command, bots []runnerOrcaBotInfo) (runnerOrcaBotInfo, error) {
	w := cmd.ErrOrStderr()
	fmt.Fprintln(w, "小钉的消息默认交给哪个 Bot？")
	for i, b := range bots {
		fmt.Fprintf(w, "  %d. %s\n", i+1, b.Name)
	}
	line, err := connectPromptLine(bufio.NewReader(cmd.InOrStdin()), w, "输入序号：")
	if err != nil {
		return runnerOrcaBotInfo{}, err
	}
	n, err := strconv.Atoi(line)
	if err != nil || n < 1 || n > len(bots) {
		return runnerOrcaBotInfo{}, apperrors.NewValidation(fmt.Sprintf("没有序号 %q，请重新执行并输入 1 到 %d", line, len(bots)))
	}
	return bots[n-1], nil
}

// runnerSetupConnect signs in when needed and rides out a short network failure.
// A failed try leaves a running node as it was.
func runnerSetupConnect(cmd *cobra.Command, env, args []string) error {
	signedIn := false
	signIn := func() error {
		signedIn = true
		if !runnerSetupInteractive() {
			return apperrors.NewAuth("还没有登录，或登录已失效。请先执行 dws auth login，再执行一次 dws dev runner setup")
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "先登录钉钉，请选择小钉所在的企业。")
		if err := runnerSetupDWS(cmd.Context(), env, cmd.InOrStdin(), cmd.ErrOrStderr(), "auth", "login"); err != nil {
			return apperrors.NewAuth("登录没有完成，请重新执行 dws dev runner setup")
		}
		return nil
	}
	if _, err := runnerCurrentOwner(); errors.Is(err, auth.ErrTokenDataNotFound) {
		if err := signIn(); err != nil {
			return err
		}
	}
	if daemonDetachEnabled {
		fmt.Fprintln(cmd.ErrOrStderr(), "正在连接小钉，最多等一分钟…")
	} else {
		fmt.Fprintln(cmd.ErrOrStderr(), "正在连接小钉。这个系统还不能留在后台，请保持这个窗口打开，按 Ctrl+C 结束。")
	}
	for try := 1; ; try++ {
		err := runnerSetupDWS(cmd.Context(), env, nil, cmd.ErrOrStderr(), args...)
		if err == nil || cmd.Context().Err() != nil {
			return cmd.Context().Err()
		}
		var exit interface{ ExitCode() int }
		code := -1
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		switch {
		case code == apperrors.ExitCodeAuth && !signedIn:
			if err := signIn(); err != nil {
				return err
			}
		case code == apperrors.ExitCodeValidation || try >= runnerSetupTries:
			return apperrors.NewValidation("没有连上，原因见上一行。处理后再执行一次 dws dev runner setup", apperrors.WithReason("runner_setup_not_connected"))
		default:
			helperSleep(runnerSetupRetryWait)
		}
	}
}

// connectedRunner reads back the node that connect has just started.
func connectedRunner(channel string, args []string) (runnerDaemonInfo, error) {
	items, err := listRunnerDaemons()
	if err != nil {
		return runnerDaemonInfo{}, err
	}
	var newest runnerDaemonInfo
	for _, item := range items {
		if slices.Contains(args, "--binding-id="+item.BindingID) {
			return item, nil
		}
		if item.Channel == channel && item.Pid > 0 && (newest.Pid == 0 || item.UptimeSec < newest.UptimeSec) {
			newest = item
		}
	}
	if newest.Pid == 0 {
		return newest, apperrors.NewInternal("后台连接没有启动，请查看 dws dev runner status")
	}
	return newest, nil
}

func runnerSkillDir() string {
	home, err := runnerSetupHome()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".agents", "skills", runnerSkillName)
}

func runnerSkillInstalled() bool { return isDir(runnerSkillDir()) }

// installRunnerSkill teaches local Agents, and every Orca Bot, how to answer
// Xiaoding. A node without it still takes tasks, so a failure is only reported.
func installRunnerSkill(cmd *cobra.Command, env []string) bool {
	err := runnerSetupDWS(cmd.Context(), env, nil, io.Discard, "skill", "setup", "--mode", "multi", "-s", "runner", "-s", "shared", "-s", "event", "--yes")
	if err != nil || !runnerSkillInstalled() {
		fmt.Fprintln(cmd.ErrOrStderr(), "技能没有装上，不影响接单。稍后执行 dws skill setup -s runner -s shared -s event。")
		return false
	}
	home, _ := runnerSetupHome()
	bots, _ := filepath.Glob(filepath.Join(home, ".orca", "bots", "*", "skills"))
	for _, dir := range bots {
		// An existing entry may be the Bot's own version.
		if err := os.Symlink(runnerSkillDir(), filepath.Join(dir, runnerSkillName)); err != nil && !errors.Is(err, os.ErrExist) {
			fmt.Fprintf(cmd.ErrOrStderr(), "Bot 目录 %s 没有装上技能：%v\n", filepath.Base(filepath.Dir(dir)), err)
		}
	}
	return true
}
