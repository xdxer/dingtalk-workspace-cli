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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

const (
	orcaTestShow   = "terminal show --terminal term_1"
	orcaTestSend   = "orchestration send --to bot:b1 --from term_1 --type question"
	orcaTestInboxA = "orchestration inbox --terminal run:run_1 --full --limit 50"
	orcaTestRoster = `{"bots":[{"id":"b1","name":"周报助手"},{"id":"b2","name":"风险助手"}]}`
)

func orcaTestTerminal(handle string) string {
	return `{"terminal":{"handle":"` + handle + `","connected":true,"agentIdentity":null}}`
}

func orcaTestReceipt(id, to, run string) string {
	return fmt.Sprintf(`{"message":{"id":%q,"to_handle":%q,"run_id":%q}}`, id, to, run)
}

func orcaTestRefusal(command, code, message, data string) orcaStep {
	return orcaStep{command, fmt.Sprintf(`{"ok":false,"error":{"code":%q,"message":%q,"data":%s}}`, code, message, data)}
}

type orcaMailFixture struct {
	t      *testing.T
	w      *runnerWorker
	client *stubRunnerBridgeClient
	now    time.Time
	retry  orcaMailRetry
}

func newOrcaMailFixture(t *testing.T) *orcaMailFixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(orcaBotsLocalEnableEnv, "")
	testseam.Swap(t, &runnerConfigDir, func() string { return dir })
	x := &orcaMailFixture{t: t, now: time.Date(2026, 12, 25, 1, 5, 0, 0, time.UTC), client: &stubRunnerBridgeClient{orcaBotsEnabled: true, proactiveNotifyEnabled: true}}
	testseam.Swap(t, &runnerNow, func() time.Time { return x.now })
	x.restart()
	return x
}

// restart keeps only what is on disk.
func (x *orcaMailFixture) restart() {
	f := &orcaForwarder{
		bin: "orca", localRunner: true, mailboxTitle: "dws-orca-runner-x",
		sessions: newOpencodeSessions(filepath.Join(runnerConfigDir(), "orca-sessions.json")),
	}
	x.w = &runnerWorker{
		binding: runnerBinding{BindingID: "lr-1", Channel: "orca", Profile: "p1"}, client: x.client, fwd: f,
		botsRefresh: make(chan struct{}, 1), deliveryCtx: context.Background(),
	}
	x.w.botsEnabled.Store(true)
	x.w.proactiveNotifyEnabled.Store(true)
	x.retry = orcaMailRetry{}
}

func (x *orcaMailFixture) script(steps ...orcaStep) *orcaForwarder {
	x.t.Helper()
	f := x.w.fwd.(*orcaForwarder)
	scripted := scriptedOrca(x.t, steps...)
	run := orcaExecCommand
	testseam.Swap(x.t, &orcaExecCommand, func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := run(ctx, name, args...)
		f.env = scripted.env
		return cmd
	})
	return f
}

// open stands for an earlier delivery that set up the mailbox.
func (x *orcaMailFixture) open() {
	x.w.updateOrcaMailState(func(s *orcaMailState) { s.RunID, s.Terminal = "run_1", "term_1" })
	x.w.bindOrcaMail("term_1")
}

func (x *orcaMailFixture) wantState(want orcaMailState) {
	x.t.Helper()
	if state := x.w.orcaMailState(); !reflect.DeepEqual(state, want) {
		x.t.Fatalf("state = %+v, want %+v", state, want)
	}
}

// sent stands for a mail that a Bot session took earlier.
func (x *orcaMailFixture) sent(id, session string) {
	x.w.updateOrcaMailState(func(s *orcaMailState) { s.Sent = []orcaSentMail{{ID: id, Session: session}} })
}

func (x *orcaMailFixture) deliver(ctx context.Context, resumeID string, steps ...orcaStep) runnerCompleteRequest {
	x.t.Helper()
	x.script(steps...)
	x.w.executeTask(ctx, runnerClaimedTask{
		TaskID: fmt.Sprintf("task-%d", len(x.client.completes)), AssignmentID: "a1", Operation: runnerOpELOrcaBotV1,
		Instruction: "整理一下周报", ResumeSessionID: resumeID,
		InputJSON: `{"_xiaoding_route":{"kind":"orca_bot","botId":"b1","sessionTitle":"整理周报","mail":true}}`,
	})
	return x.client.completes[len(x.client.completes)-1]
}

// collect runs one round of the receive loop and returns "title：summary".
func (x *orcaMailFixture) collect(steps ...orcaStep) []string {
	x.t.Helper()
	f := x.script(steps...)
	before := len(x.client.notifies)
	x.w.forwardOrcaMail(x.t.Context(), f, &x.retry)
	var got []string
	for _, req := range x.client.notifies[before:] {
		got = append(got, req.Title+"："+req.Summary)
	}
	return got
}

func orcaTestMail(sequence int, from, thread, payload, body string) string {
	return fmt.Sprintf(`{"id":"m%d","sequence":%d,"type":"status","subject":"Re: 整理周报","thread_id":%q,"from_handle":%q,"payload":%s,"body":%q,"created_at":"2026-12-25T01:02:03Z"}`,
		sequence, sequence, thread, from, payload, body)
}

func orcaTestReply(sequence int, body string) string {
	return orcaTestMail(sequence, "orca_session_id:home", "req-1", strconv.Quote(`{"requestId":"req-1","botAnswer":{"from":"周报助手"}}`), body)
}

func orcaTestNotice(sequence int, from, body string) string {
	return orcaTestMail(sequence, from, "req-1", "null", body)
}

