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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

const (
	orcaTestBots = `{"bots":[{"id":"b1","name":"B1"}]}`
	orcaTestHome = `{"chats":[{"id":"home","home":true},{"id":"c1","title":"your owner's agent: 小钉"}]}`
)

func orcaSaidUser(text string) string {
	return fmt.Sprintf(`{"kind":"message","role":"user","text":%q}`, text)
}

func orcaSaidBot(text string) string {
	return fmt.Sprintf(`{"kind":"message","role":"assistant","text":%q}`, text)
}

func orcaSendStep(chat, request string) orcaStep {
	return orcaOK("agent send --id orca_session_id:"+chat, fmt.Sprintf(`{"status":"accepted","receipt":{"requestId":%q,"orcaSessionId":%q}}`, request, chat))
}

func orcaWaitStep(request, result string) orcaStep { return orcaOK("agent wait "+request, result) }

func orcaReadStep(chat, state string, entries ...string) orcaStep {
	return orcaOK("agent read orca_session_id:"+chat, fmt.Sprintf(`{"orcaSessionId":%q,"state":%q,"entries":[%s]}`, chat, state, strings.Join(entries, ",")))
}

const (
	orcaTurnDone   = `{"status":"done","turn":"own","outcome":"success"}`
	orcaTurnShared = `{"status":"done","turn":"shared","outcome":"success"}`
)

// The owner's words go into the Bot's own chat; no tab is opened for them.
func TestCrossPlatformCoverageAskBotSpeaksInItsChat(t *testing.T) {
	ctx := t.Context()
	f := scriptedOrca(t, orcaOK("bot list", orcaTestBots), orcaOK("bot chats --bot b1", orcaTestHome), orcaReadStep("c1", ""), orcaSendStep("c1", "r1"))
	ask, err := f.askBot(ctx, "b1", "", "", "第一行\n第二行")
	if err != nil || ask.RequestID != "r1" || ask.Chat != "c1" || ask.BotName != "B1" || ask.Title != "第一行" || !strings.HasPrefix(ask.Text, "第一行") {
		t.Fatalf("ask = %+v, %v", ask, err)
	}

	// The chat the owner quoted, which may be gone.
	f = scriptedOrca(t, orcaOK("bot list", orcaTestBots), orcaSendStep("c2", "r2"))
	if ask, err = f.askBot(ctx, "b1", "标题", "c2", "hi"); err != nil || ask.RequestID != "r2" || ask.Title != "标题" {
		t.Fatalf("ask = %+v, %v", ask, err)
	}
	f = scriptedOrca(t, orcaOK("bot list", orcaTestBots), orcaFailure("agent send --id orca_session_id:c2", "agent_unknown"))
	_, err = f.askBot(ctx, "b1", "", "c2", "hi")
	requireOrcaError(t, err, orcaCodeBotChatClosed, false)

	f = scriptedOrca(t, orcaFailure("bot list", "runtime_unavailable"))
	if _, err = f.askBot(ctx, "b1", "", "", "hi"); err == nil {
		t.Fatal("Orca is not running")
	}
	f = scriptedOrca(t, orcaOK("bot list", orcaTestBots), orcaOK("bot chats --bot b1", `{"chats":[]}`), orcaFailure("worktree ps", "runtime_error"), orcaOK("bot chats --bot b1", `{"chats":[]}`))
	if _, err = f.askBot(ctx, "b1", "", "", "hi"); err == nil {
		t.Fatal("the Bot has no Home")
	}
}

