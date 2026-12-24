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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	apperrors "github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/errors"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/output"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/pkg/config"
)

// A background LocalRunner is the foreground runner under the supervisor in
// connect_daemon.go. It keeps retrying while the network or Orca is away. On
// macOS launchd also starts it at login and checks every few minutes, so a
// killed supervisor comes back. Only `runner stop`, or the owner revoking the
// node, ends it.

const (
	runnerDaemonReadyTimeout = 45 * time.Second
	runnerAutostartPrefix    = "com.dingtalk.dws.runner."
	runnerAutostartCheckSecs = 300
)

var (
	runnerDaemonAutostartDir = func() string {
		home, err := os.UserHomeDir()
		if err != nil || runtime.GOOS != "darwin" {
			return ""
		}
		return filepath.Join(home, "Library", "LaunchAgents")
	}
	runnerLaunchctl = func(args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "launchctl", args...).Run()
	}
	// runnerDaemonCommandLine guards against a pid reused after a reboot.
	runnerDaemonCommandLine = func(pid int) (string, error) {
		out, err := daemonCommand("ps", "-ww", "-o", "command=", "-p", fmt.Sprint(pid)).Output()
		return string(out), err
	}
)

func runnerDaemonKey(bindingID string) string { return sanitizeLockID(bindingID) }

func runnerDaemonRoot() string { return filepath.Join(runnerConfigDir(), "runner-daemon") }

// useRunnerDaemonDir files runner daemons apart from robot connectors, whose
// list and stop commands must not pick them up.
func useRunnerDaemonDir() { connectDaemonDirOverride = runnerDaemonRoot() }

func runnerSupervisorRunning(st *daemonState) bool {
	if st == nil || st.Pid <= 0 || !daemonProcessAlive(st.Pid) {
		return false
	}
	command, err := runnerDaemonCommandLine(st.Pid)
	return err != nil || strings.Contains(command, "--"+daemonSuperviseFlag)
}

// superviseRunner is what both `--daemon` and launchd start. Only one supervisor
// per binding stays; a check that finds it running exits.
func superviseRunner(cmd *cobra.Command) error {
	useRunnerDaemonDir()
	dir, err := connectDaemonDir(strings.TrimSpace(os.Getenv("DWS_CONNECT_DAEMON_DIRKEY")))
	if err != nil {
		return apperrors.NewInternal("resolve runner daemon dir: " + err.Error())
	}
	if st, _ := readDaemonState(dir); !runnerSupervisorRunning(st) || st.Pid == os.Getpid() {
		stopOrphanRunnerWorker(dir)
		if err := runSupervisor(cmd); err != nil {
			return err
		}
	}
	// Nobody reads this output. The result only tells the framework, and through
	// it launchd, that the command ended well.
	cmd.SetOut(io.Discard)
	return output.StoreResult(cmd.Context(), output.Success(map[string]any{"status": "ok"}))
}

// stopOrphanRunnerWorker ends a worker whose supervisor was killed.
func stopOrphanRunnerWorker(dir string) {
	hb, _ := readConnectHeartbeat(dir)
	if hb == nil || hb.Pid <= 0 || !daemonProcessAlive(hb.Pid) {
		return
	}
	if command, err := runnerDaemonCommandLine(hb.Pid); err != nil || !strings.Contains(command, "--"+daemonWorkerFlag) {
		return
	}
	proc, err := daemonFindProcess(hb.Pid)
	if err != nil {
		return
	}
	_ = daemonSignalProcess(proc, syscall.SIGTERM)
	for deadline := daemonNow().Add(daemonStopTimeout); daemonNow().Before(deadline); helperSleep(200 * time.Millisecond) {
		if !daemonProcessAlive(hb.Pid) {
			return
		}
	}
	_ = daemonSignalProcess(proc, syscall.SIGKILL)
}