func wantOrcaMail(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func requireOrcaMailFailure(t *testing.T, got runnerCompleteRequest, code string) {
	t.Helper()
	if got.Status != "failed" || got.ErrorCode != code || got.Meta.ExternalSessionID != "" {
		t.Fatalf("completion = %+v, want %s", got, code)
	}
}

func TestCrossPlatformCoverageOrcaMailDelivery(t *testing.T) {
	t.Run("first mail opens the mailbox", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		title := "--title dws-orca-mail-x"
		var sent *exec.Cmd
		// A turn that waits for its answer holds the Bot. Mail does not queue behind it.
		release, _ := x.w.turns.acquire(t.Context(), "bot:b1")
		defer release()
		steps := []orcaStep{
			orcaOK("terminal list", `{"terminals":[{"handle":"term_9","title":"dws-orca-runner-x","connected":true}]}`),
			orcaOK("worktree ps", `{"worktrees":[{"hostId":"local","address":{"environment":"local","worktree":"id:w1"}}]}`),
			orcaOK("terminal create --worktree id:w1 "+title, orcaTestTerminal("term_1")),
			orcaOK(orcaTestShow, orcaTestTerminal("term_1")),
			orcaOK("orchestration run-create --objective "+orcaMailObjective+" --from term_1", `{"run":{"id":"run_1"}}`),
			orcaOK(orcaTestSend+" --subject 整理周报 --body-file - --full --json", orcaTestReceipt("req-1", "orca_session_id:home", "run_1")),
		}
		f := x.script(steps...)
		run := orcaExecCommand
		testseam.Swap(t, &orcaExecCommand, func(ctx context.Context, name string, args ...string) *exec.Cmd {
			sent = run(ctx, name, args...)
			return sent
		})
		reply, session, err := x.w.forwardTurn(t.Context(), "dm", "", runnerClaimedTask{
			TaskID: "t1", Operation: runnerOpELOrcaBotV1, Instruction: "整理一下周报",
			InputJSON: `{"_xiaoding_route":{"kind":"orca_bot","botId":"b1","sessionTitle":"整理周报","mail":true}}`,
		}, nil)
		if err != nil || reply != orcaMailDelivered || session != "orca-bot:b1:home" {
			t.Fatalf("reply=%q session=%q err=%v", reply, session, err)
		}
		stdin := sent.Stdin.(*strings.Reader)
		_, _ = stdin.Seek(0, io.SeekStart)
		if body, _ := io.ReadAll(stdin); string(body) != "整理一下周报"+orcaMailNote {
			t.Fatalf("body = %q", body)
		}
		x.wantState(orcaMailState{RunID: "run_1", Terminal: "term_1", Sent: []orcaSentMail{{ID: "req-1", Session: session}}})
		if _, waits := f.lateAnswers.Load("req-1"); waits {
			t.Fatal("mail must not be followed as a late answer too")
		}
		// The session can be quoted: it survives a restart.
		x.restart()
		if chat, err := x.w.issuedBotChat(x.w.fwd.(*orcaForwarder), runnerSessions(x.w.fwd, "dm"), "b1", session); chat != "home" || err != nil {
			t.Fatalf("chat=%q err=%v", chat, err)
		}
	})

	t.Run("open mailbox needs two calls", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		got := x.deliver(t.Context(), "", orcaOK(orcaTestShow, orcaTestTerminal("term_1")),
			orcaOK(orcaTestSend, orcaTestReceipt("req-1", "orca_session_id:home", "run_1")))
		if got.Status != "completed" || got.OutputText != "delivered" || got.Meta.ExternalSessionID != "orca-bot:b1:home" {
			t.Fatalf("completion = %+v", got)
		}
	})

	// The Home of a busy Bot coordinates a Run. Orca files the mail there.
	t.Run("bot coordinates its own run", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		got := x.deliver(t.Context(), "", orcaOK(orcaTestShow, orcaTestTerminal("term_1")),
			orcaOK(orcaTestSend, orcaTestReceipt("req-1", "run:run_bot", "run_bot")),
			orcaOK("bot chats --bot b1", `{"chats":[{"id":"home","home":true}]}`))
		if got.Status != "completed" || got.Meta.ExternalSessionID != "orca-bot:b1:home" {
			t.Fatalf("completion = %+v", got)
		}
	})

	// The mail is out, so an unknown chat must not turn it into a failure.
	t.Run("home chat unknown", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		got := x.deliver(t.Context(), "", orcaOK(orcaTestShow, orcaTestTerminal("term_1")),
			orcaOK(orcaTestSend, orcaTestReceipt("req-1", "run:run_bot", "run_bot")), orcaFailure("bot chats --bot b1", "runtime_timeout"))
		if got.Status != "completed" || got.OutputText != "delivered" || got.Meta.ExternalSessionID != "" {
			t.Fatalf("completion = %+v", got)
		}
	})

	t.Run("new chat", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		f := x.script(orcaOK(orcaTestShow, orcaTestTerminal("term_1")),
			orcaOK(orcaTestSend+" --subject 小钉任务 --body-file - --full --chat new", orcaTestReceipt("req-1", "orca_session_id:c9", "run_1")))
		reply, session, err := x.w.deliverBotMail(t.Context(), f, "dm", "", &runnerOrcaBotRoute{BotID: "b1", NewSession: true}, "hi")
		if err != nil || reply != orcaMailDelivered || session != "orca-bot:b1:c9" {
			t.Fatalf("reply=%q session=%q err=%v", reply, session, err)
		}
	})
}