func TestCrossPlatformCoverageAnswerTo(t *testing.T) {
	user := func(text string) orcaEntry { return orcaEntry{Kind: "message", Role: "user", Text: text} }
	bot := func(text string) orcaEntry { return orcaEntry{Kind: "message", Role: "assistant", Text: text} }
	tool := orcaEntry{Kind: "tool"}
	for name, tc := range map[string]struct {
		state   string
		entries []orcaEntry
		later   int
		shared  bool
		want    string
		over    bool
	}{
		"text after the last tool":       {"done", []orcaEntry{user("q"), bot("先看看"), tool, bot("结论"), bot("细节")}, 0, false, "结论\n\n细节", true},
		"nothing after the last tool":    {"done", []orcaEntry{user("q"), bot("都好了"), tool}, 0, false, "都好了", true},
		"NO_REPLY is not an answer":      {"done", []orcaEntry{user("q"), bot("NO_REPLY")}, 0, false, "", true},
		"still at work":                  {"working", []orcaEntry{user("q"), bot("先看看")}, 0, false, "先看看", false},
		"a later turn is not the answer": {"working", []orcaEntry{user("q"), bot("a"), user("x"), bot("b")}, 0, false, "a", true},
		"joined the turn of the next":    {"done", []orcaEntry{user("q"), user("x"), bot("一起答")}, 0, true, "一起答", true},
		"spoken to during the work":      {"done", []orcaEntry{user("q"), bot("先看看"), tool, user("x"), bot("都好了")}, 0, true, "都好了", true},
		"still at work after that":       {"working", []orcaEntry{user("q"), bot("先看看"), tool, user("x"), bot("再看看"), tool}, 0, true, "再看看", false},
		"answered before the next":       {"done", []orcaEntry{user("q"), tool, bot("a"), user("x"), bot("b")}, 0, true, "a", true},
		"alone, and silent":              {"done", []orcaEntry{user("q"), user("x"), bot("b")}, 0, false, "", true},
		"the same words said twice":      {"done", []orcaEntry{user("q"), bot("一"), user("q"), bot("二")}, 1, false, "一", true},
		"pushed out of the history":      {"done", []orcaEntry{tool, bot("做完了")}, 0, false, "做完了", true},
	} {
		h := orcaHistory{State: tc.state, Entries: tc.entries}
		if got, over := h.answerTo("q", tc.later, tc.shared); got != tc.want || over != tc.over {
			t.Errorf("%s: %q, %v", name, got, over)
		}
	}
}

func TestCrossPlatformCoverageCheckAsk(t *testing.T) {
	ask := orcaAsk{RequestID: "r1", Chat: "c1", Text: "q"}
	answered := orcaReadStep("c1", "done", orcaSaidUser("q"), orcaSaidBot("a"))
	for name, tc := range map[string]struct {
		steps  []orcaStep
		want   orcaAskState
		failed string
		err    bool
	}{
		"answered":        {steps: []orcaStep{orcaWaitStep("r1", orcaTurnDone), answered}, want: orcaAskState{Done: true, Text: "a"}},
		"unproven":        {steps: []orcaStep{orcaWaitStep("r1", `{"status":"unproven"}`), answered}, want: orcaAskState{Done: true, Text: "a"}},
		"queued":          {steps: []orcaStep{orcaWaitStep("r1", `{"status":"timed_out","stage":"queued"}`)}, want: orcaAskState{Queued: true}},
		"asks the owner":  {steps: []orcaStep{orcaWaitStep("r1", `{"status":"timed_out","blockedOn":"permission"}`)}, want: orcaAskState{BlockedOn: "permission"}},
		"refused":         {steps: []orcaStep{orcaWaitStep("r1", `{"status":"refused"}`)}, want: orcaAskState{Done: true}, failed: orcaCodeTurnRefused},
		"replaced":        {steps: []orcaStep{orcaWaitStep("r1", `{"status":"fenced"}`)}, want: orcaAskState{Done: true}, failed: orcaCodeTurnFenced},
		"broken off":      {steps: []orcaStep{orcaWaitStep("r1", `{"status":"done","turn":"own","outcome":"error"}`), answered}, want: orcaAskState{Done: true, Text: "a"}, failed: orcaCodeBotTurnFailed},
		"Orca is closed":  {steps: []orcaStep{orcaFailure("agent wait r1", "runtime_unavailable")}, err: true},
		"history is gone": {steps: []orcaStep{orcaWaitStep("r1", orcaTurnDone), orcaFailure("agent read", "runtime_error")}, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := scriptedOrca(t, tc.steps...).checkAsk(t.Context(), ask, time.Second, 0)
			code := ""
			if got.Failure != nil {
				code, got.Failure = got.Failure.Code, nil
			}
			if (err != nil) != tc.err || got != tc.want || code != tc.failed {
				t.Fatalf("state = %+v, code = %q, err = %v", got, code, err)
			}
		})
	}
}

