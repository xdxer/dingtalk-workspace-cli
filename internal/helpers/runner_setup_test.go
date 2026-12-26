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
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/auth"
	apperrors "github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/errors"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

type setupExit int

func (e setupExit) Error() string { return "exit" }
func (e setupExit) ExitCode() int { return int(e) }

// setupRig stands in for Orca, the other dws commands and the home folder.
type setupRig struct {
	home     string
	connects []error // what each connect returns, then nil
	calls    [][]string
	env      []string
	noSkill  bool
	loginErr error
	heart    connectHeartbeat
	trials   []string        // Agents asked before connecting
	mute     map[string]bool // Agents that do not answer
}

// connect returns the last connect command, starting at its flags.
func (r *setupRig) connect() []string {
	for i := len(r.calls) - 1; i >= 0; i-- {
		if slices.Contains(r.calls[i], "connect") {
			return r.calls[i]
		}
	}
	return nil
}

func (r *setupRig) count(word string) (n int) {
	for _, c := range r.calls {
		if slices.Contains(c, word) {
			n++
		}
	}
	return n
}

// setupOrca is an Orca whose answers live in files, so a test can change them.
func setupOrca(t *testing.T, bots string) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d='` + dir + `'
echo "$@" >> "$d/log"
case "$1 $2" in
  "bot list") cat "$d/bots" ;;
  "bot chats") cat "$d/chats" ;;
  open*) [ -f "$d/after-open" ] && cp "$d/after-open" "$d/bots"; echo '{"ok":true,"result":{}}' ;;
esac
`
	for name, body := range map[string]string{"orca": script, "bots": bots, "chats": `{"ok":true,"result":{}}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testseam.Swap(t, &orcaResolveExecAgent, func(string) ([]string, []string, error) {
		return []string{filepath.Join(dir, "orca")}, nil, nil
	})
	return dir
}

const (
	setupOneBot  = `{"ok":true,"result":{"bots":[{"id":"home","name":"Home"},{"id":"old","name":"Old","paused":true}]}}`
	setupTwoBots = `{"ok":true,"result":{"bots":[{"id":"a1","name":"Alpha"},{"id":"b2","name":"Beta"}]}}`
	setupClosed  = `not running`
)

func newSetupRig(t *testing.T) *setupRig {
	t.Helper()
	runnerDaemonTestDirs(t)
	r := &setupRig{home: t.TempDir(), heart: connectHeartbeat{Pid: os.Getpid(), StartUnix: time.Now().Unix(), ConnectedUnix: time.Now().Unix(), OrcaNotify: "on"}}
	for _, dir := range []string{".orca/bots/home/skills", ".orca/bots/mine/skills/" + runnerSkillName} {
		if err := os.MkdirAll(filepath.Join(r.home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testseam.Swap(t, &runnerSetupHome, func() (string, error) { return r.home, nil })
	testseam.Swap(t, &runnerSetupInstalled, func(ch string) bool { return ch == "orca" })
	testseam.Swap(t, &runnerSetupInteractive, func() bool { return false })
	testseam.Swap(t, &runnerCurrentOwner, func() (*runnerIdentity, error) { return &runnerIdentity{selector: "corp:user", corpID: "corp"}, nil })
	testseam.Swap(t, &runnerDaemonCommandLine, func(int) (string, error) { return "", errors.New("no ps") })
	daemonDetachEnabled = true
	daemonProcessAlive = func(int) bool { return true }
	helperSleep = func(time.Duration) {}
	testseam.Swap(t, &runnerSetupTrial, func(_ context.Context, ch, _ string) error {
		r.trials = append(r.trials, ch)
		if r.mute[ch] {
			return errors.New("signed out")
		}
		return nil
	})
	for _, name := range []string{"DWS_AGENT_CHANNEL", "CLAUDECODE", "QODER_CLI", "QODERCLI_INTEGRATION_MODE", "DWS_AGENT_CMD"} {
		t.Setenv(name, "")
	}
	testseam.Swap(t, &runnerSetupDWS, func(_ context.Context, env []string, _ io.Reader, _ io.Writer, args ...string) error {
		r.calls = append(r.calls, args)
		switch args[0] {
		case "auth":
			return r.loginErr
		case "skill":
			if r.noSkill {
				return errors.New("no skill")
			}
			return os.MkdirAll(filepath.Join(r.home, ".agents", "skills", runnerSkillName), 0o755)
		}
		r.env = env
		if len(r.connects) > 0 {
			err := r.connects[0]
			r.connects = r.connects[1:]
			if err != nil {
				return err
			}
		}
		id, channel := "lr-new", "orca"
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--binding-id="); ok {
				id = v
			}
			if v, ok := strings.CutPrefix(a, "--channel="); ok {
				channel = v
			}
		}
		saveSetupNode(t, id, "Mac", channel, nil, r.heart)
		return nil
	})
	return r
}

func saveSetupNode(t *testing.T, id, name, channel string, args []string, hb connectHeartbeat) {
	t.Helper()
	dir := seedRunnerDaemon(t, id, name, 4242, hb)
	if err := writeDaemonState(dir, daemonState{Pid: 4242, ClientID: id, Name: name, Channel: channel, Args: args, StartUnix: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
}

func runSetup(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newDevRunnerCommand()
	cmd.PersistentFlags().Bool("yes", true, "")
	cmd.PersistentFlags().Bool("dry-run", false, "")
	cmd.PersistentFlags().Bool("mock", false, "")
	cmd.PersistentFlags().String("format", "json", "")
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"setup"}, args...))
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

// withoutDesktopAgents hides the apps that the machine running the test has.
func withoutDesktopAgents(t *testing.T) {
	t.Helper()
	specs := maps.Clone(agentSpecs)
	for ch, spec := range specs {
		spec.globs = nil
		specs[ch] = spec
	}
	testseam.Swap(t, &agentSpecs, specs)
}

func wantArgs(t *testing.T, got []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("connect is missing %s: %q", w, got)
		}
	}
}