func TestCrossPlatformCoverageOrcaMailNotDelivered(t *testing.T) {
	show := orcaOK(orcaTestShow, orcaTestTerminal("term_1"))
	for name, tc := range map[string]struct {
		step orcaStep
		code string
	}{
		"paused":           {orcaFailure(orcaTestSend, "bot_paused"), "ORCA_BOT_PAUSED"},
		"not found":        {orcaFailure(orcaTestSend, "bot_not_found"), "ORCA_BOT_NOT_FOUND"},
		"bots off":         {orcaFailure(orcaTestSend, "bots_disabled"), "ORCA_BOTS_DISABLED"},
		"home closed":      {orcaTestRefusal(orcaTestSend, "session_not_live", "its chat was closed", "null"), "ORCA_BOT_CHAT_CLOSED"},
		"run gone":         {orcaFailure(orcaTestSend, "run_not_found"), "ORCA_BOT_REFUSED"},
		"refused":          {orcaTestRefusal(orcaTestSend, "forbidden", "no", `{"effectsApplied":false}`), "ORCA_BOT_REFUSED"},
		"request not sent": {orcaTestRefusal(orcaTestSend, "runtime_timeout", "no", `{"requestSent":false}`), "ORCA_UNAVAILABLE"},
		// Nothing is replayed, although Orca offers it.
		"timed out":      {orcaTestRefusal(orcaTestSend, "runtime_timeout", "?", `{"orchestrationRequestId":"r1"}`), "ORCA_RESULT_UNKNOWN"},
		"garbled":        {orcaStep{orcaTestSend, "oops"}, "ORCA_RESULT_UNKNOWN"},
		"other run":      {orcaOK(orcaTestSend, orcaTestReceipt("req-1", "orca_session_id:home", "run_unbound")), "ORCA_RESULT_UNKNOWN"},
		"empty receipt":  {orcaOK(orcaTestSend, `{}`), "ORCA_RESULT_UNKNOWN"},
		"unknown reason": {orcaFailure(orcaTestSend, "surprise"), "ORCA_RESULT_UNKNOWN"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newOrcaMailFixture(t)
			x.open()
			requireOrcaMailFailure(t, x.deliver(t.Context(), "", show, tc.step), tc.code)
			if name == "run gone" || name == "other run" {
				got := x.deliver(t.Context(), "", show, orcaFailure("orchestration run-use --id run_1 --from term_1", "run_not_found"),
					orcaOK("orchestration run-create", `{"run":{"id":"run_2"}}`), orcaOK(orcaTestSend, orcaTestReceipt("req-2", "orca_session_id:home", "run_2")))
				if got.Status != "completed" || x.w.orcaMailState().RunID != "run_2" {
					t.Fatalf("next mail = %+v", got)
				}
			}
		})
	}

	t.Run("orca is not running", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		requireOrcaMailFailure(t, x.deliver(t.Context(), "", orcaFailure("terminal show", "runtime_unavailable"), orcaFailure("terminal list", "runtime_unavailable")), "ORCA_UNAVAILABLE")
	})
	t.Run("no cli", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		testseam.Swap(t, &orcaExecCommand, exec.CommandContext)
		x.w.fwd.(*orcaForwarder).bin = filepath.Join(t.TempDir(), "missing")
		x.w.executeTask(t.Context(), runnerClaimedTask{TaskID: "t1", Operation: runnerOpELOrcaBotV1, Instruction: "hi",
			InputJSON: `{"_xiaoding_route":{"kind":"orca_bot","botId":"b1","mail":true}}`})
		requireOrcaMailFailure(t, x.client.completes[0], "ORCA_UNAVAILABLE")
	})
	t.Run("no run", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.w.updateOrcaMailState(func(s *orcaMailState) { s.Terminal = "term_1" })
		requireOrcaMailFailure(t, x.deliver(t.Context(), "", show, orcaOK("orchestration run-create", `{"run":{"id":"--bad"}}`)), "ORCA_BOT_REFUSED")
		if state := x.w.orcaMailState(); state.RunID != "" {
			t.Fatalf("state = %+v", state)
		}
	})
	t.Run("deadline before sending", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		f := x.script()
		_, _, err := x.w.deliverBotMail(ctx, f, "dm", "", &runnerOrcaBotRoute{BotID: "b1"}, "hi")
		requireOrcaError(t, err, orcaCodeUnavailable, false)
	})
	t.Run("cancelled while the mailbox opens", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		ctx, cancel := context.WithCancel(t.Context())
		f := x.script(show, orcaFailure("terminal list", "aborted"))
		run := orcaExecCommand
		testseam.Swap(t, &orcaExecCommand, func(_ context.Context, name string, args ...string) *exec.Cmd {
			cancel()
			return run(context.Background(), name, args...)
		})
		_, _, err := x.w.deliverBotMail(ctx, f, "dm", "", &runnerOrcaBotRoute{BotID: "b1"}, "hi")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("cut off while sending", func(t *testing.T) {
		x := newOrcaMailFixture(t)
		x.open()
		f := x.script(show)
		run := orcaExecCommand
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		testseam.Swap(t, &orcaExecCommand, func(c context.Context, name string, args ...string) *exec.Cmd {
			if args[1] != "send" {
				return run(c, name, args...)
			}
			time.AfterFunc(50*time.Millisecond, cancel)
			return exec.CommandContext(c, "sh", "-c", "exec sleep 20")
		})
		_, _, err := x.w.deliverBotMail(ctx, f, "dm", "", &runnerOrcaBotRoute{BotID: "b1"}, "hi")
		requireOrcaError(t, err, orcaCodeResultUnknown, true)
	})
}