// ask sends words for the owner the way the server's task does.
func (r *orcaNotifyRig) ask(text, request string) {
	r.t.Helper()
	f := scriptedOrca(r.t, orcaOK("bot list", orcaTestBots), orcaOK("bot chats --bot b1", orcaTestHome), orcaReadStep("c1", ""), orcaSendStep("c1", request))
	got, session, err := r.w.forwardBotTurnWith(r.t.Context(), f, text)
	if err != nil || got != orcaAskDelivered || session != "orca-bot:b1:c1" {
		r.t.Fatalf("delivered = %q, %q, %v", got, session, err)
	}
}

func (w *runnerWorker) forwardBotTurnWith(ctx context.Context, f *orcaForwarder, text string) (string, string, error) {
	return w.deliverToBot(ctx, f, "t1", "k", "", &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1", Mail: true}, text)
}

func (r *orcaNotifyRig) look(loop *orcaAnswerLoop, steps ...orcaStep) []runnerNotifyRequest {
	r.t.Helper()
	r.now = r.now.Add(time.Minute)
	r.client.notifies = nil
	r.w.forwardBotAnswers(r.t.Context(), scriptedOrca(r.t, steps...), loop)
	return r.client.notifies
}

func newOrcaAnswerLoop() *orcaAnswerLoop {
	return &orcaAnswerLoop{next: map[string]time.Time{}, empty: map[string]int{}, said: map[string]int64{}}
}

func TestCrossPlatformCoverageAnswerReachesTheOwnerOnce(t *testing.T) {
	r := newOrcaNotifyRig(t)
	loop := newOrcaAnswerLoop()
	r.look(loop) // nothing is asked, so Orca is not called

	r.ask("查一下", "r1")
	sentAs := r.w.recentAsks()[0].Text
	if n := r.look(loop, orcaWaitStep("r1", `{"status":"timed_out"}`), orcaFailure("agent read", "runtime_error")); len(n) != 0 {
		t.Fatalf("too early: %+v", n)
	}
	waiting := orcaWaitStep("r1", `{"status":"timed_out","blockedOn":"question"}`)
	dialog := orcaReadStep("c1", "waiting", orcaSaidUser(sentAs), `{"kind":"question","text":"发给谁？"}`)
	if n := r.look(loop, waiting, dialog); len(n) != 1 || n[0].EventID != "ask:r1:waiting" || !strings.HasPrefix(n[0].Summary, "**发给谁？**") {
		t.Fatalf("waiting = %+v", n)
	}
	if n := r.look(loop, waiting); len(n) != 0 {
		t.Fatalf("told twice: %+v", n)
	}
	r.look(loop, orcaFailure("agent wait r1", "runtime_unavailable"))

	// A restart, and a network that is down at first.
	r.w.asks = orcaAsks{}
	loop = newOrcaAnswerLoop()
	answer := []orcaStep{orcaWaitStep("r1", orcaTurnDone), orcaReadStep("c1", "done", orcaSaidUser(sentAs), orcaSaidBot("查完了"))}
	r.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) {
		return runnerNotifyData{}, errors.New("connection reset")
	}
	r.look(loop, answer...)
	r.client.notifyFn = nil
	n := r.look(loop, answer...)
	if len(n) != 1 || n[0].EventID != "ask:r1" || n[0].Summary != "查完了" || n[0].Title != "查一下" || n[0].ChatID != "c1" || !strings.Contains(n[0].MetaJSON, `"source":"orca_bot_mail"`) {
		t.Fatalf("answer = %+v", n)
	}
	if n := r.look(loop); len(n) != 0 {
		t.Fatalf("answered twice: %+v", n)
	}
}