func TestRunnerSetupConnectsTheOnlyBotWithoutQuestions(t *testing.T) {
	r := newSetupRig(t)
	setupOrca(t, setupOneBot)
	t.Setenv("DWS_AGENT_MODEL", "other")
	out, _, err := runSetup(t, "")
	if err != nil {
		t.Fatal(err)
	}
	wantArgs(t, r.connect(), "--channel=orca", "--orca-bot=home", "--agent-workdir="+filepath.Join(r.home, ".orca"), "--daemon", "--yes")
	if slices.Contains(r.env, "DWS_AGENT_MODEL=other") {
		t.Error("a model for other agents would make connect refuse the Bot")
	}
	for _, want := range []string{`"state": "connected"`, `"orcaNotify": "on"`, `"skill": true`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
	if link, err := os.Readlink(filepath.Join(r.home, ".orca/bots/home/skills", runnerSkillName)); err != nil || link != runnerSkillDir() {
		t.Errorf("Bot has no skill: %q %v", link, err)
	}
	if info, err := os.Lstat(filepath.Join(r.home, ".orca/bots/mine/skills", runnerSkillName)); err != nil || !info.IsDir() {
		t.Error("the Bot's own skill was replaced")
	}
}

func TestRunnerSetupNeverGuessesBetweenBots(t *testing.T) {
	r := newSetupRig(t)
	setupOrca(t, setupTwoBots)
	if _, _, err := runSetup(t, ""); err == nil || !strings.Contains(err.Error(), "Alpha") || r.count("connect") != 0 {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := runSetup(t, "", "--orca-bot", "beta"); err != nil {
		t.Fatal(err)
	}
	wantArgs(t, r.connect(), "--orca-bot=b2")

	r = newSetupRig(t)
	testseam.Swap(t, &runnerSetupInteractive, func() bool { return true })
	if _, asked, err := runSetup(t, "2\n"); err != nil || !strings.Contains(asked, "1. Alpha") {
		t.Fatalf("asked %q, err = %v", asked, err)
	}
	wantArgs(t, r.connect(), "--orca-bot=b2")

	for _, answer := range []string{"9\n", "x\n", ""} {
		r = newSetupRig(t)
		testseam.Swap(t, &runnerSetupInteractive, func() bool { return true })
		if _, _, err := runSetup(t, answer); err == nil || r.count("connect") != 0 {
			t.Errorf("answer %q: err = %v", answer, err)
		}
	}
}

func TestRunnerSetupOpensOrca(t *testing.T) {
	r := newSetupRig(t)
	dir := setupOrca(t, setupClosed)
	if err := os.WriteFile(filepath.Join(dir, "after-open"), []byte(setupOneBot), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSetup(t, ""); err != nil {
		t.Fatal(err)
	}
	wantArgs(t, r.connect(), "--orca-bot=home")
}

func TestRunnerSetupSaysWhatOrcaNeeds(t *testing.T) {
	for name, tc := range map[string]struct{ bots, want string }{
		"closed":   {setupClosed, "请打开 Orca"},
		"disabled": {`{"ok":false,"error":{"code":"bots_disabled"}}`, "Settings › Bots"},
		"none":     {`{"ok":true,"result":{"bots":[]}}`, "尚未创建"},
		"paused":   {`{"ok":true,"result":{"bots":[{"id":"a","name":"A","paused":true}]}}`, "暂停"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSetupRig(t)
			setupOrca(t, tc.bots)
			if _, _, err := runSetup(t, ""); err == nil || !strings.Contains(err.Error(), tc.want) || r.count("connect") != 0 {
				t.Errorf("err = %v", err)
			}
		})
	}
	newSetupRig(t)
	testseam.Swap(t, &orcaResolveExecAgent, func(string) ([]string, []string, error) { return nil, nil, errors.New("no orca") })
	if _, _, err := runSetup(t, ""); err == nil {
		t.Error("missing Orca must fail")
	}
}

func TestRunnerSetupPicksTheFirstAgentThatAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		installed, mute []string
		host            string
		args            []string
		trials          []string
		want, wantErr   string
	}{
		"codex":             {installed: []string{"qoder", "codex"}, trials: []string{"codex"}, want: "codex"},
		"codex signed out":  {installed: []string{"qoder", "codex"}, mute: []string{"codex"}, trials: []string{"codex", "qoder"}, want: "qoder"},
		"run inside qoder":  {installed: []string{"qoder", "codex"}, host: "1", trials: []string{"qoder"}, want: "qoder"},
		"named":             {installed: []string{"qoder", "codex"}, args: []string{"--channel", "qoder"}, trials: []string{"qoder"}, want: "qoder"},
		"named without one": {args: []string{"--channel", "opencode"}, want: "opencode"},
		"nobody answers":    {installed: []string{"qoder"}, mute: []string{"qoder"}, trials: []string{"qoder"}, wantErr: "还不能回答"},
		"nothing installed": {wantErr: "请先装好并登录 Codex"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSetupRig(t)
			t.Setenv("PATH", t.TempDir())
			t.Setenv("QODER_CLI", tc.host)
			withoutDesktopAgents(t)
			r.mute = map[string]bool{}
			for _, ch := range tc.mute {
				r.mute[ch] = true
			}
			testseam.Swap(t, &runnerSetupInstalled, func(ch string) bool { return slices.Contains(tc.installed, ch) })
			_, said, err := runSetup(t, "", tc.args...)
			if !slices.Equal(r.trials, tc.trials) {
				t.Errorf("asked %q", r.trials)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || r.count("connect") != 0 {
					t.Errorf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantArgs(t, r.connect(), "--channel="+tc.want)
			if auto := slices.Contains(r.connect(), "--agent-permission-mode=auto"); auto != slices.Contains(runnerAutoChannels, tc.want) {
				t.Errorf("connect = %q", r.connect())
			}
			if len(tc.mute) > 0 && !strings.Contains(said, "没有回答") {
				t.Errorf("said %q", said)
			}
		})
	}
}

func TestRunnerSetupGivesTheAgentAFolder(t *testing.T) {
	r := newSetupRig(t)
	testseam.Swap(t, &runnerSetupInstalled, func(ch string) bool { return ch == "codex" })
	connect := func(args ...string) []string {
		t.Helper()
		if _, _, err := runSetup(t, "", args...); err != nil {
			t.Fatal(err)
		}
		return r.connect()
	}
	t.Chdir(r.home)
	home, _ := os.Getwd()
	r.home = home
	wantArgs(t, connect("--name", "A"), "--agent-workdir="+filepath.Join(home, "Xiaoding"))
	if !isDir(filepath.Join(home, "Xiaoding")) {
		t.Error("the folder was not made")
	}
	project := filepath.Join(home, "shop")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(project, "api"))
	wantArgs(t, connect("--name", "B"), "--agent-workdir="+project)
	other := t.TempDir()
	wantArgs(t, connect("--name", "C", "--agent-workdir", other), "--agent-workdir="+other)
	if _, _, err := runSetup(t, "", "--name", "D", "--agent-workdir", filepath.Join(other, "typo")); err == nil {
		t.Error("a mistyped folder must not be made")
	}

	// Running it again elsewhere must not move the node, unless told to.
	saved := []string{"dev", "runner", "connect", "--channel=codex", "--agent-workdir=/old", "--binding-id=lr-1", "--name=Old"}
	saveSetupNode(t, "lr-1", "Old", "codex", saved, r.heart)
	got := connect("--name", "Old")
	wantArgs(t, got, "--agent-workdir=/old")
	if hasRunnerArg(got, "agent-permission-mode") {
		t.Error("an existing node got other permissions")
	}
	saveSetupNode(t, "lr-1", "Old", "codex", saved, r.heart)
	if got = connect("--name", "Old", "--agent-workdir", "/new"); slices.Index(got, "--agent-workdir=/new") < slices.Index(got, "--agent-workdir=/old") {
		t.Errorf("the new folder must win: %q", got)
	}
}