func TestCrossPlatformCoverageOrcaMailResume(t *testing.T) {
	const session = "orca-bot:b1:c1"
	show := orcaOK(orcaTestShow, orcaTestTerminal("term_1"))
	toChat := orcaTestSend + " --subject 整理周报 --body-file - --full --chat c1"
	closed := orcaTestRefusal(toChat, "session_not_live", "Agent session c1 has ended: its chat was closed. No message was sent.", "null")
	delivered := orcaOK(toChat, orcaTestReceipt("req-1", "orca_session_id:c1", "run_1"))
	setup := func(t *testing.T) *orcaMailFixture {
		x := newOrcaMailFixture(t)
		x.open()
		if _, err := x.w.registerProactiveBotChatSession("b1", "c1"); err != nil {
			t.Fatal(err)
		}
		return x
	}

	x := setup(t)
	if got := x.deliver(t.Context(), session, show, delivered); got.Status != "completed" || got.Meta.ExternalSessionID != session {
		t.Fatalf("completion = %+v", got)
	}
	if got := x.deliver(t.Context(), session, show, closed, orcaOK("bot chats open c1 --bot b1", "{}"), delivered); got.Status != "completed" {
		t.Fatalf("reopened = %+v", got)
	}
	requireOrcaMailFailure(t, x.deliver(t.Context(), session, show, closed, orcaOK("bot chats open c1", "{}"), closed), "ORCA_BOT_CHAT_CLOSED")
	requireOrcaMailFailure(t, x.deliver(t.Context(), session, show, closed, orcaFailure("bot chats open c1", "gone")), "ORCA_BOT_CHAT_CLOSED")
	requireOrcaMailFailure(t, x.deliver(t.Context(), session, show, orcaOK(toChat, orcaTestReceipt("req-1", "orca_session_id:c2", "run_1"))), "ORCA_RESULT_UNKNOWN")

	x = setup(t)
	requireOrcaMailFailure(t, x.deliver(t.Context(), "orca-bot:b1:unknown"), "RESUME_FAILED")
	requireOrcaMailFailure(t, x.deliver(t.Context(), "orca-bot:b2:c1"), "ORCA_BOT_SESSION_MISMATCH")
	x.w.issued[session] = "fenced"
	requireOrcaMailFailure(t, x.deliver(t.Context(), session), "RESUME_FAILED")
}

func TestCrossPlatformCoverageOrcaMailboxLifecycle(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	x.w.updateOrcaMailState(func(s *orcaMailState) { s.Sequence = 7 })
	x.restart()

	// A restart binds the terminal again, once.
	use := orcaOK("orchestration run-use --id run_1 --from term_1", "{}")
	show := orcaOK(orcaTestShow, orcaTestTerminal("term_1"))
	open := func(wantTerminal, wantRun string, steps ...orcaStep) {
		t.Helper()
		terminal, runID, err := x.w.openOrcaMailbox(t.Context(), x.script(steps...))
		if err != nil || terminal != wantTerminal || runID != wantRun {
			t.Fatalf("terminal=%q run=%q err=%v", terminal, runID, err)
		}
	}
	open("term_1", "run_1", show, use)
	open("term_1", "run_1", show)

	// Another terminal takes over the same Run, and nothing is read twice.
	open("term_2", "run_1", orcaFailure("terminal show", "terminal_handle_stale"),
		orcaOK("terminal list", `{"terminals":[{"handle":"term_2","title":"dws-orca-mail-x","connected":true}]}`),
		orcaOK("terminal show", orcaTestTerminal("term_2")), orcaOK("orchestration run-use --id run_1 --from term_2", "{}"))
	x.wantState(orcaMailState{RunID: "run_1", Terminal: "term_2", Sequence: 7})

	// Orca can be unable to answer; only a missing Run is replaced.
	x.restart()
	show2 := orcaOK("terminal show --terminal term_2", orcaTestTerminal("term_2"))
	_, _, err := x.w.openOrcaMailbox(t.Context(), x.script(show2, orcaFailure("orchestration run-use", "runtime_timeout")))
	requireOrcaError(t, err, orcaCodeBotRefused, false)
	open("term_2", "run_2", show2, orcaFailure("orchestration run-use", "run_not_found"), orcaOK("orchestration run-create", `{"run":{"id":"run_2"}}`))
	x.restart()
	x.wantState(orcaMailState{RunID: "run_2", Terminal: "term_2"})

	// A new terminal whose shell still starts is remembered, not created again.
	x = newOrcaMailFixture(t)
	x.w.fwd.(*orcaForwarder).workDir = t.TempDir()
	_, _, err = x.w.openOrcaMailbox(t.Context(), x.script(orcaOK("terminal list", `{"terminals":[]}`),
		orcaOK("terminal create", orcaTestTerminal("term_1")), orcaFailure("terminal show", "starting")))
	requireOrcaError(t, err, orcaCodeBotRefused, false)
	open("term_1", "run_1", show, orcaOK("orchestration run-create", `{"run":{"id":"run_1"}}`))

	// Mail that arrives together shares one mailbox.
	x = newOrcaMailFixture(t)
	x.w.fwd.(*orcaForwarder).workDir = t.TempDir()
	f := x.script(orcaOK("terminal list", `{"terminals":[]}`), orcaOK("terminal create", orcaTestTerminal("term_1")), show,
		orcaOK("orchestration run-create", `{"run":{"id":"run_1"}}`), show, show)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if terminal, runID, err := x.w.openOrcaMailbox(t.Context(), f); terminal != "term_1" || runID != "run_1" || err != nil {
				t.Errorf("terminal=%q run=%q err=%v", terminal, runID, err)
			}
		})
	}
	wg.Wait()

	if err := os.WriteFile(x.w.orcaMailStatePath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.restart()
	x.wantState(orcaMailState{})
}

