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
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/auth"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/cli"
	apperrors "github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/errors"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/output"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/pkg/config"
	"github.com/spf13/cobra"
)

func runnerDaemonTestDirs(t *testing.T) (string, string) {
	t.Helper()
	preserveDaemonHooks(t)
	root, agents := t.TempDir(), filepath.Join(t.TempDir(), "LaunchAgents")
	testseam.Swap(t, &runnerConfigDir, func() string { return root })
	testseam.Swap(t, &runnerDaemonAutostartDir, func() string { return agents })
	testseam.Swap(t, &runnerLaunchctl, func(...string) error { return nil })
	testseam.Swap(t, &runnerCleanupGroup, func(int) {})
	useRunnerDaemonDir()
	return root, agents
}

func seedRunnerDaemon(t *testing.T, bindingID, name string, pid int, hb connectHeartbeat) string {
	t.Helper()
	dir, err := connectDaemonDir(runnerDaemonKey(bindingID))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDaemonState(dir, daemonState{Pid: pid, ClientID: bindingID, Name: name, StartUnix: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	h := &connectHealth{dir: dir, hb: hb}
	h.touch(func(*connectHeartbeat) {})
	if err := h.flush(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunnerAutostartKeepsSecretsOut(t *testing.T) {
	_, agents := runnerDaemonTestDirs(t)
	t.Setenv("DWS_CLIENT_SECRET", "do-not-store-me")
	t.Setenv("PATH", "/opt/a&b/bin")
	binding := runnerBinding{BindingID: "lr-1", Name: "Work<Mac>", Channel: "orca"}
	args := runnerSuperviseArgs([]string{"dev", "runner", "connect", "--daemon", "--channel", "orca"}, binding)
	if err := writeRunnerAutostart("lr-1", "/bin/dws", args, runnerDaemonEnv("lr-1", binding), "/tmp/w", "/tmp/log"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(agents, "com.dingtalk.dws.runner.lr-1.plist")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != config.FilePerm {
		t.Fatalf("mode = %v", info.Mode())
	}
	if strings.Contains(string(raw), "do-not-store-me") || strings.Contains(string(raw), "DWS_CLIENT_SECRET") {
		t.Fatal("autostart file must not carry credentials")
	}
	var values []string
	dec := xml.NewDecoder(strings.NewReader(string(raw)))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("invalid plist: %v", err)
		}
		if text, ok := tok.(xml.CharData); ok {
			values = append(values, string(text))
		}
	}
	for _, want := range []string{"/bin/dws", "--daemon-supervise", "--name=Work<Mac>", "/opt/a&b/bin", "/tmp/w"} {
		if !slices.Contains(values, want) {
			t.Errorf("plist misses %q", want)
		}
	}
	if slices.Contains(values, "--daemon") {
		t.Error("the restored process must be the supervisor, not another launcher")
	}
	if !runnerAutostartEnabled("lr-1") {
		t.Fatal("autostart should read as enabled")
	}
	for range 2 {
		if err := removeRunnerAutostartFile("lr-1"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunnerDaemonPinsResolvedIdentity(t *testing.T) {
	args := runnerSuperviseArgs([]string{"--profile", "old", "dev", "runner", "connect", "--daemon", "--max-concurrency", "8"}, runnerBinding{
		BindingID: "lr-1", DeviceID: "dev-1", Name: "Mac", Channel: "orca", Profile: "corp:user",
		Options: connectAgentOptions{WorkDir: "/w", OrcaBot: "bot-id"},
	})
	for _, want := range []string{"--profile=corp:user", "--binding-id=lr-1", "--device-id=dev-1", "--name=Mac", "--agent-workdir=/w", "--orca-bot=bot-id", "--max-concurrency", "--yes"} {
		if !slices.Contains(args, want) {
			t.Errorf("args miss %q: %v", want, args)
		}
	}
	if slices.Index(args, "--profile=corp:user") < slices.Index(args, "--profile") {
		t.Error("the resolved profile must win over the original one")
	}
}

func TestRunnerDaemonQuietsChatTurnsUnlessAsked(t *testing.T) {
	find := func() string {
		for _, kv := range runnerDaemonEnv("k", runnerBinding{}) {
			if kv[0] == orcaChatTurnNotifyEnv {
				return kv[1]
			}
		}
		return "missing"
	}
	t.Setenv(orcaChatTurnNotifyEnv, "")
	if got := find(); got != "0" {
		t.Fatalf("default = %q", got)
	}
	t.Setenv(orcaChatTurnNotifyEnv, "1")
	if got := find(); got != "1" {
		t.Fatalf("explicit = %q", got)
	}
}

func TestRunnerDaemonWorkerReconnectsUnlessRevoked(t *testing.T) {
	_, agents := runnerDaemonTestDirs(t)
	binding := runnerBinding{BindingID: "lr-1", Name: "Mac"}
	binding.Health = newRunnerDaemonHealth(binding)
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runnerAutostartPath("lr-1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := endRunnerDaemonWorker(binding, nil); err == nil {
		t.Fatal("an interrupted worker must be restarted")
	}
	if err := endRunnerDaemonWorker(binding, errors.New("dial https://internal.example/x: refused")); err == nil {
		t.Fatal("a failed worker must be restarted")
	}
	items, err := listRunnerDaemons()
	if err != nil || len(items) != 0 {
		t.Fatalf("no daemon state was written yet: %v %v", items, err)
	}
	hb, _ := readConnectHeartbeat(filepath.Join(connectBaseDir(), "lr-1"))
	if hb == nil || hb.LastError == "" || strings.Contains(hb.LastError, "internal.example") {
		t.Fatalf("status must explain the failure without leaking the raw error: %+v", hb)
	}
	if again := newRunnerDaemonHealth(binding); again.hb.LastError != hb.LastError {
		t.Fatalf("the reason must survive the restart, got %q", again.hb.LastError)
	}
	stderr := captureDocFragmentStderr(t, func() {
		if err := endRunnerDaemonWorker(binding, &runnerRPCError{Code: runnerErrRunnerRevoked}); err != nil {
			t.Fatalf("a revoked node must stay away: %v", err)
		}
	})
	if runnerAutostartEnabled("lr-1") || !strings.Contains(stderr, "已被解绑") {
		t.Fatalf("a revoked node must not come back after login: %q", stderr)
	}
}

func TestRunnerSupervisorKeepsTryingUntilTheWorkerEnds(t *testing.T) {
	preserveDaemonHooks(t)
	dir := t.TempDir()
	t.Setenv("DWS_CONNECT_DAEMON_DIR", dir)
	t.Setenv("DWS_CONNECT_DAEMON_DIRKEY", "lr-1")
	t.Setenv("DWS_CONNECT_DAEMON_ALWAYSON", "true")
	t.Setenv(daemonPersistentEnv, "true")
	t.Setenv(daemonNameEnv, "Mac")
	var delays []time.Duration
	helperAfter = func(d time.Duration) <-chan time.Time {
		delays = append(delays, d)
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}
	daemonSignalContext = func() (context.Context, context.CancelFunc) { return context.WithCancel(t.Context()) }
	runs, limit := 0, daemonMaxFastFailures+3
	daemonCommand = func(string, ...string) *exec.Cmd {
		if runs++; runs <= limit {
			return exec.Command("false")
		}
		return exec.Command("true")
	}
	if err := runSupervisor(daemonTestCommand()); err != nil {
		t.Fatal(err)
	}
	if runs != limit+1 {
		t.Fatalf("worker ran %d times, want %d", runs, limit+1)
	}
	if last := delays[len(delays)-1]; last != daemonBackoffCap {
		t.Fatalf("last delay = %s", last)
	}
	st, err := readDaemonState(filepath.Join(dir, "connect", "lr-1"))
	if err != nil || st == nil || st.Name != "Mac" {
		t.Fatalf("state = %+v, %v", st, err)
	}
}

func TestRunnerStatusAndStop(t *testing.T) {
	runnerDaemonTestDirs(t)
	now := time.Now().Unix()
	seedRunnerDaemon(t, "lr-1", "A-Mac", 101, connectHeartbeat{Pid: os.Getpid(), ConnectedUnix: now})
	seedRunnerDaemon(t, "lr-2", "B-Mac", 102, connectHeartbeat{Pid: 999999, LastError: "登录已失效", LastErrorUnix: now})
	seedRunnerDaemon(t, "lr-3", "C-Mac", 103, connectHeartbeat{})
	seedRunnerDaemon(t, "lr-4", "D-Mac", 104, connectHeartbeat{})
	alive := map[int]bool{101: true, 102: true, 104: true, os.Getpid(): true}
	daemonProcessAlive = func(pid int) bool { return alive[pid] }
	testseam.Swap(t, &runnerDaemonCommandLine, func(pid int) (string, error) {
		if pid == 104 {
			return "/usr/bin/some-other-app", nil
		}
		return fmt.Sprintf("dws dev runner connect --daemon-supervise --binding-id=lr-%d", pid-100), nil
	})
	var signalled []int
	daemonSignalProcess = func(p *os.Process, _ os.Signal) error {
		signalled = append(signalled, p.Pid)
		alive[p.Pid] = false
		return nil
	}
	helperSleep = func(time.Duration) {}

	items, err := listRunnerDaemons()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		got = append(got, item.Name+"="+item.State)
	}
	if want := []string{"A-Mac=connected", "B-Mac=reconnecting", "C-Mac=stopped", "D-Mac=stopped"}; !slices.Equal(got, want) {
		t.Fatalf("status = %v, want %v", got, want)
	}
	if items[1].LastError != "登录已失效" {
		t.Fatalf("status must say why: %+v", items[1])
	}

	if status, err := stopRunnerDaemon(io.Discard, "lr-1"); err != nil || status != "stopped" {
		t.Fatalf("stop = %q, %v", status, err)
	}
	if status, err := stopRunnerDaemon(io.Discard, "lr-4"); err != nil || status != "not_running" {
		t.Fatalf("stop with a reused pid = %q, %v", status, err)
	}
	if !slices.Equal(signalled, []int{101}) {
		t.Fatalf("signalled %v; an unrelated process must be left alone", signalled)
	}
	if items, _ = listRunnerDaemons(); len(items) != 2 {
		t.Fatalf("stopped runners must leave the list: %+v", items)
	}
}

func TestStopRunnerDaemonEndsOrphanWorker(t *testing.T) {
	runnerDaemonTestDirs(t)
	seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{Pid: 202, ClientID: "lr-1"})
	alive := map[int]bool{202: true}
	daemonProcessAlive = func(pid int) bool { return alive[pid] }
	testseam.Swap(t, &runnerDaemonCommandLine, func(int) (string, error) { return "dws dev runner connect --daemon-worker --binding-id=lr-1", nil })
	daemonSignalProcess = func(p *os.Process, _ os.Signal) error { alive[p.Pid] = false; return nil }
	helperSleep = func(time.Duration) {}
	if _, err := stopRunnerDaemon(io.Discard, "lr-1"); err != nil {
		t.Fatal(err)
	}
	if alive[202] {
		t.Fatal("the worker of a killed supervisor must not keep taking tasks")
	}
}

func TestRunnerSupervisorCheckKeepsOneSupervisor(t *testing.T) {
	root, _ := runnerDaemonTestDirs(t)
	dir := seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{Pid: 202, ClientID: "lr-1"})
	t.Setenv("DWS_CONNECT_DAEMON_DIR", filepath.Join(root, "runner-daemon"))
	t.Setenv("DWS_CONNECT_DAEMON_DIRKEY", "lr-1")
	t.Setenv("DWS_CONNECT_DAEMON_ALWAYSON", "true")
	t.Setenv(daemonPersistentEnv, "true")
	alive := map[int]bool{101: true, 202: true}
	daemonProcessAlive = func(pid int) bool { return alive[pid] }
	testseam.Swap(t, &runnerDaemonCommandLine, func(pid int) (string, error) {
		if pid == 101 {
			return "dws dev runner connect --daemon-supervise --binding-id=lr-1", nil
		}
		return "dws dev runner connect --daemon-worker --binding-id=lr-1", nil
	})
	daemonSignalProcess = func(p *os.Process, _ os.Signal) error { alive[p.Pid] = false; return nil }
	helperSleep = func(time.Duration) {}
	daemonSignalContext = func() (context.Context, context.CancelFunc) { return context.WithCancel(t.Context()) }
	runs := 0
	daemonCommand = func(string, ...string) *exec.Cmd { runs++; return exec.Command("true") }

	check := func() error {
		cmd := daemonTestCommand()
		output.SetCommandRollout(cmd, output.RolloutUnifiedActive)
		ctx, _ := output.WithResultStore(t.Context())
		cmd.SetContext(ctx)
		if err := superviseRunner(cmd); err != nil {
			return err
		}
		if code, emitted, err := output.EmitStoredResult(cmd); err != nil || !emitted || code != 0 {
			return fmt.Errorf("launchd would see a failure: code=%d emitted=%t err=%v", code, emitted, err)
		}
		return nil
	}
	if err := check(); err != nil || runs != 0 || !alive[202] {
		t.Fatalf("a check must leave a running daemon alone: err=%v runs=%d", err, runs)
	}
	alive[101] = false
	if err := check(); err != nil || runs != 1 {
		t.Fatalf("a check must replace a killed supervisor: err=%v runs=%d", err, runs)
	}
	if alive[202] {
		t.Fatal("the old worker must end before a new one starts")
	}
	if st, _ := readDaemonState(dir); st == nil || st.Pid != os.Getpid() {
		t.Fatalf("state = %+v", st)
	}
}

func TestStopRunnerDaemonSignalsOnceAndUnloadsAfterwards(t *testing.T) {
	_, agents := runnerDaemonTestDirs(t)
	seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{Pid: 202, ClientID: "lr-1"})
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runnerAutostartPath("lr-1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	alive := map[int]bool{101: true, 202: true}
	daemonProcessAlive = func(pid int) bool { return alive[pid] }
	testseam.Swap(t, &runnerDaemonCommandLine, func(pid int) (string, error) {
		return map[int]string{
			101: "dws connect --daemon-supervise --binding-id=lr-1", 202: "dws connect --daemon-worker --binding-id=lr-1",
		}[pid], nil
	})
	var events []string
	daemonSignalProcess = func(p *os.Process, sig os.Signal) error {
		events = append(events, fmt.Sprint(p.Pid, " ", sig))
		alive[101], alive[202] = false, false
		return nil
	}
	testseam.Swap(t, &runnerLaunchctl, func(args ...string) error { events = append(events, args[0]); return nil })
	helperSleep = func(time.Duration) {}
	if status, err := stopRunnerDaemon(io.Discard, "lr-1"); err != nil || status != "stopped" {
		t.Fatalf("stop = %q, %v", status, err)
	}
	if want := []string{"101 terminated", "bootout"}; !slices.Equal(events, want) {
		t.Fatalf("a second SIGTERM would abandon the running task: %v", events)
	}
}

func TestRunnerDaemonLeavesOtherNodesAlone(t *testing.T) {
	runnerDaemonTestDirs(t)
	daemonProcessAlive = func(int) bool { return true }
	testseam.Swap(t, &runnerDaemonCommandLine, func(int) (string, error) {
		return "dws connect --daemon-supervise --daemon-worker --binding-id=lr-10", nil
	})
	daemonSignalProcess = func(p *os.Process, _ os.Signal) error {
		t.Fatalf("signalled pid %d of another node", p.Pid)
		return nil
	}
	seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{Pid: 202, ClientID: "lr-1"})
	if status, err := stopRunnerDaemon(io.Discard, "lr-1"); err != nil || status != "not_running" {
		t.Fatalf("stop = %q, %v", status, err)
	}
}

func TestRunnerStopTellsSameNamesApart(t *testing.T) {
	runnerDaemonTestDirs(t)
	daemonProcessAlive = func(int) bool { return false }
	for _, id := range []string{"lr-1", "lr-2"} {
		seedRunnerDaemon(t, id, "Mac-codex", 101, connectHeartbeat{})
	}
	stop := func(args ...string) error {
		cmd := newRunnerStopCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.Flags().Bool("yes", true, "")
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		ctx, _ := output.WithResultStore(t.Context())
		cmd.SetContext(ctx)
		return runRunnerStop(cmd, nil)
	}
	if err := stop("--name", "Mac-codex"); err == nil || !strings.Contains(err.Error(), "--binding-id") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv(runnerTaskEnv, "lr-2")
	if err := stop("--binding-id", "lr-2"); err == nil || !strings.Contains(err.Error(), "当前任务") {
		t.Fatalf("a task must not stop its own runner: %v", err)
	}
	if err := stop("--binding-id", "lr-1"); err != nil {
		t.Fatal(err)
	}
	if items, _ := listRunnerDaemons(); len(items) != 1 || items[0].BindingID != "lr-2" {
		t.Fatalf("items = %+v", items)
	}
}

func TestRunnerDaemonKeepsChoicesButNoSecrets(t *testing.T) {
	t.Setenv(orcaBotsLocalEnableEnv, "0")
	t.Setenv("DWS_AGENT_MODEL", "opus")
	t.Setenv("DWS_AGENT_CMD", "")
	env := runnerDaemonEnv("lr-1", runnerBinding{BindingID: "lr-1"})
	for _, want := range [][2]string{{orcaBotsLocalEnableEnv, "0"}, {"DWS_AGENT_MODEL", "opus"}, {"DWS_CONNECT_DAEMON_NOTIFY_STAFF_ID", ""}} {
		if !slices.Contains(env, want) {
			t.Errorf("a restart by launchd loses %v", want)
		}
	}
	for flag, value := range map[string]string{"client-secret": "s", "proxy": "http://u:p@host:1"} {
		cmd := daemonTestCommand()
		cmd.Flags().String(flag, "", "")
		if err := rejectDaemonSecrets(cmd); err != nil {
			t.Fatalf("an unset --%s must not matter: %v", flag, err)
		}
		if err := cmd.Flags().Set(flag, value); err != nil {
			t.Fatal(err)
		}
		if err := rejectDaemonSecrets(cmd); err == nil {
			t.Errorf("--%s would be written to disk", flag)
		}
	}
	t.Setenv("DWS_CONNECT_DAEMON_DIRKEY", "lr-1")
	t.Setenv(runnerTaskEnv, "")
	clearDaemonEnv("lr-1")
	if _, ok := os.LookupEnv("DWS_CONNECT_DAEMON_DIRKEY"); ok || os.Getenv(runnerTaskEnv) != "lr-1" {
		t.Fatal("agents must not inherit the supervisor settings")
	}
}

func TestRunnerStatusNamesWhatTheOwnerCanFix(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("open stream: %w", auth.ErrTokenDataNotFound), "dws auth login"},
		{apperrors.NewAuth("expired"), "dws auth login"},
		{errRunnerLoginLockBusy, "占用登录信息"},
		{errors.New("dial 10.0.0.1"), "正在重试"},
	} {
		if got := runnerDaemonFailure(tc.err); !strings.Contains(got, tc.want) || strings.Contains(got, "10.0.0.1") {
			t.Errorf("runnerDaemonFailure(%v) = %q", tc.err, got)
		}
	}
	runnerDaemonTestDirs(t)
	seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{LastError: "登录已失效", LastErrorUnix: 1})
	noteRunnerStartFailure(runnerBinding{BindingID: "lr-1"}, "找不到 Orca 主 Bot")
	if hb, _ := readConnectHeartbeat(filepath.Join(connectBaseDir(), "lr-1")); hb == nil || hb.LastError != "找不到 Orca 主 Bot" {
		t.Fatalf("status keeps an old reason: %+v", hb)
	}
}