func TestCrossPlatformCoverageAnswersOfABusyBot(t *testing.T) {
	r := newOrcaNotifyRig(t)
	loop := newOrcaAnswerLoop()

	// Two messages that joined one turn have one answer.
	r.ask("甲", "r1")
	r.now = r.now.Add(time.Second)
	r.ask("甲", "r2")
	chat := orcaReadStep("c1", "done", orcaSaidUser(askMatchText("甲\n\n"+orcaAskNote)), orcaSaidUser(askMatchText("甲\n\n"+orcaAskNote)), orcaSaidBot("一起答"))
	n := r.look(loop, orcaWaitStep("r1", orcaTurnShared), chat, orcaWaitStep("r2", orcaTurnDone), chat)
	if len(n) != 1 || n[0].Summary != "一起答" || slices.ContainsFunc(r.w.recentAsks(), func(a orcaAsk) bool { return a.DoneMs == 0 }) {
		t.Fatalf("answers = %+v, asks = %+v", n, r.w.recentAsks())
	}

	// Orca can answer some of them in one turn and the rest in another, in any order.
	loop = newOrcaAnswerLoop()
	r.now = r.now.Add(time.Minute)
	var steps []orcaStep
	for i, answer := range []string{"第一批", "第二批", "第一批"} {
		text := fmt.Sprintf("连发%d", i)
		r.ask(text, "b"+text)
		steps = append(steps, orcaWaitStep("b"+text, orcaTurnShared), orcaReadStep("c1", "done", orcaSaidUser(askMatchText(text+"\n\n"+orcaAskNote)), orcaSaidBot(answer)))
	}
	r.now = r.now.Add(time.Second)
	if n := r.look(loop, steps...); len(n) != 2 || n[0].Summary != "第一批" || n[1].Summary != "第二批" {
		t.Fatalf("answers = %+v", n)
	}

	// The history can lag behind the turn; a Bot can also stay silent.
	r.ask("乙", "r3")
	silent := []orcaStep{orcaWaitStep("r3", orcaTurnDone), orcaReadStep("c1", "done")}
	for range orcaAskReadTries {
		if n := r.look(loop, silent...); len(n) != 0 {
			t.Fatalf("too early: %+v", n)
		}
	}
	if n := r.look(loop, silent...); len(n) != 1 || n[0].Summary != "它看过了，没有留话。" {
		t.Fatalf("silent = %+v", n)
	}

	r.ask("丙", "r4")
	if n := r.look(loop, orcaWaitStep("r4", `{"status":"refused"}`)); len(n) != 1 || !strings.Contains(n[0].Summary, "没有正常结束") {
		t.Fatalf("failed = %+v", n)
	}

	// Refused for good, turned off, and too old a server.
	for i, err := range []error{
		&runnerRPCError{Code: runnerErrInvalidArgument, Message: "bad"},
		&runnerRPCError{Code: runnerErrProactiveNotifyDisabled, Message: "off"},
		errors.New("tool not found: local_runner_notify"),
	} {
		id := fmt.Sprintf("x%d", i)
		r.w.asks = orcaAsks{loaded: true}
		r.ask("丁", id)
		r.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) { return runnerNotifyData{}, err }
		r.look(loop, orcaWaitStep(id, `{"status":"refused"}`))
		r.w.setServerProactiveNotifyEnabled(true)
	}
	if r.look(loop); r.w.notifiesOwner() {
		t.Fatal("an older server has no such tool")
	}
}

func TestCrossPlatformCoverageDeliverToBotRefusals(t *testing.T) {
	r := newOrcaNotifyRig(t)
	route := &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1", Mail: true}
	if _, _, err := r.w.deliverToBot(t.Context(), &orcaForwarder{}, "t1", "k", "orca-bot:other:c1", route, "hi"); err == nil {
		t.Fatal("a session of another Bot")
	}
	late, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	testseam.Swap(t, &orcaAskDeliverTimeout, time.Nanosecond)
	_, _, err := r.w.deliverToBot(late, &orcaForwarder{bin: "gone"}, "t1", "k", "", route, "hi")
	requireOrcaError(t, err, orcaCodeUnavailable, false)
	testseam.Swap(t, &orcaAskDeliverTimeout, time.Minute)

	// The words are out even when the session cannot be saved, and the list
	// keeps neither old asks nor too many.
	r.w.changeAsks(func([]orcaAsk) []orcaAsk {
		list := make([]orcaAsk, orcaAskMax+1)
		for i := range list {
			list[i] = orcaAsk{RequestID: fmt.Sprint(i), SentMs: r.now.UnixMilli(), DoneMs: 1}
		}
		list[1].SentMs = 1
		return list
	})
	testseam.Swap(t, &connectSessionRename, func(string, string) error { return errors.New("disk full") })
	f := scriptedOrca(t, orcaOK("bot list", orcaTestBots), orcaOK("bot chats --bot b1", orcaTestHome), orcaReadStep("c1", ""), orcaSendStep("c1", "r1"))
	if got, session, err := r.w.forwardBotTurnWith(t.Context(), f, "hi"); err != nil || got != orcaAskDelivered || session != "" {
		t.Fatalf("delivered = %q, %q, %v", got, session, err)
	}
	if asks := r.w.recentAsks(); len(asks) != orcaAskMax || asks[len(asks)-1].RequestID != "r1" {
		t.Fatalf("asks = %d", len(asks))
	}
}