func TestCrossPlatformCoverageOrcaMailForwarding(t *testing.T) {
	x := newOrcaMailFixture(t)
	wantOrcaMail(t, x.collect()) // without a Run there is nothing to read
	x.open()
	if _, err := x.w.registerProactiveBotChatSession("b1", "home"); err != nil {
		t.Fatal(err)
	}
	x.w.proactiveNotifyEnabled.Store(false)
	wantOrcaMail(t, x.collect())
	x.w.proactiveNotifyEnabled.Store(true)

	// Two answers to one mail, newest first as Orca lists them.
	long := strings.Repeat("长", orcaNotifySummaryMaxRunes+10)
	inbox := orcaTestInbox(orcaTestReply(5, "NO_REPLY"), orcaTestReply(4, long), orcaTestReply(3, "先收到了"))
	got := x.collect(orcaOK(orcaTestInboxA, inbox))
	if len(got) != 2 || got[0] != "整理周报：先收到了" || len([]rune(got[1])) < orcaNotifySummaryMaxRunes || len([]rune(got[1])) > orcaNotifySummaryMaxRunes+10 {
		t.Fatalf("got %d messages", len(got))
	}
	first := x.client.notifies[0]
	if first.EventID != "mail:m3" || first.Kind != runnerNotifyKindBotReport || first.BindingID != "lr-1" || first.BotID != "b1" ||
		first.BotName != "周报助手" || first.ChatID != "home" || first.MetaJSON != `{"chatId":"home","source":"orca_bot_mail"}` ||
		first.OccurredAtMs != time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC).UnixMilli() {
		t.Fatalf("request = %+v", first)
	}

	x.restart()
	if state := x.w.orcaMailState(); state.Sequence != 5 {
		t.Fatalf("state = %+v", state)
	}
	wantOrcaMail(t, x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(6, "做好了"), orcaTestReply(5, "NO_REPLY")))), "整理周报：做好了")
	wantOrcaMail(t, x.collect(orcaFailure(orcaTestInboxA, "runtime_unavailable")))
}

func TestCrossPlatformCoverageOrcaMailRetryAndDrop(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	inbox := orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(2, "第二封"), orcaTestReply(1, "第一封")))
	roster := orcaOK("bot list", orcaTestRoster) // this chat was never registered
	fail := errors.New("offline")
	x.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) { return runnerNotifyData{}, fail }

	wantOrcaMail(t, x.collect(inbox, roster), "整理周报：第一封")
	if x.w.orcaMailState().Sequence != 0 {
		t.Fatal("a failed mail must be sent again")
	}
	wantOrcaMail(t, x.collect()) // waits before it tries again
	x.now = x.now.Add(orcaNotifyRetryDelay(1))
	wantOrcaMail(t, x.collect(inbox), "整理周报：第一封")
	if x.client.notifies[0] != x.client.notifies[1] {
		t.Fatal("a retry must repeat the same request")
	}
	x.now = x.now.Add(orcaNotifyRetryDelay(1))
	wantOrcaMail(t, x.collect())
	x.now = x.now.Add(orcaNotifyRetryDelay(2))

	// The server will never take the first one, so the second may follow.
	x.client.notifyFn = func(req runnerNotifyRequest) (runnerNotifyData, error) {
		if req.EventID == "mail:m1" {
			return runnerNotifyData{}, &runnerRPCError{Tool: runnerToolNotify, Code: runnerErrInvalidArgument}
		}
		return runnerNotifyData{}, nil
	}
	wantOrcaMail(t, x.collect(inbox), "整理周报：第一封", "整理周报：第二封")
	if x.w.orcaMailState().Sequence != 2 || x.retry.attempts != 0 {
		t.Fatalf("state = %+v retry = %+v", x.w.orcaMailState(), x.retry)
	}

	for _, err := range []error{
		&runnerRPCError{Tool: runnerToolNotify, Code: runnerErrProactiveNotifyDisabled}, errors.New("unknown tool"),
	} {
		x.w.proactiveNotifyEnabled.Store(true)
		x.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) { return runnerNotifyData{}, err }
		x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(3, "第三封"))))
		if x.w.notifiesOwner() || x.w.orcaMailState().Sequence != 2 || x.retry.attempts != 0 {
			t.Fatalf("%v: state = %+v", err, x.w.orcaMailState())
		}
	}
}

// A computer that was off for a day may read its mail before it is online. One
// mail that never gets through must still not block the rest for good.
func TestCrossPlatformCoverageOrcaMailGivesUpAfterADay(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	x.now = x.now.Add(orcaMailMaxAge)
	x.retry.attempts = 9 // while it was younger; these do not count
	x.client.notifyFn = func(req runnerNotifyRequest) (runnerNotifyData, error) {
		if req.EventID == "mail:m1" {
			return runnerNotifyData{}, errors.New("offline")
		}
		return runnerNotifyData{}, nil
	}
	inbox := orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(2, "第二封"), orcaTestReply(1, "第一封")))
	steps := []orcaStep{inbox, orcaOK("bot list", orcaTestRoster)}
	for range orcaMailLateTries {
		wantOrcaMail(t, x.collect(steps...), "整理周报：第一封")
		if x.w.orcaMailState().Sequence != 0 {
			t.Fatal("given up too early")
		}
		x.now = x.now.Add(orcaNotifyRetryMax)
		steps = []orcaStep{inbox}
	}
	wantOrcaMail(t, x.collect(inbox), "整理周报：第一封", "整理周报：第二封")
	if x.w.orcaMailState().Sequence != 2 {
		t.Fatalf("state = %+v", x.w.orcaMailState())
	}
}

func TestCrossPlatformCoverageOrcaMailStopsMidway(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	x.now = x.now.Add(orcaMailMaxAge)
	x.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) {
		return runnerNotifyData{}, &runnerRPCError{Tool: runnerToolNotify, Code: runnerErrProactiveNotifyDisabled}
	}
	inbox := orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(2, "第二封"), orcaTestReply(1, "第一封")))
	wantOrcaMail(t, x.collect(inbox, orcaOK("bot list", orcaTestRoster)), "整理周报：第一封")
	if x.w.orcaMailState().Sequence != 0 {
		t.Fatal("old mail must wait until notices are on again")
	}
}

// The server's deadline is 30 seconds away, which a fast clock has already passed.
func TestCrossPlatformCoverageOrcaMailIgnoresAFastClock(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	x.script(orcaOK(orcaTestShow, orcaTestTerminal("term_1")), orcaOK(orcaTestSend, orcaTestReceipt("req-1", "orca_session_id:home", "run_1")))
	x.w.executeTask(t.Context(), runnerClaimedTask{
		TaskID: "task-1", AssignmentID: "a1", Operation: runnerOpELOrcaBotV1, Instruction: "整理一下周报",
		InputJSON:  `{"_xiaoding_route":{"kind":"orca_bot","botId":"b1","sessionTitle":"整理周报","mail":true}}`,
		DeadlineMs: time.Now().Add(-5 * time.Second).UnixMilli(),
	})
	if got := x.client.completes[0]; got.Status != "completed" {
		t.Fatalf("complete = %+v", got)
	}
}

