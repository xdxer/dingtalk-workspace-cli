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
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

const (
	askedItem = `{"uid":"u1","number":7,"title":"旧账号","status":"needs_you","lastEventId":"e9","chat":{"id":"c1"},
		"question":{"eventId":"e5","text":"移走吗？","decisions":[{"question":"移走吗？","replies":[{"label":"移走，留备份"},{"label":"先不动"}]}]}}`
	answeredShow = `{"item":{"uid":"u1","status":"in_progress","lastEventId":"e11"},"events":[
		{"kind":"commented","actor":{"kind":"owner"},"data":{"text":"先不动","answers":"e2"}},
		{"kind":"commented","actor":{"kind":"owner"},"data":{"text":"移走，留备份\n","answers":"e5"}},
		{"kind":"commented","actor":{"kind":"bot"},"data":{"text":"好"}}]}`
)

func TestCrossPlatformCoverageCardSettledInOrca(t *testing.T) {
	dir := t.TempDir()
	now := time.UnixMilli(1_700_000_000_000)
	testseam.Swap(t, &runnerNow, func() time.Time { return now })
	testseam.Swap(t, &runnerConfigDir, func() string { return dir })
	client := &stubRunnerBridgeClient{orcaBotsEnabled: true, proactiveNotifyEnabled: true}
	w := &runnerWorker{
		binding: runnerBinding{BindingID: "b1", Channel: "orca"}, client: client,
		fwd: &orcaForwarder{bin: "orca", localRunner: true, sessions: newOpencodeSessions(filepath.Join(dir, "sessions.json"))},
	}
	w.setServerBotsEnabled(true)
	w.setServerProactiveNotifyEnabled(true)
	path := filepath.Join(dir, "state.json")
	ledger := newOrcaNotifyLedgerState()
	ledger.BaselineDone, ledger.DoneItemsBaselineDone, ledger.ChatTurnsBaselineDone = true, true, true

	// scan is one round in which Orca lists needsYou, and shows the item if asked to.
	scan := func(needsYou string, show ...orcaStep) {
		t.Helper()
		now = now.Add(2 * time.Minute)
		steps := []orcaStep{
			orcaOK("bot list", `{"bots":[{"id":"bot-1","name":"66"}]}`),
			orcaOK("bot item list --bot bot-1 --status needs-you --limit 50", `{"items":[`+needsYou+`]}`),
			orcaOK("bot item list --bot bot-1 --status done --limit 20", `{"items":[]}`),
			orcaOK("automations list", `{"automations":[]}`),
			orcaOK("worktree ps", `{"worktrees":[]}`),
		}
		w.runOrcaProactiveNotifyCycle(t.Context(), scriptedOrca(t, append(steps, show...)...), ledger, path)
	}
	sent := func(want int) {
		t.Helper()
		if len(client.notifies) != want {
			t.Fatalf("sent %d notices, want %d: %+v", len(client.notifies), want, client.notifies)
		}
	}

	scan(askedItem)
	sent(1)
	if ledger.OpenCards["item:u1:e5"] == nil {
		t.Fatalf("open cards = %+v", ledger.OpenCards)
	}
	scan(askedItem) // still listed: Orca is not asked again
	scan("", orcaFailure("bot item show u1", "runtime_error"))
	scan("", orcaOK("bot item show u1", `{"item":`+strings.Replace(askedItem, `"uid"`, `"snoozedUntil":9900000000000,"uid"`, 1)+`}`))
	sent(1)

	ledger = loadOrcaNotifyLedger(path) // a restart does not lose the card
	scan("", orcaOK("bot item show u1", answeredShow))
	sent(2)
	got := client.notifies[1]
	if got.EventID != "item:u1:e5" || got.Kind != "needs_you_settled" || got.BotID != "bot-1" || got.BindingID != "b1" || got.ChatID != "" || got.Summary == "" ||
		!strings.Contains(got.MetaJSON, `"answer":"移走，留备份"`) {
		t.Fatalf("settled = %+v", got)
	}
	scan("")
	sent(2)
	if len(ledger.OpenCards) != 0 || len(ledger.Pending) != 0 {
		t.Fatalf("left behind: %+v %+v", ledger.OpenCards, ledger.Pending)
	}
}

func TestCrossPlatformCoverageCardSettledWithoutAnswer(t *testing.T) {
	nowMs := int64(1_700_000_000_000)
	w := &runnerWorker{binding: runnerBinding{BindingID: "b1"}}
	ledger := newOrcaNotifyLedgerState()
	ledger.OpenCards["item:u1:e5"] = &orcaOpenCard{BotID: "bot-1", SentMs: nowMs}
	ledger.OpenCards["item:u2:e6"] = &orcaOpenCard{BotID: "bot-1", SentMs: nowMs - orcaNotifyMaxEventAge.Milliseconds() - 1}

	// The Bot asks something else now, so the card in the chat is out of date.
	next := strings.Replace(askedItem, `"eventId":"e5"`, `"eventId":"e8"`, 1)
	if !w.queueSettledCards(t.Context(), scriptedOrca(t, orcaOK("bot item show u1", `{"item":`+next+`}`)), ledger, nil, nowMs) {
		t.Fatal("the ledger must be saved")
	}
	item := ledger.Pending["item:u1:e5:settled"]
	if len(ledger.Pending) != 1 || item == nil || !strings.Contains(item.Request.MetaJSON, `"answer":""`) || len(ledger.OpenCards) != 0 {
		t.Fatalf("pending = %+v, open = %+v", ledger.Pending, ledger.OpenCards)
	}
	if sentAsChoiceCard(runnerNotifyRequest{Kind: runnerNotifyKindNeedsYou, ChatID: "c1", MetaJSON: `{}`}) {
		t.Fatal("a text message has nothing to settle")
	}
}
