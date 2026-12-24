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

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/output"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/pkg/config"
)

func runnerDaemonTestDirs(t *testing.T) (string, string) {
	t.Helper()
	preserveDaemonHooks(t)
	root, agents := t.TempDir(), filepath.Join(t.TempDir(), "LaunchAgents")
	testseam.Swap(t, &runnerConfigDir, func() string { return root })
	testseam.Swap(t, &runnerDaemonAutostartDir, func() string { return agents })
	testseam.Swap(t, &runnerLaunchctl, func(...string) error { return nil })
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
		if err := removeRunnerAutostart("lr-1"); err != nil {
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
		return "dws dev runner connect --daemon-supervise", nil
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
	seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{Pid: 202})
	alive := map[int]bool{202: true}
	daemonProcessAlive = func(pid int) bool { return alive[pid] }
	testseam.Swap(t, &runnerDaemonCommandLine, func(int) (string, error) { return "dws dev runner connect --daemon-worker", nil })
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
	dir := seedRunnerDaemon(t, "lr-1", "Mac", 101, connectHeartbeat{Pid: 202})
	t.Setenv("DWS_CONNECT_DAEMON_DIR", filepath.Join(root, "runner-daemon"))
	t.Setenv("DWS_CONNECT_DAEMON_DIRKEY", "lr-1")
	t.Setenv("DWS_CONNECT_DAEMON_ALWAYSON", "true")
	t.Setenv(daemonPersistentEnv, "true")
	alive := map[int]bool{101: true, 202: true}
	daemonProcessAlive = func(pid int) bool { return alive[pid] }
	testseam.Swap(t, &runnerDaemonCommandLine, func(pid int) (string, error) {
		if pid == 101 {
			return "dws dev runner connect --daemon-supervise", nil
		}
		return "dws dev runner connect --daemon-worker", nil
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
