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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/event/transport"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/pkg/edition"
)

func runSupervisedRunner(t *testing.T, consumer InternalPersonalEventConsumer) (string, error) {
	t.Helper()
	dir := t.TempDir()
	testseam.Swap(t, &runnerConfigDir, func() string { return dir })
	testseam.Swap(t, &runnerLockRetryDelay, time.Millisecond)
	testseam.Swap(t, &runnerNewForwarder, func(context.Context, runnerBinding) (forwarder, error) {
		return &fakeRunnerStreamOnlyForwarder{}, nil
	})
	testseam.Swap(t, &runnerNewBridgeClient, func() runnerBridgeClient { return &fakeRunnerBridge{} })
	testseam.Swap(t, &internalPersonalEventConsumer, consumer)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	var err error
	stderr := captureDocFragmentStderr(t, func() {
		err = runRunnerWorker(ctx, runnerBinding{BindingID: "b1", Name: "test"})
	})
	return stderr, err
}

func TestRunnerSurvivesBusyLoginLock(t *testing.T) {
	calls := 0
	stderr, err := runSupervisedRunner(t, func(ctx context.Context, _ string, cb InternalPersonalEventCallbacks) error {
		if calls++; calls < 3 {
			return errors.New("load OAuth identity metadata: acquiring file lock: timeout acquiring token lock after 10s (another dws process may be running)")
		}
		cb.OnReady()
		cb.OnTransport(transport.StatusSource{Observed: true, State: "connected"})
		<-ctx.Done()
		return nil
	})
	if err != nil || calls != 3 || !strings.Contains(stderr, "已连接") {
		t.Fatalf("err=%v calls=%d stderr=%q", err, calls, stderr)
	}
}

func TestRunnerStillExitsOnOtherStreamErrors(t *testing.T) {
	calls := 0
	_, err := runSupervisedRunner(t, func(context.Context, string, InternalPersonalEventCallbacks) error {
		calls++
		return errors.New("subscription rejected")
	})
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestRunnerPrintsNotifyStateOnceAndOnChange(t *testing.T) {
	w := &runnerWorker{}
	stderr := captureDocFragmentStderr(t, func() {
		for _, enabled := range []bool{false, true, true, false, false} {
			w.storeProactiveNotifyEnabled(enabled)
		}
	})
	if stderr != "[runner] orca_notify=off\n[runner] orca_notify=on\n[runner] orca_notify=off\n" {
		t.Fatalf("stderr=%q", stderr)
	}
}

func TestLongQuestionStaysOnTheCardInFull(t *testing.T) {
	build := func(question string) *orcaNotifyChoicePayload {
		return buildNeedsYouChoicePayload(runnerOrcaBotInfo{ID: "bot-1", Name: "Bot"}, orcaBotItemRecord{
			UID: "u1", Number: 12, Title: "发布新版本", Status: "needs_you",
			Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{
				Question: question,
				Replies:  []orcaBotItemReplyRec{{Label: strings.Repeat("选", 100)}, {Label: "暂缓"}},
			}}},
		})
	}
	long := strings.Repeat("问", 81)
	if c := build(long); c == nil || c.Title+c.Text != strings.Repeat("问", 60)+"……"+strings.Repeat("问", 21) || !strings.HasPrefix(c.Context, "事项 #12 · 发布新版本") {
		t.Fatalf("long question: %+v", c)
	}
	first, second := "方案甲已经在预发跑通三条主要路径，"+long, "方案乙还差正式环境的唤醒时延没有验证，"+long
	a, b := build(first), build(second)
	if a == nil || b == nil || a.Title != "方案甲已经在预发跑通三条主要路径，…" || a.Title == b.Title {
		t.Fatalf("the bot only sees the title of the answered question: %+v %+v", a, b)
	}
	longer := strings.Repeat("问", 300)
	if c := build(longer); c == nil || utf8.RuneCountInString(c.Title) > orcaChoiceTitleMaxRunes || !strings.Contains(c.Text, "查看更多") || !strings.HasPrefix(c.Context, longer) {
		t.Fatalf("question beyond the body limit: %+v", c)
	}
	if c := build(strings.Repeat("问", 630)); c == nil || len(c.Context) > orcaChoiceContextMaxBytes || !strings.HasSuffix(c.Context, "…\n\n后面的在 Orca 里看。") {
		t.Fatalf("a cut body must say so: %+v", c)
	}
	if c := build("发布吗？"); c == nil || c.Title != "发布吗？" || c.Text != "事项 #12 · 发布新版本" {
		t.Fatalf("short question changed: %+v", c)
	}
}