// startRunnerDaemon replaces any daemon of the same binding, so running the
// command again after an upgrade or a settings change is enough.
func startRunnerDaemon(cmd *cobra.Command, binding runnerBinding) error {
	if !daemonDetachEnabled {
		return apperrors.NewValidation("当前系统不支持 --daemon，请在前台运行，或交给系统的服务管理工具")
	}
	useRunnerDaemonDir()
	key := runnerDaemonKey(binding.BindingID)
	dir, err := connectDaemonDir(key)
	if err != nil {
		return apperrors.NewInternal("create runner daemon dir: " + err.Error())
	}
	if _, err := stopRunnerDaemon(cmd.ErrOrStderr(), key); err != nil {
		return err
	}
	exe, err := daemonExecutable()
	if err != nil {
		return apperrors.NewInternal("resolve executable: " + err.Error())
	}

	args := runnerSuperviseArgs(os.Args[1:], binding)
	settings := runnerDaemonEnv(key, binding)
	env := os.Environ()
	for _, kv := range settings {
		env = append(env, kv[0]+"="+kv[1])
	}
	logPath := daemonLogPath(dir)
	pid, err := launchSupervisor(exe, args, env, logPath)
	if err != nil {
		return err
	}
	state := "connecting"
	for deadline := daemonNow().Add(runnerDaemonReadyTimeout); daemonNow().Before(deadline); helperSleep(500 * time.Millisecond) {
		if hb, _ := readConnectHeartbeat(dir); hb != nil && hb.ConnectedUnix > 0 {
			state = "connected"
			break
		}
	}
	// Only now, so that the first check finds the supervisor above.
	autostart := true
	if err := writeRunnerAutostart(key, exe, args, settings, binding.Options.WorkDir, logPath); err != nil {
		autostart = false
		fmt.Fprintf(cmd.ErrOrStderr(), "没有设置登录后自动连接：%v。重启电脑后请再执行一次同一条命令。\n", err)
	}
	fmt.Fprint(cmd.ErrOrStderr(), runnerDaemonGuide(state, binding))
	return writeDWSMachineEnvelope(cmd, map[string]any{
		"bindingId":      binding.BindingID,
		"deviceId":       binding.DeviceID,
		"name":           binding.Name,
		"target":         binding.Target,
		"channel":        binding.Channel,
		"workspaceName":  sanitizeRunnerWorkspaceName(binding.Options.WorkDir),
		"tags":           binding.Tags,
		"maxConcurrency": binding.MaxConcurrency,
		"location":       binding.Location,
		"status":         state,
		"pid":            pid,
		"logPath":        logPath,
		"autostart":      autostart,
	})
}

func runnerDaemonGuide(state string, binding runnerBinding) string {
	var b strings.Builder
	if state == "connected" {
		fmt.Fprintf(&b, "「%s」已在后台连接，可以关掉这个窗口。\n", binding.Name)
	} else {
		fmt.Fprintf(&b, "「%s」还没连上，后台会一直重试。原因看 dws dev runner status。\n", binding.Name)
	}
	if state == "connected" && binding.Options.OrcaBot != "" {
		b.WriteString("在小钉单聊里试一句：让我所有 Bots 报道一下\n")
	}
	b.WriteString("让本机 Agent 会用小钉（交回结果、请你拍板、主动通知）：dws skill setup\n" +
		"查看状态：dws dev runner status　停止：dws dev runner stop\n")
	return b.String()
}

// runnerSuperviseArgs pins what the parent resolved, so a later change of the
// default profile or host name cannot move the daemon to another binding.
func runnerSuperviseArgs(args []string, binding runnerBinding) []string {
	out := buildSuperviseArgs(args)
	for _, pin := range [][2]string{
		{"profile", binding.Profile}, {"binding-id", binding.BindingID}, {"device-id", binding.DeviceID},
		{"name", binding.Name}, {"channel", binding.Channel}, {"agent-workdir", binding.Options.WorkDir},
		{"orca-bot", binding.Options.OrcaBot},
	} {
		if pin[1] != "" {
			out = append(out, "--"+pin[0]+"="+pin[1])
		}
	}
	return append(out, "--yes")
}

func runnerDaemonEnv(key string, binding runnerBinding) [][2]string {
	env := [][2]string{
		{"DWS_CONNECT_DAEMON_DIRKEY", key},
		{"DWS_CONNECT_DAEMON_DIR", runnerDaemonRoot()},
		{"DWS_CONNECT_DAEMON_CLIENTID", binding.BindingID},
		{"DWS_CONNECT_DAEMON_CHANNEL", binding.Channel},
		{"DWS_CONNECT_DAEMON_ALWAYSON", "true"},
		{daemonPersistentEnv, "true"},
		{daemonNameEnv, binding.Name},
	}
	// Around the clock, a message after every desktop chat turn is noise. Bots
	// report through items instead. An explicit setting still wins.
	turns := strings.TrimSpace(os.Getenv(orcaChatTurnNotifyEnv))
	if turns == "" {
		turns = "0"
	}
	return append(env, [2]string{orcaChatTurnNotifyEnv, turns})
}