func TestRunnerStatusAndStopWorkOffline(t *testing.T) {
	asked := ""
	offline := func(cmd *cobra.Command, _ cli.GrayMode) (cli.GrayGrants, error) {
		asked += cmd.Name() + " "
		return cli.GrayGrants{}, errors.New("offline")
	}
	for _, cmd := range newDevRunnerCommand().Commands() {
		local := cmd.Name() == "status" || cmd.Name() == "stop" || cmd.Name() == "setup"
		if err := cli.CheckGrayExecution(cmd, offline); (err == nil) != local {
			t.Errorf("%s: err = %v", cmd.Name(), err)
		}
	}
	if strings.Contains(asked, "status") || strings.Contains(asked, "stop") {
		t.Errorf("local commands asked the server: %s", asked)
	}

	connect, _, err := newDevRunnerCommand().Find([]string{"connect"})
	if err != nil {
		t.Fatal(err)
	}
	if err := connect.Flags().Set(daemonSuperviseFlag, "true"); err != nil {
		t.Fatal(err)
	}
	if err := cli.CheckGrayExecution(connect, offline); err != nil {
		t.Errorf("the supervisor must start without a network: %v", err)
	}
	for _, arg := range buildWorkerArgs([]string{"dev", "runner", "connect", "--daemon", "--daemon-supervise"}) {
		if strings.Contains(arg, daemonSuperviseFlag) {
			t.Error("the worker would skip the online check")
		}
	}
}