func TestChatTurnNotifyOptOutKeepsDecisions(t *testing.T) {
	for _, off := range []bool{false, true} {
		if off {
			t.Setenv("DWS_ORCA_CHAT_TURN_NOTIFY", "0")
		}
		steps := []orcaStep{
			orcaOK("bot list", `{"bots":[{"id":"bot-1","name":"B1"}]}`),
			orcaOK("bot item list --bot bot-1 --status needs-you --limit 50", `{"items":[{"uid":"u1","number":1,"title":"T","status":"needs_you","lastEventId":"e1"}]}`),
			orcaOK("bot item list --bot bot-1 --status done --limit 20", `{"items":[]}`),
			orcaOK("automations list", `{"automations":[]}`),
			orcaOK("worktree ps", `{"worktrees":[{"botHome":true,"bot":"B1","agents":[{"orcaSessionId":"c-ok","state":"done","prompt":"看看架构","stateStartedAt":109}]}]}`),
		}
		if !off {
			steps = append(steps, orcaOK("agent read orca_session_id:c-ok --limit 100", `{"state":"done","entries":[{"kind":"message","role":"user","text":"看看架构"},{"kind":"message","role":"assistant","text":"看完了"}]}`))
		}
		f := scriptedOrca(t, steps...)
		w := &runnerWorker{binding: runnerBinding{BindingID: "b1", Channel: "orca", Profile: "p1"}}
		ledger := &orcaNotifyLedgerState{
			Version: orcaNotifyLedgerVersion, BaselineDone: true, DoneItemsBaselineDone: true, ChatTurnsBaselineDone: true,
			SeenEvents: map[string]int64{}, Pending: map[string]*orcaNotifyPendingItem{},
		}
		events, _, _ := w.collectProactiveEvents(t.Context(), f, ledger, 1_700_000_500_000)
		var needsYou, chatTurns int
		for _, ev := range events {
			if ev.Kind == runnerNotifyKindNeedsYou {
				needsYou++
			} else if isChatTurnNotifyRequest(ev) {
				chatTurns++
			}
		}
		want := 1
		if off {
			want = 0
		}
		if needsYou != 1 || chatTurns != want {
			t.Fatalf("off=%v needsYou=%d chatTurns=%d events=%+v", off, needsYou, chatTurns, events)
		}
	}
}

type busyLockCaller struct {
	runnerFakeMCPCaller
	busy, calls int
}

func (c *busyLockCaller) CallTool(ctx context.Context, server, tool string, args map[string]any) (*edition.ToolResult, error) {
	if c.calls++; c.calls <= c.busy {
		return nil, errors.New("acquiring file lock: timeout acquiring token lock after 10s (another dws process may be running)")
	}
	return c.runnerFakeMCPCaller.CallTool(ctx, server, tool, args)
}

func TestRunnerCallRepeatsOnlyWhileLoginLockIsBusy(t *testing.T) {
	for _, tc := range []struct {
		busy, wantCalls int
		wantErr         bool
	}{{0, 1, false}, {2, 3, false}, {9, 3, true}} {
		caller := &busyLockCaller{busy: tc.busy, runnerFakeMCPCaller: runnerFakeMCPCaller{responses: map[string][]string{
			runnerToolRegister: {`{"success":true,"data":{"bindingId":"b1"}}`},
		}}}
		InitDepsForTest(t, caller)
		_, err := newRunnerBridgeClient().Register(t.Context(), runnerRegisterRequest{BindingID: "b1"})
		if caller.calls != tc.wantCalls || (err != nil) != tc.wantErr {
			t.Fatalf("busy=%d calls=%d err=%v", tc.busy, caller.calls, err)
		}
	}
}

func TestDecisionOutlivesALongOutage(t *testing.T) {
	retry := func(kind string, err error, times int) (*orcaNotifyPendingItem, bool) {
		w := &runnerWorker{}
		item := &orcaNotifyPendingItem{Request: runnerNotifyRequest{EventID: "e", Kind: kind}}
		ledger := &orcaNotifyLedgerState{SeenEvents: map[string]int64{}, Pending: map[string]*orcaNotifyPendingItem{"e": item}}
		captureDocFragmentStderr(t, func() {
			for i := 0; i < times && ledger.Pending["e"] != nil; i++ {
				w.scheduleNotifyRetry(ledger, "e", item, 1, "NOTIFY_RPC_FAILED", err)
			}
		})
		return item, ledger.Pending["e"] != nil
	}
	offline, refused := errors.New("network is unreachable"), &runnerRPCError{Code: runnerErrServiceDisabled}
	for _, kind := range []string{runnerNotifyKindNeedsYou, runnerNotifyKindAutomationCompleted} {
		if item, kept := retry(kind, offline, 500); !kept || item.NextAttemptMs != 1+orcaNotifyRetryMax.Milliseconds() {
			t.Fatalf("%s must wait for the network: kept=%t next=%d", kind, kept, item.NextAttemptMs)
		}
	}
	if _, kept := retry(runnerNotifyKindNeedsYou, refused, 500); !kept {
		t.Fatal("a question the bot still waits on must not be dropped")
	}
	if _, kept := retry(runnerNotifyKindAutomationCompleted, refused, 500); kept {
		t.Fatal("a result the server keeps refusing must not retry for ever")
	}
}