// newRunnerDaemonHealth reports a supervised worker to `runner status`.
func newRunnerDaemonHealth(binding runnerBinding) *connectHealth {
	useRunnerDaemonDir()
	dir, err := connectDaemonDir(runnerDaemonKey(binding.BindingID))
	if err != nil {
		return nil
	}
	now := time.Now().Unix()
	h := &connectHealth{dir: dir, hb: connectHeartbeat{
		Pid: os.Getpid(), Channel: binding.Channel, ClientID: binding.BindingID, StartUnix: now, UpdatedUnix: now,
	}}
	// Keep the reason of the last failure visible until this attempt connects.
	if prev, _ := readConnectHeartbeat(dir); prev != nil {
		h.hb.LastError, h.hb.LastErrorUnix = prev.LastError, prev.LastErrorUnix
	}
	h.start(context.Background())
	return h
}

// endRunnerDaemonWorker decides whether the supervisor should reconnect: any
// error means yes. A node the owner revoked must stay away until they connect it
// again.
func endRunnerDaemonWorker(binding runnerBinding, err error) error {
	if runnerErrorCode(err) == runnerErrRunnerRevoked {
		fmt.Fprintln(os.Stderr, "节点已被解绑，后台连接停止。需要时重新执行 dws dev runner connect --daemon。")
		_ = removeRunnerAutostart(runnerDaemonKey(binding.BindingID))
		return nil
	}
	if err == nil {
		err = errors.New("runner worker interrupted")
	}
	binding.Health.onError(errors.New(runnerDaemonFailure(err)))
	_ = binding.Health.flush()
	return err
}

// runnerDaemonFailure is what `runner status` shows. Raw errors may carry
// internal addresses, so only known causes are spelled out.
func runnerDaemonFailure(err error) string {
	switch code := runnerErrorCode(err); code {
	case runnerErrUnauthorized:
		return "登录已失效，请执行 dws auth login"
	case runnerErrOrgForbidden, runnerErrServiceDisabled:
		return "这个账号还没有开通 LocalRunner"
	case "":
		return "暂时连不上，正在重试，细节看日志"
	default:
		return code
	}
}

type runnerDaemonInfo struct {
	Name      string `json:"name"`
	BindingID string `json:"bindingId"`
	State     string `json:"state"`
	Pid       int    `json:"pid,omitempty"`
	UptimeSec int64  `json:"uptimeSec,omitempty"`
	LastError string `json:"lastError,omitempty"`
	LogPath   string `json:"logPath"`
	Autostart bool   `json:"autostart"`
	key       string
}