func TestRunnerStatusSaysWhetherNotifyIsOn(t *testing.T) {
	runnerDaemonTestDirs(t)
	now := time.Now().Unix()
	daemonProcessAlive = func(int) bool { return true }
	testseam.Swap(t, &runnerDaemonCommandLine, func(int) (string, error) {
		return "dws dev runner connect --daemon-supervise --binding-id=lr-off", nil
	})
	seedRunnerDaemon(t, "lr-off", "Off", os.Getpid(), connectHeartbeat{Pid: os.Getpid(), StartUnix: now, ConnectedUnix: now, OrcaNotify: "off"})
	items, err := listRunnerDaemons()
	if err != nil || len(items) != 1 || items[0].State != "connected" || items[0].Notify != "off" {
		t.Fatalf("items=%+v err=%v", items, err)
	}
	binding := runnerBinding{Name: "Off", Options: connectAgentOptions{OrcaBot: "66"}}
	if guide := runnerDaemonGuide("connected", "off", binding); !strings.Contains(guide, "主动通知还没开通") {
		t.Errorf("guide=%q", guide)
	}
	for _, notify := range []string{"on", ""} {
		if guide := runnerDaemonGuide("connected", notify, binding); strings.Contains(guide, "主动通知") && strings.Contains(guide, "没开通") {
			t.Errorf("notify=%q guide=%q", notify, guide)
		}
	}
}

func TestNotifyStateReachesTheStatusFileOnlyForOrca(t *testing.T) {
	health := &connectHealth{dir: t.TempDir()}
	captureDocFragmentStderr(t, func() {
		(&runnerWorker{binding: runnerBinding{Health: health}}).storeProactiveNotifyEnabled(false)
	})
	if health.hb.OrcaNotify != "" {
		t.Errorf("a node without Orca reports %q", health.hb.OrcaNotify)
	}
	captureDocFragmentStderr(t, func() {
		(&runnerWorker{binding: runnerBinding{Health: health}, fwd: &orcaForwarder{}}).storeProactiveNotifyEnabled(true)
	})
	if health.hb.OrcaNotify != "on" {
		t.Errorf("orca node reports %q", health.hb.OrcaNotify)
	}
}