func TestRunnerSetupStaysInTheWindowWithoutABackground(t *testing.T) {
	r := newSetupRig(t)
	testseam.Swap(t, &runnerSetupInstalled, func(ch string) bool { return ch == "codex" })
	daemonDetachEnabled = false
	out, said, err := runSetup(t, "")
	if err != nil || !strings.Contains(said, "保持这个窗口打开") || !strings.Contains(out, `"state": "stopped"`) {
		t.Fatalf("out = %s, said = %s, err = %v", out, said, err)
	}
	if hasRunnerArg(r.connect(), "daemon") {
		t.Errorf("connect = %q", r.connect())
	}
	if out, _, err = runSetup(t, "", "--dry-run"); err != nil || !strings.Contains(out, "connect_in_this_window") {
		t.Errorf("out = %s, err = %v", out, err)
	}
}

func TestRunnerSetupTrialNeedsAnAnswer(t *testing.T) {
	t.Setenv("DWS_AGENT_CMD", "")
	dir := t.TempDir()
	bin := filepath.Join(dir, "qodercli")
	t.Setenv("PATH", dir+":/bin:/usr/bin")
	for reply, ok := range map[string]bool{
		`echo '{"type":"result","subtype":"success","is_error":false,"result":"ok"}'`: true,
		`echo 'Not logged in' >&2; exit 1`:                                            false,
	} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" > '"+dir+"/args'\ncat >/dev/null\n"+reply+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := runnerSetupTrial(context.Background(), "qoder", dir); (err == nil) != ok {
			t.Errorf("%s: err = %v", reply, err)
		}
		if args, _ := os.ReadFile(filepath.Join(dir, "args")); !strings.Contains(string(args), "--permission-mode auto") {
			t.Errorf("tasks run with other permissions: %s", args)
		}
	}
	if err := runnerSetupTrial(context.Background(), "nope", dir); err == nil {
		t.Error("want an error")
	}
}