func listRunnerDaemons() ([]runnerDaemonInfo, error) {
	useRunnerDaemonDir()
	entries, err := os.ReadDir(connectBaseDir())
	if errors.Is(err, os.ErrNotExist) {
		return []runnerDaemonInfo{}, nil
	}
	if err != nil {
		return nil, apperrors.NewInternal("read runner daemons: " + err.Error())
	}
	items := []runnerDaemonInfo{}
	for _, entry := range entries {
		dir := filepath.Join(connectBaseDir(), entry.Name())
		st, err := readDaemonState(dir)
		if err != nil || st == nil {
			continue
		}
		info := runnerDaemonInfo{
			Name: st.Name, BindingID: st.ClientID, LogPath: daemonLogPath(dir),
			Autostart: runnerAutostartEnabled(entry.Name()), State: "stopped", key: entry.Name(),
		}
		if runnerSupervisorRunning(st) {
			hb, _ := readConnectHeartbeat(dir)
			info.Pid = st.Pid
			info.UptimeSec = daemonNow().Unix() - st.StartUnix
			info.State = "reconnecting"
			if deriveConnectHealth(hb, true, daemonNow()).State == healthHealthy {
				info.State = "connected"
			}
			if hb != nil && info.State != "connected" {
				info.LastError = hb.LastError
			}
		}
		items = append(items, info)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

func runRunnerStatus(cmd *cobra.Command, _ []string) error {
	items, err := listRunnerDaemons()
	if err != nil {
		return err
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{"items": items})
}

func runRunnerStop(cmd *cobra.Command, _ []string) error {
	items, err := listRunnerDaemons()
	if err != nil {
		return err
	}
	name := devAppStringFlag(cmd, "name")
	var matched []runnerDaemonInfo
	for _, item := range items {
		if name == "" || item.Name == name {
			matched = append(matched, item)
		}
	}
	if len(matched) == 0 {
		return apperrors.NewValidation("没有找到后台 Runner，用 dws dev runner status 查看", apperrors.WithReason("runner_not_found"))
	}
	if len(matched) > 1 {
		return apperrors.NewValidation("有多个后台 Runner，请用 --name 指定要停的那个")
	}
	target := matched[0]
	if commandDryRun(cmd) {
		return writeDWSMachinePlan(cmd, map[string]any{
			"status": "planned", "name": target.Name, "bindingId": target.BindingID,
			"steps": []string{"remove_autostart", "stop_background_runner"},
		})
	}
	status, err := stopRunnerDaemon(cmd.ErrOrStderr(), target.key)
	if err != nil {
		return err
	}
	return writeDWSMachineEnvelope(cmd, map[string]any{"status": status, "name": target.Name, "bindingId": target.BindingID})
}

func stopRunnerDaemon(w io.Writer, key string) (string, error) {
	if err := removeRunnerAutostart(key); err != nil {
		return "", apperrors.NewInternal("remove runner autostart: " + err.Error())
	}
	dir, err := connectDaemonDir(key)
	if err != nil {
		return "", apperrors.NewInternal("resolve runner daemon dir: " + err.Error())
	}
	st, err := readDaemonState(dir)
	if err != nil {
		return "", apperrors.NewInternal(err.Error())
	}
	status := "not_running"
	if runnerSupervisorRunning(st) {
		result, err := daemonStopResult(w, key)
		if err != nil {
			return "", err
		}
		status = result.Status
	}
	stopOrphanRunnerWorker(dir)
	for _, path := range []string{daemonStatePath(dir), connectHeartbeatPath(dir)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", apperrors.NewInternal("clear runner daemon state: " + err.Error())
		}
	}
	return status, nil
}

func runnerAutostartPath(key string) string {
	dir := runnerDaemonAutostartDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, runnerAutostartPrefix+key+".plist")
}

func runnerAutostartEnabled(key string) bool {
	path := runnerAutostartPath(key)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func removeRunnerAutostart(key string) error {
	path := runnerAutostartPath(key)
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	_ = runnerLaunchctl("bootout", runnerLaunchDomain()+"/"+runnerAutostartPrefix+key)
	return nil
}

func runnerLaunchDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

// writeRunnerAutostart makes launchd start the supervisor when it is missing. It
// stores PATH and the runner's own settings, never the rest of the environment,
// which may hold credentials.
func writeRunnerAutostart(key, exe string, args []string, settings [][2]string, workDir, logPath string) error {
	path := runnerAutostartPath(key)
	if path == "" {
		return errors.New("当前系统暂不支持")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	env := append([][2]string{{"PATH", os.Getenv("PATH")}}, settings...)
	if v := os.Getenv("DWS_CONFIG_DIR"); v != "" {
		env = append(env, [2]string{"DWS_CONFIG_DIR", v})
	}
	if err := os.WriteFile(path, []byte(runnerAutostartPlist(runnerAutostartPrefix+key, exe, args, env, workDir, logPath)), config.FilePerm); err != nil {
		return err
	}
	// Without this the check starts at the next login, which is still useful.
	_ = runnerLaunchctl("bootstrap", runnerLaunchDomain(), path)
	return nil
}

func runnerAutostartPlist(label, exe string, args []string, env [][2]string, workDir, logPath string) string {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	var b strings.Builder
	str := func(s string) { b.WriteString("<string>" + escape(s) + "</string>\n") }
	pair := func(k, v string) { b.WriteString("<key>" + escape(k) + "</key>"); str(v) }
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
`)
	pair("Label", label)
	b.WriteString("<key>ProgramArguments</key><array>\n")
	str(exe)
	for _, a := range args {
		str(a)
	}
	b.WriteString("</array>\n<key>EnvironmentVariables</key><dict>\n")
	for _, kv := range env {
		pair(kv[0], kv[1])
	}
	fmt.Fprintf(&b, "</dict>\n<key>RunAtLoad</key><true/>\n<key>StartInterval</key><integer>%d</integer>\n", runnerAutostartCheckSecs)
	if workDir != "" {
		pair("WorkingDirectory", workDir)
	}
	pair("StandardOutPath", logPath)
	pair("StandardErrorPath", logPath)
	b.WriteString("</dict></plist>\n")
	return b.String()
}