// Servers without orca-mail wait for the answer in the task itself.
func TestCrossPlatformCoverageAskBotAndWait(t *testing.T) {
	testseam.Swap(t, &orcaAskTick, 3*time.Millisecond)
	start := func(request string) []orcaStep {
		return []orcaStep{orcaOK("bot list", orcaTestBots), orcaOK("bot chats --bot b1", orcaTestHome), orcaReadStep("c1", ""), orcaSendStep("c1", request)}
	}
	run := func(t *testing.T, timeout time.Duration, steps ...orcaStep) (r *orcaNotifyRig, text string, phases []string, err error) {
		t.Helper()
		r = newOrcaNotifyRig(t)
		f := scriptedOrca(t, append(start("r1"), steps...)...)
		f.timeout = timeout
		text, _, err = r.w.askBotAndWait(t.Context(), f, "t1", "b1", "", "", "hi", func(p agentProgress) { phases = append(phases, p.Status) })
		return r, text, phases, err
	}
	silent := []orcaStep{orcaWaitStep("r1", orcaTurnDone), orcaReadStep("c1", "done")}
	down := orcaFailure("agent wait r1", "runtime_unavailable")

	t.Run("answered", func(t *testing.T) {
		r, text, phases, err := run(t, 0,
			orcaWaitStep("r1", `{"status":"timed_out","stage":"queued"}`), down, orcaWaitStep("r1", `{"status":"timed_out"}`), orcaReadStep("c1", "working"),
			orcaWaitStep("r1", `{"status":"timed_out","blockedOn":"permission"}`), orcaWaitStep("r1", `{"status":"timed_out","blockedOn":"question"}`), orcaReadStep("c1", "waiting"),
			orcaWaitStep("r1", orcaTurnDone), orcaReadStep("c1", "done", orcaSaidBot("好了")))
		if err != nil || text != "好了" || !slices.Equal(phases, []string{"queued", "running", "waiting_permission", "waiting_input"}) {
			t.Fatalf("%q, %v, %v", text, phases, err)
		}
		if n := r.look(newOrcaAnswerLoop()); len(n) != 0 {
			t.Fatalf("the task already answered: %+v", n)
		}
	})
	t.Run("no words", func(t *testing.T) {
		_, _, _, err := run(t, 0, slices.Repeat(silent, orcaAskReadTries+1)...)
		requireOrcaError(t, err, orcaCodeReplyUnreadable, true)
	})
	t.Run("failed", func(t *testing.T) {
		_, _, _, err := run(t, 0, orcaWaitStep("r1", `{"status":"refused"}`))
		requireOrcaError(t, err, orcaCodeTurnRefused, true)
	})
	t.Run("Orca was closed", func(t *testing.T) {
		_, _, _, err := run(t, 0, slices.Repeat([]orcaStep{down}, orcaAskReadTries+1)...)
		requireOrcaError(t, err, orcaCodeResultUnknown, true)
	})
	t.Run("long work is answered later", func(t *testing.T) {
		r, text, _, err := run(t, 10*time.Second, orcaWaitStep("r1", `{"status":"timed_out"}`), orcaReadStep("c1", "working"))
		if err != nil || !strings.Contains(text, "有结果会直接发给你") {
			t.Fatalf("%q, %v", text, err)
		}
		if n := r.look(newOrcaAnswerLoop(), orcaWaitStep("r1", orcaTurnDone), orcaReadStep("c1", "done", orcaSaidBot("好了"))); len(n) != 1 {
			t.Fatalf("answers = %+v", n)
		}
	})
	t.Run("not delivered", func(t *testing.T) {
		r := newOrcaNotifyRig(t)
		if _, _, err := r.w.askBotAndWait(t.Context(), scriptedOrca(t, orcaFailure("bot list", "runtime_unavailable")), "t1", "b1", "", "", "hi", nil); err == nil {
			t.Fatal("Orca is not running")
		}
	})
	t.Run("stopped", func(t *testing.T) {
		for _, ended := range []error{context.Canceled, context.DeadlineExceeded} {
			r := newOrcaNotifyRig(t)
			r.w.setServerProactiveNotifyEnabled(false)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
			if ended == context.Canceled {
				time.AfterFunc(30*time.Millisecond, cancel)
			}
			testseam.Swap(t, &orcaAskTick, time.Hour)
			_, err := r.w.waitForBot(ctx, scriptedOrca(t, orcaWaitStep("r1", `{"status":"timed_out"}`)), orcaAsk{RequestID: "r1"}, nil)
			cancel()
			if err == nil {
				t.Fatal("stopped")
			}
		}
		for blocked, code := range map[string]string{"permission": orcaCodePermissionPending, "question": orcaCodeResultUnknown} {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			requireOrcaError(t, orcaAskStopped(ctx, orcaAskState{BlockedOn: blocked}), code, true)
			cancel()
		}
	})
}