func TestCrossPlatformCoverageOrcaMailReadsBackFarEnough(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	x.w.updateOrcaMailState(func(s *orcaMailState) { s.Sequence = 10 })
	var rows []string
	for sequence := 10 + orcaMailPageSize + 1; sequence > 9; sequence-- {
		rows = append(rows, orcaTestReply(sequence, strconv.Itoa(sequence)))
	}
	got := x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(rows[:orcaMailPageSize]...)),
		orcaOK("orchestration inbox --terminal run:run_1 --full --limit 200", orcaTestInbox(rows...)), orcaOK("bot list", orcaTestRoster))
	if len(got) != orcaMailPageSize+1 || got[0] != "整理周报：11" {
		t.Fatalf("got %d messages, first %q", len(got), got[0])
	}
	// A full page that reaches the last read mail is enough.
	x.w.updateOrcaMailState(func(s *orcaMailState) { s.Sequence = 12 })
	if got := x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(rows[:orcaMailPageSize]...))); len(got) != orcaMailPageSize-1 {
		t.Fatalf("got %d messages", len(got))
	}
}

func TestCrossPlatformCoverageOrcaMailNotices(t *testing.T) {
	const chat = "orca_session_id:home"
	ended := "周报助手 ended its turn without answering your question, so do it yourself."
	turn := func(user, answer string) orcaStep {
		return orcaOK("agent read orca_session_id:home", fmt.Sprintf(`{"state":"done","entries":[{"kind":"message","role":"user","text":%q},{"kind":"message","role":"assistant","text":%q}]}`, user, answer))
	}
	asked := "[Reply: orca orchestration reply --id req-1 --body '<answer>']"
	roster := orcaOK("bot list", orcaTestRoster)
	for name, tc := range map[string]struct {
		from, body, want string
		steps            []orcaStep
	}{
		"paused":       {chat, "周报助手 was paused before it read your question, so do it yourself.", "它被暂停了，这条还没做完。", []orcaStep{roster}},
		"deleted":      {chat, "周报助手 was deleted before it read your question, so do it yourself.", "它被删掉了，这条没做完。", []orcaStep{orcaOK("bot list", `{"bots":[{"id":"b2","name":"风险助手"}]}`)}},
		"chat deleted": {chat, "周报助手's chat was deleted before it read your question.", "那个会话被关掉了，这条还没做完。", []orcaStep{roster}},
		"new chat":     {chat, "周报助手 started a new Chat before it answered your question.", "那个会话被关掉了，这条还没做完。", []orcaStep{roster}},
		"withdrawn":    {chat, "周报助手's owner removed your question before 周报助手 read it.", "这条在 Orca 里被撤掉了，没做完。", []orcaStep{roster}},
		"failed":       {chat, "周报助手's turn failed: secret detail. It ended without answering your question.", "它这一轮出错停下了，这条还没做完。", []orcaStep{roster}},
		"unpaired":     {chat, "周报助手's owner unpaired its computer from this one.", "它没能做完这条。", []orcaStep{roster}},
		"usage limit":  {chat, "周报助手's turn failed: limit. Your question hasn't been handled yet; 周报助手 continues on its own when the limit resets.", "它的用量到上限了，恢复后会自己接着做。", []orcaStep{roster}},
		"other mail":   {chat, "progress note", "", nil},

		"answered in chat":  {chat, ended, "周报好了", []orcaStep{turn(asked, "周报好了<!-- DONE -->"), roster}},
		"coordinating bot":  {"run:run_bot", ended, "周报好了", []orcaStep{turn(asked, "周报好了"), roster}},
		"silent":            {chat, ended, "", []orcaStep{turn(asked, "NO_REPLY")}},
		"blank":             {chat, ended, "", []orcaStep{turn(asked, " ")}},
		"chat has moved on": {chat, ended, "", []orcaStep{turn("别的事", "另一件事的结果")}},
		"next one started": {chat, ended, "周报好了", []orcaStep{orcaOK("agent read orca_session_id:home", fmt.Sprintf(`{"state":"working","entries":[
			{"kind":"message","role":"user","text":%q},{"kind":"message","role":"assistant","text":"我看看"},{"kind":"message","role":"assistant","text":"周报好了"},
			{"kind":"message","role":"user","text":"别的事"},{"kind":"message","role":"assistant","text":"另一件事"}]}`, asked)), roster}},
		"unknown sender": {"run:run_other", ended, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			x := newOrcaMailFixture(t)
			x.open()
			if _, err := x.w.registerProactiveBotChatSession("b1", "home"); err != nil {
				t.Fatal(err)
			}
			if name != "unknown sender" {
				x.sent("req-1", "orca-bot:b1:home")
				x.restart()
			}
			got := x.collect(append([]orcaStep{orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestNotice(1, tc.from, tc.body)))}, tc.steps...)...)
			if tc.want == "" {
				wantOrcaMail(t, got)
			} else {
				wantOrcaMail(t, got, "整理周报："+tc.want)
				if req := x.client.notifies[0]; req.BotID != "b1" || req.ChatID != "home" {
					t.Fatalf("request = %+v", req)
				}
			}
			if x.w.orcaMailState().Sequence != 1 {
				t.Fatalf("state = %+v", x.w.orcaMailState())
			}
		})
	}

	// An unreadable chat is tried a few times, then it must not block the rest.
	x := newOrcaMailFixture(t)
	x.open()
	inbox := orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestNotice(1, chat, ended)))
	for range orcaMailReadTries {
		wantOrcaMail(t, x.collect(inbox, orcaFailure("agent read", "runtime_timeout")))
		if x.w.orcaMailState().Sequence != 0 {
			t.Fatal("skipped too early")
		}
		x.now = x.now.Add(time.Hour)
	}
	wantOrcaMail(t, x.collect(inbox, orcaFailure("agent read", "runtime_timeout")))
	if x.w.orcaMailState().Sequence != 1 {
		t.Fatal("an unreadable chat blocks the mailbox")
	}
}