func TestRunnerSetupRepairsWithTheSavedSettings(t *testing.T) {
	r := newSetupRig(t)
	setupOrca(t, setupTwoBots)
	saved := []string{"dev", "runner", "connect", "--orca-bot=a1", "--daemon-supervise", "--binding-id=lr-1", "--name=Mac",
		"--channel=orca", "--orca-bot=b2", "--agent-workdir=/w", "--profile=corp:user", "--yes"}
	saveSetupNode(t, "lr-1", "Mac", "orca", saved, r.heart)
	if _, _, err := runSetup(t, ""); err != nil {
		t.Fatal(err)
	}
	got := r.connect()
	wantArgs(t, got, "--binding-id=lr-1", "--name=Mac", "--orca-bot=b2", "--agent-workdir=/w", "--profile=corp:user", "--daemon")
	if slices.Contains(got, "--orca-bot=a1") || slices.Contains(got, "--daemon-supervise") {
		t.Errorf("stale arguments: %q", got)
	}

	// A plain Orca chat node stays one, until a Bot is named.
	saveSetupNode(t, "lr-1", "Mac", "orca", []string{"dev", "runner", "connect", "--orca-agent", "codex", "--binding-id=lr-1", "--channel=orca"}, r.heart)
	if _, _, err := runSetup(t, ""); err != nil || hasRunnerArg(r.connect(), "orca-bot") {
		t.Errorf("err = %v, connect = %q", err, r.connect())
	}
	saveSetupNode(t, "lr-1", "Mac", "orca", []string{"dev", "runner", "connect", "--orca-agent", "codex", "--binding-id=lr-1", "--channel=orca"}, r.heart)
	if _, _, err := runSetup(t, "", "--orca-bot", "Alpha"); err != nil {
		t.Fatal(err)
	}
	wantArgs(t, r.connect(), "--orca-agent=", "--orca-bot=a1", "--binding-id=lr-1")

	// A node of an older dws has no arguments. Its identity is kept.
	saveSetupNode(t, "lr-1", "Mac", "orca", nil, r.heart)
	if _, _, err := runSetup(t, "", "--orca-bot", "Beta"); err != nil {
		t.Fatal(err)
	}
	wantArgs(t, r.connect(), "--binding-id=lr-1", "--name=Mac", "--orca-bot=b2")
}