func TestCrossPlatformCoverageAnswerLoop(t *testing.T) {
	r := newOrcaNotifyRig(t)
	r.ask("查一下", "r1")
	testseam.Swap(t, &orcaAskTick, time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	r.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) {
		cancel()
		return runnerNotifyData{}, nil
	}
	r.w.startOrcaAnswerLoop(ctx, scriptedOrca(t, orcaWaitStep("r1", `{"status":"refused"}`)))
	r.w.wg.Wait()
	if len(r.client.notifies) != 1 {
		t.Fatalf("notices = %+v", r.client.notifies)
	}
}

// A question that went out as a card is not announced a second time.
func TestCrossPlatformCoverageAnswerLeavesTheQuestionToItsCard(t *testing.T) {
	item := func(status string, updated ...int64) string {
		at := append(updated, runnerNow().Add(time.Hour).UnixMilli())[0]
		return fmt.Sprintf(`{"item":{"uid":"u7","number":7,"title":"选颜色","status":%q,"lastEventId":"e1","updatedAt":%d},"events":[]}`, status, at)
	}
	said := "已发起「[选颜色](item:7)」，请选择。"
	for _, tc := range []struct {
		name, text string
		steps      []orcaStep
		want       []string
	}{
		{"only the question", said, []orcaStep{orcaOK("bot item show 7", item("needs_you"))}, nil},
		{"and something else", "周报写好了。\n\n" + said, []orcaStep{orcaOK("bot item show 7", item("needs_you"))}, []string{"周报写好了。"}},
		{"asked long ago", said, []orcaStep{orcaOK("bot item show 7", item("needs_you", 1))}, []string{"已发起「选颜色」，请选择。"}},
		{"not waiting", said, []orcaStep{orcaOK("bot item show 7", item("in_progress"))}, []string{"已发起「选颜色」，请选择。"}},
		{"unknown", said, []orcaStep{orcaFailure("bot item show 7", "runtime_error")}, []string{"已发起「选颜色」，请选择。"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOrcaNotifyRig(t)
			r.ask("问我", "r1")
			steps := append([]orcaStep{orcaWaitStep("r1", orcaTurnDone), orcaReadStep("c1", "done", orcaSaidUser(r.w.recentAsks()[0].Text), orcaSaidBot(tc.text))}, tc.steps...)
			var got []string
			for _, n := range r.look(newOrcaAnswerLoop(), steps...) {
				got = append(got, n.Summary)
			}
			if !slices.Equal(got, tc.want) || r.w.recentAsks()[0].DoneMs == 0 {
				t.Fatalf("told %q, asks %+v", got, r.w.recentAsks())
			}
		})
	}
}