// These notices name the mail in their text only.
func TestCrossPlatformCoverageOrcaMailBotHasNotReadOrFinished(t *testing.T) {
	const undelivered = `周报助手's chat didn't hand your question msg_3fb39dc78370 ("整理周报") to its agent (the agent did not start), so 周报助手 hasn't read it yet. `
	for name, tc := range map[string]struct{ body, want string }{
		"waits for its owner": {`周报助手's chat is waiting for its owner to approve or answer something, so 周报助手 hasn't finished your question msg_3fb39dc78370 ("整理周报") yet. 周报助手 continues once they respond there.`,
			"它在 Orca 里等你确认，你点过之后它才会接着做。"},
		"needs a retry": {undelivered + "it waits as a Retry card in that chat, and a later turn won't send it on its own.",
			"它的会话没启动起来，还没看到这条。去 Orca 里点一下重试，它才会收到。"},
		"goes out later": {undelivered + "Orca hands it over on that chat's next turn that starts.",
			"它的会话没启动起来，还没看到这条，下次启动时会收到。"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newOrcaMailFixture(t)
			x.open()
			x.sent("msg_3fb39dc78370", "orca-bot:b1:c7")
			if _, err := x.w.registerProactiveBotChatSession("b1", "c7"); err != nil {
				t.Fatal(err)
			}
			inbox := orcaTestInbox(orcaTestMail(1, "run:run_bot", "", "null", tc.body))
			wantOrcaMail(t, x.collect(orcaOK(orcaTestInboxA, inbox), orcaOK("bot list", orcaTestRoster)), "整理周报："+tc.want)
			if req := x.client.notifies[0]; req.BotID != "b1" || req.ChatID != "c7" {
				t.Fatalf("request = %+v", req)
			}
		})
	}
}

func TestCrossPlatformCoverageOrcaMailRemembersTheLatest(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	show := orcaOK(orcaTestShow, orcaTestTerminal("term_1"))
	for i := range orcaMailSentMax + 2 {
		x.w.updateOrcaMailState(func(s *orcaMailState) { s.Sent = append(s.Sent, orcaSentMail{ID: strconv.Itoa(i)}) })
	}
	x.deliver(t.Context(), "", show, orcaOK(orcaTestSend, orcaTestReceipt("req-1", "orca_session_id:home", "run_1")))
	x.restart()
	sent := x.w.orcaMailState().Sent
	if len(sent) != orcaMailSentMax || sent[0].ID != "3" || sent[len(sent)-1] != (orcaSentMail{ID: "req-1", Session: "orca-bot:b1:home"}) {
		t.Fatalf("%d remembered, first %+v, last %+v", len(sent), sent[0], sent[len(sent)-1])
	}
}

func TestCrossPlatformCoverageOrcaMailSenderUnknown(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	// No Bot has this name any more: the answer still reaches the owner.
	wantOrcaMail(t, x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(1, "好了"))), orcaOK("bot list", `{"bots":[{"id":"b2","name":"风险助手"}]}`)), "整理周报：好了")
	if req := x.client.notifies[0]; req.BotID != "" || req.ChatID != "" || req.BotName != "周报助手" {
		t.Fatalf("request = %+v", req)
	}
	// A fenced chat cannot be continued, so it is not offered for quoting.
	x.w.issued["orca-bot:b1:home"] = "fenced"
	wantOrcaMail(t, x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(2, "又好了")))), "整理周报：又好了")
	if req := x.client.notifies[1]; req.BotID != "b1" || req.ChatID != "" {
		t.Fatalf("request = %+v", req)
	}
	// The chat must be on disk before the owner can quote it.
	x.sent("req-1", "orca-bot:b1:c5")
	inbox := orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestNotice(3, "run:run_bot", "周报助手 was paused before it read your question.")))
	x.w.issued["orca-bot:b1:c5"] = ""
	restore := connectSessionRename
	connectSessionRename = func(string, string) error { return errors.New("disk full") }
	wantOrcaMail(t, x.collect(inbox, orcaOK("bot list", orcaTestRoster)))
	connectSessionRename = restore
	if x.w.orcaMailState().Sequence != 2 {
		t.Fatalf("state = %+v", x.w.orcaMailState())
	}
	x.now = x.now.Add(time.Hour)
	wantOrcaMail(t, x.collect(inbox, orcaOK("bot list", orcaTestRoster)), "整理周报：它被暂停了，这条还没做完。")

	x.w.fwd.(*orcaForwarder).sessions = nil
	if bot, chat := x.w.orcaMailSession(orcaBotInboxRow{From: "orca_session_id:c1"}); bot != "" || chat != "c1" {
		t.Fatalf("bot=%q chat=%q", bot, chat)
	}
	wantOrcaMail(t, x.collect(orcaOK(orcaTestInboxA, `{"messages":[{"id":"m4","sequence":4,"from_handle":"orca_session_id:c1"}]}`)))
}