func TestRunnerSetupAsksWhichNodeToRepair(t *testing.T) {
	r := newSetupRig(t)
	saveSetupNode(t, "lr-1", "One", "codex", nil, r.heart)
	saveSetupNode(t, "lr-2", "Two", "codex", nil, r.heart)
	if _, _, err := runSetup(t, ""); err == nil || !strings.Contains(err.Error(), "--name") || len(r.calls) != 0 {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := runSetup(t, "", "--name", "Two"); err != nil {
		t.Fatal(err)
	}
	wantArgs(t, r.connect(), "--binding-id=lr-2")
}

func TestRunnerSetupSignsInOnce(t *testing.T) {
	signedOut := func() (*runnerIdentity, error) { return nil, auth.ErrTokenDataNotFound }
	for name, tc := range map[string]struct {
		signedOut, interactive bool
		connects               []error
		loginErr               error
		logins, connected      int
		wantErr                string
	}{
		"first use":           {signedOut: true, interactive: true, logins: 1, connected: 1},
		"expired":             {interactive: true, connects: []error{setupExit(apperrors.ExitCodeAuth)}, logins: 1, connected: 2},
		"no terminal":         {signedOut: true, wantErr: "dws auth login"},
		"login given up":      {signedOut: true, interactive: true, loginErr: errors.New("x"), logins: 1, wantErr: "登录没有完成"},
		"expired no terminal": {connects: []error{setupExit(apperrors.ExitCodeAuth)}, connected: 1, wantErr: "dws auth login"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSetupRig(t)
			setupOrca(t, setupOneBot)
			r.connects, r.loginErr = tc.connects, tc.loginErr
			testseam.Swap(t, &runnerSetupInteractive, func() bool { return tc.interactive })
			if tc.signedOut {
				testseam.Swap(t, &runnerCurrentOwner, signedOut)
			}
			_, _, err := runSetup(t, "")
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v", err)
			}
			if r.count("login") != tc.logins || r.count("connect") != tc.connected {
				t.Errorf("logins %d, connects %d", r.count("login"), r.count("connect"))
			}
		})
	}
}

func TestRunnerSetupRetriesOnlyWhatMayPass(t *testing.T) {
	network, refused := setupExit(apperrors.ExitCodeAPI), setupExit(apperrors.ExitCodeValidation)
	for name, tc := range map[string]struct {
		connects []error
		tries    int
		ok       bool
	}{
		"network blip":    {[]error{network, errors.New("start")}, 3, true},
		"network down":    {[]error{network, network, network, network}, 3, false},
		"account refused": {[]error{refused}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSetupRig(t)
			setupOrca(t, setupOneBot)
			r.connects = tc.connects
			if _, _, err := runSetup(t, ""); (err == nil) != tc.ok || r.count("connect") != tc.tries {
				t.Errorf("err = %v, tries = %d", err, r.count("connect"))
			}
		})
	}
}

func TestRunnerSetupReportsWhatIsNotReady(t *testing.T) {
	r := newSetupRig(t)
	setupOrca(t, setupOneBot)
	r.noSkill, r.heart = true, connectHeartbeat{Pid: 4242, LastError: "登录已失效，请执行 dws auth login"}
	out, errOut, err := runSetup(t, "")
	if err != nil || !strings.Contains(out, `"state": "reconnecting"`) || !strings.Contains(out, `"skill": false`) {
		t.Fatalf("out = %s, err = %v", out, err)
	}
	if !strings.Contains(errOut, "还没连上的原因：登录已失效") || !strings.Contains(errOut, "技能没有装上") {
		t.Errorf("stderr = %s", errOut)
	}
}

func TestRunnerSetupRefusesWhereItWouldDoHarm(t *testing.T) {
	r := newSetupRig(t)
	if _, _, err := runSetup(t, "", "--channel", "codex", "--orca-bot", "a"); err == nil {
		t.Error("a Bot needs the orca channel")
	}
	if _, _, err := runSetup(t, "", "--mock"); err == nil {
		t.Error("mock must be refused")
	}
	t.Setenv(runnerTaskEnv, "lr-1")
	if _, _, err := runSetup(t, ""); err == nil || !strings.Contains(err.Error(), "自己的终端") {
		t.Errorf("err = %v", err)
	}
	if len(r.calls) != 0 {
		t.Errorf("ran %q", r.calls)
	}
}

func TestRunnerSetupPreviewChangesNothing(t *testing.T) {
	r := newSetupRig(t)
	out, _, err := runSetup(t, "", "--dry-run")
	if err != nil || !strings.Contains(out, "choose_default_bot") || len(r.calls) != 0 {
		t.Errorf("out = %s, err = %v, calls = %q", out, err, r.calls)
	}
}

func TestRunnerSetupRunsThisBinary(t *testing.T) {
	preserveDaemonHooks(t)
	daemonExecutable = func() (string, error) { return "/bin/sh", nil }
	var errOut bytes.Buffer
	err := runnerSetupDWS(context.Background(), []string{"A=b"}, nil, &errOut, "-c", "echo $A >&2; exit 2")
	var exit interface{ ExitCode() int }
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || errOut.String() != "b\n" {
		t.Errorf("err = %v, stderr = %q", err, errOut.String())
	}
	daemonExecutable = func() (string, error) { return "", errors.New("gone") }
	if runnerSetupDWS(context.Background(), nil, nil, io.Discard) == nil {
		t.Error("want an error")
	}
}

func TestRunnerSetupAsksNobodyOnDevNull(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	testseam.Swap(t, &os.Stdin, null)
	if runnerSetupInteractive() {
		t.Error("an agent without a terminal would be asked a question")
	}
}

func TestRunnerAutoPermissionReachesTheAgent(t *testing.T) {
	t.Setenv("DWS_AGENT_CMD", "")
	dir := t.TempDir()
	for _, bin := range []string{"codex", "claude", "qodercli"} {
		if err := os.WriteFile(filepath.Join(dir, bin), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	for _, ch := range runnerAutoChannels {
		cmd := newRunnerConnectCommand()
		if err := cmd.ParseFlags([]string{"--agent-permission-mode", "auto"}); err != nil {
			t.Fatal(err)
		}
		opts, err := parseRunnerAgentOptions(cmd, ch)
		if err != nil || !opts.Auto || opts.Yolo || opts.CodexInitialPermissionMode != "auto" {
			t.Fatalf("%s: opts = %+v, err = %v", ch, opts, err)
		}
		fwd, err := runnerNewForwarder(context.Background(), runnerBinding{Channel: ch, BindingID: "b", Options: opts})
		if err != nil {
			t.Fatal(err)
		}
		switch f := fwd.(type) {
		case *codexAppServerForwarder:
			if p := f.threadParams(""); p["approvalsReviewer"] != "auto_review" || p["sandbox"] != "workspace-write" {
				t.Errorf("codex params = %v", p)
			}
		case *qoderStreamForwarder:
			if args := strings.Join(f.commandArgs(), " "); !strings.Contains(args, "--permission-mode auto") || strings.Contains(args, "--tools") {
				t.Errorf("%s args = %s", ch, args)
			}
		case *execForwarder:
			for _, argv := range [][]string{f.argv, f.streamArgv} {
				if !strings.HasSuffix(strings.Join(argv, " "), "--permission-mode auto") {
					t.Errorf("%s argv = %q", ch, argv)
				}
			}
		}
	}
	cmd := newRunnerConnectCommand()
	_ = cmd.ParseFlags([]string{"--agent-permission-mode", "auto"})
	if _, err := parseRunnerAgentOptions(cmd, "opencode"); err == nil {
		t.Error("an Agent without its own review must refuse auto")
	}
}

func TestRunnerFindsAgentsOutsideThePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	bin := filepath.Join(home, ".qoder", "bin", "qodercli", "qodercli-1.2.3")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := locateBinary(agentSpecs["qoder"].bins, agentSpecs["qoder"].globs); !ok || got != bin {
		t.Errorf("got %q, %v", got, ok)
	}
}

func TestRunnerKeepsTheProxyAfterARestart(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
	t.Setenv("ALL_PROXY", "http://me:secret@proxy:80")
	env := runnerDaemonEnv("k", runnerBinding{})
	if !slices.Contains(env, [2]string{"HTTPS_PROXY", "http://127.0.0.1:7890"}) {
		t.Error("an Agent behind a local proxy loses its model after a restart")
	}
	for _, kv := range env {
		if strings.Contains(kv[1], "secret") {
			t.Errorf("password kept in %s", kv[0])
		}
	}
}