func TestCrossPlatformCoverageOrcaMailReplacesDoneNotice(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	if _, err := x.w.registerProactiveBotChatSession("b1", "home"); err != nil {
		t.Fatal(err)
	}
	wantOrcaMail(t, x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(1, "做好了")))), "整理周报：做好了")
	repliedAt := x.client.notifies[0].OccurredAtMs

	bot := runnerOrcaBotInfo{ID: "b1", Name: "周报助手"}
	ledger := newOrcaNotifyLedgerState()
	add := func(id, chat string, atMs int64) {
		req, _ := buildDoneItemNotifyRequest("lr-1", bot, orcaBotItemRecord{UID: id, Status: "done", Title: id, ClosedAt: atMs}, "", atMs)
		req.EventID, req.ChatID = id, chat
		ledger.Pending[id] = &orcaNotifyPendingItem{Request: req, Held: true}
	}
	minute := time.Minute.Milliseconds()
	add("just before", "home", repliedAt-minute/3)
	add("just after", "home", repliedAt+minute/3)
	add("done after saying on it", "home", repliedAt+minute)
	add("long before", "home", repliedAt-10*minute)
	add("other chat", "c2", repliedAt)
	add("no chat", "", repliedAt)
	ledger.Pending["turn"] = &orcaNotifyPendingItem{Request: buildBotChatTurnNotifyRequest("lr-1", bot, "home", "turn", "t", "s", repliedAt)}
	ledger.Pending["question"] = &orcaNotifyPendingItem{Request: runnerNotifyRequest{Kind: runnerNotifyKindNeedsYou, ChatID: "home", OccurredAtMs: repliedAt}}

	if !x.w.dropMailedNotices(ledger, 1) || x.w.dropMailedNotices(ledger, 1) {
		t.Fatal("covered notices are dropped once")
	}
	for id, dropped := range map[string]bool{"just before": true, "just after": true, "turn": true, "done after saying on it": false, "long before": false, "other chat": false, "no chat": false, "question": false} {
		if _, pending := ledger.Pending[id]; pending == dropped || (ledger.SeenEvents[id] > 0) != dropped {
			t.Errorf("%s: pending=%v seen=%v", id, pending, ledger.SeenEvents[id])
		}
	}
}

func TestCrossPlatformCoverageOrcaMailCapability(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.w.proactiveNotifyEnabled.Store(false)
	x.w.sem = make(chan struct{}, 1)
	defer x.w.wg.Wait()
	caps := runnerChannelCapabilities("orca")
	reported := func() bool {
		t.Helper()
		if err := x.w.sendHeartbeat(t.Context(), 8, caps, nil); err != nil {
			t.Fatal(err)
		}
		return slices.Contains(x.client.hbReqs[len(x.client.hbReqs)-1].Capabilities, runnerCapOrcaMail)
	}
	refreshed := func() bool {
		select {
		case <-x.w.botsRefresh:
			return true
		default:
			return false
		}
	}
	// The first answer says that notifications are on: report again at once.
	if reported() || !refreshed() || !reported() || refreshed() {
		t.Fatal("switching on")
	}
	x.client.proactiveNotifyEnabled = false
	if !reported() || !refreshed() || reported() || refreshed() {
		t.Fatal("switching off")
	}
	if slices.Contains(caps, runnerCapOrcaMail) {
		t.Fatal("the shared list was changed")
	}
}

// repeatedClaimClient hands out one claim as often as it is asked for, as the
// server does for a wake-up that arrives twice.
type repeatedClaimClient struct {
	*stubRunnerBridgeClient
	starts chan struct{}
	finish chan struct{}
}

func (c repeatedClaimClient) Claim(context.Context, runnerClaimRequest) (runnerClaimData, error) {
	return runnerClaimData{HasTask: true, Task: &runnerClaimedTask{TaskID: "t1", AssignmentID: "a1"}}, nil
}

func (c repeatedClaimClient) Start(context.Context, runnerStartRequest) (runnerStartData, error) {
	c.starts <- struct{}{}
	<-c.finish
	return runnerStartData{CancelRequested: true, State: "failed"}, nil
}

func TestCrossPlatformCoverageWokenTwiceRunsOnce(t *testing.T) {
	x := newOrcaMailFixture(t)
	client := repeatedClaimClient{stubRunnerBridgeClient: x.client, starts: make(chan struct{}, 4), finish: make(chan struct{})}
	x.w.client, x.w.sem, x.w.wakeups = client, make(chan struct{}, 2), make(chan runnerWakeup, 4)
	wake := func() {
		t.Helper()
		if err := x.w.handleWakeup(t.Context(), runnerWakeup{AssignmentID: "a1", ExpectedTaskID: "t1"}); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	<-client.starts
	wake()
	if len(x.w.sem) != 1 {
		t.Fatalf("%d tasks are running", len(x.w.sem))
	}
	close(client.finish)
	x.w.wg.Wait()
	wake() // the server hands out a finished task no more, so this one is new
	x.w.wg.Wait()
	if len(client.starts) != 1 {
		t.Fatalf("%d more starts", len(client.starts))
	}
}

func TestCrossPlatformCoverageOrcaMailLoop(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	testseam.Swap(t, &orcaMailPollInterval, time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	x.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) {
		x.w.proactiveNotifyEnabled.Store(false)
		cancel()
		return runnerNotifyData{}, nil
	}
	f := x.script(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(1, "好了"))), orcaOK("bot list", orcaTestRoster))
	x.w.startOrcaMailLoop(ctx, f)
	x.w.wg.Wait()
	if len(x.client.notifies) != 1 {
		t.Fatalf("notifies = %+v", x.client.notifies)
	}
}

// Orca is asked often only while an answer is likely.
func TestCrossPlatformCoverageOrcaMailLooksOftenWhenExpected(t *testing.T) {
	x := newOrcaMailFixture(t)
	x.open()
	if x.w.expectsOrcaMail() {
		t.Fatal("nothing was sent yet")
	}
	x.collect(orcaOK(orcaTestInboxA, orcaTestInbox(orcaTestReply(1, "收到，在查"))), orcaOK("bot list", orcaTestRoster))
	if !x.w.expectsOrcaMail() {
		t.Fatal("a Bot that wrote may write again soon")
	}
	x.now = x.now.Add(orcaMailExpectWindow)
	if x.w.expectsOrcaMail() {
		t.Fatal("the window must end")
	}
}
