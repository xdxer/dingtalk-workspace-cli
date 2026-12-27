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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

func TestCrossPlatformCoverageBuildNeedsYouNotifyRequest(t *testing.T) {
	bot := runnerOrcaBotInfo{ID: "bot-1", Name: "Codex Bot"}
	nowMs := int64(1_700_000_000_000)

	// Invalid status or empty UID ignored.
	if _, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{Status: "needs_you"}, nowMs); ok {
		t.Fatal("empty uid should be ignored")
	}
	if _, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{UID: "u1", Status: "done"}, nowMs); ok {
		t.Fatal("non-needs-you status should be ignored")
	}

	// Snoozed into the future is skipped.
	future := nowMs + 60_000
	if _, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{UID: "u1", Status: "needs_you", SnoozeMs: &future}, nowMs); ok {
		t.Fatal("future snoozed item should be skipped")
	}

	// Past snooze + question event + chat: prefix normalization.
	past := nowMs - 1_000
	req, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{
		UID:      "itm_1",
		Number:   7,
		Title:    "Confirm deployment",
		Status:   "needs-you",
		SnoozeMs: &past,
		Updated:  nowMs - 500,
		Chat: &struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
			Gone  bool   `json:"gone"`
		}{ID: "chat:chat-abc", Kind: "chat", Title: "Deploy"},
		Question: &orcaBotItemQuestionRec{EventID: "ev_q1", Text: "Line 1\r\nLine 2"},
	}, nowMs)
	if !ok {
		t.Fatal("expected valid needs-you request")
	}
	if req.EventID != "item:itm_1:ev_q1" || req.ChatID != "chat-abc" || req.Title != "#7 Confirm deployment" || req.Summary != "Line 1\nLine 2" || req.OccurredAtMs != nowMs-500 {
		t.Fatalf("unexpected request: %+v", req)
	}

	// Fallback markers & summaries & gone chat.
	reqWait, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{
		UID:      "itm_2",
		Status:   "needs_you",
		LastEvID: "ev_last",
		Chat: &struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
			Gone  bool   `json:"gone"`
		}{ID: "chat-gone", Gone: true},
		Wait: &struct {
			Text string `json:"text"`
			At   int64  `json:"at"`
		}{Text: "Waiting for approval"},
	}, nowMs)
	if !ok || reqWait.EventID != "item:itm_2:ev_last" || reqWait.ChatID != "" || reqWait.Summary != "Waiting for approval" || reqWait.OccurredAtMs != nowMs {
		t.Fatalf("unexpected wait fallback request: %+v", reqWait)
	}

	reqDesc, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{
		UID:     "itm_3",
		Status:  "needs_you",
		Version: 4,
		Desc:    "Description body",
	}, nowMs)
	if !ok || reqDesc.EventID != "item:itm_3:v4" || reqDesc.Summary != "Description body" {
		t.Fatalf("unexpected desc fallback: %+v", reqDesc)
	}

	reqTitle, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{
		UID:    "itm_4",
		Status: "needs_you",
		Title:  "Only title",
	}, nowMs)
	if !ok || reqTitle.Summary != "Only title" {
		t.Fatalf("unexpected title fallback: %+v", reqTitle)
	}

	reqDefault, ok := buildNeedsYouNotifyRequest("b1", bot, orcaBotItemRecord{
		UID:    "itm_5",
		Status: "needs_you",
	}, nowMs)
	if !ok || reqDefault.Summary == "" {
		t.Fatalf("unexpected default fallback: %+v", reqDefault)
	}
}

func TestCrossPlatformCoverageRegisterProactiveBotChatSessionP01(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "orca-sessions.json")
	f := &orcaForwarder{
		bin:         "orca",
		bot:         "bot-default",
		localRunner: true,
		sessions:    newOpencodeSessions(sessionPath),
	}
	w := &runnerWorker{
		binding: runnerBinding{BindingID: "b1", Channel: "orca", Profile: "p1"},
		fwd:     f,
	}

	// Invalid IDs fail.
	if _, err := w.registerProactiveBotChatSession("bad bot", "chat-1"); err == nil {
		t.Fatal("expected invalid bot/chat error")
	}

	// Missing sessions map fails closed.
	wNoSess := &runnerWorker{fwd: &orcaForwarder{bin: "orca"}}
	if _, err := wNoSess.registerProactiveBotChatSession("bot-default", "chat-1"); !errors.Is(err, errRunnerResumeStrictFailed) {
		t.Fatalf("expected strict resume err without sessions, got %v", err)
	}

	// Disk persistence failure rolls back in-memory issued state.
	testseam.Swap(t, &connectSessionRename, func(_, _ string) error {
		return errors.New("disk full")
	})
	if _, err := w.registerProactiveBotChatSession("bot-default", "chat-1"); err == nil {
		t.Fatal("expected persist error")
	}
	if w.issued["orca-bot:bot-default:chat-1"] != "" || w.issued["chat-1"] != "" {
		t.Fatalf("memory state must be rolled back on persist failure: %+v", w.issued)
	}

	// Restore real rename: persists both full ID and plain default-bot chat ID.
	testseam.Swap(t, &connectSessionRename, os.Rename)
	fullID, err := w.registerProactiveBotChatSession("bot-default", "chat:chat-1")
	if err != nil || fullID != "orca-bot:bot-default:chat-1" {
		t.Fatalf("registerProactiveBotChatSession = (%q, %v)", fullID, err)
	}
	// Idempotent second call succeeds without error.
	if again, err := w.registerProactiveBotChatSession("bot-default", "chat-1"); err != nil || again != fullID {
		t.Fatalf("second register = (%q, %v)", again, err)
	}

	// Fenced chat is never overwritten.
	w.issued["orca-bot:bot-default:chat-fenced"] = "fenced"
	if _, err := w.registerProactiveBotChatSession("bot-default", "chat-fenced"); !errors.Is(err, errProactiveBotChatFenced) {
		t.Fatalf("expected errProactiveBotChatFenced, got %v", err)
	}
	if w.issued["orca-bot:bot-default:chat-fenced"] != "fenced" {
		t.Fatal("fenced marker must remain intact")
	}

	// Verify disk persistence survives worker restart and passes strict resume lookup.
	wRestarted := &runnerWorker{
		binding: runnerBinding{BindingID: "b1", Channel: "orca", Profile: "p1"},
		fwd: &orcaForwarder{
			bin:         "orca",
			bot:         "bot-default",
			localRunner: true,
			sessions:    newOpencodeSessions(sessionPath),
		},
	}
	s := runnerSessions(wRestarted.fwd, "")
	s.mu.Lock()
	wRestarted.ensureIssuedLoadedLocked(s)
	gotFull := wRestarted.issued["orca-bot:bot-default:chat-1"]
	gotPlain := wRestarted.issued["chat-1"]
	s.mu.Unlock()
	if gotFull != "1" || gotPlain != "1" {
		t.Fatalf("restarted issued map missing entries: full=%q plain=%q", gotFull, gotPlain)
	}
}

func TestCrossPlatformCoverageOrcaNotifyLedgerPersistenceAndPruning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "orca-notify-state.json")

	// Missing file -> fresh state.
	st := loadOrcaNotifyLedger(path)
	if st.BaselineDone || len(st.SeenEvents) != 0 || len(st.Pending) != 0 {
		t.Fatalf("unexpected fresh state: %+v", st)
	}

	// Corrupt JSON / wrong version -> fresh state.
	if err := os.WriteFile(path, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadOrcaNotifyLedger(path).BaselineDone {
		t.Fatal("corrupt ledger should reset")
	}
	if err := os.WriteFile(path, []byte(`{"version":99,"baselineDone":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadOrcaNotifyLedger(path).BaselineDone {
		t.Fatal("mismatched version should reset")
	}
	// Valid JSON with nil maps initializes maps.
	if err := os.WriteFile(path, []byte(`{"version":1,"baselineDone":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded := loadOrcaNotifyLedger(path)
	if !loaded.BaselineDone || loaded.SeenEvents == nil || loaded.Pending == nil {
		t.Fatalf("expected initialized maps: %+v", loaded)
	}

	// Pruning seen events and pending outbox preserves newest & deterministic order.
	for i := 0; i < orcaNotifyMaxSeenEvents+5; i++ {
		ts := int64(i / 2)
		loaded.SeenEvents[fmt.Sprintf("ev-%04d", i)] = ts
	}
	for i := 0; i < orcaNotifyMaxOutbox+5; i++ {
		ts := int64(i / 2)
		id := fmt.Sprintf("pend-%03d", i)
		loaded.Pending[id] = &orcaNotifyPendingItem{
			Request: runnerNotifyRequest{EventID: id, OccurredAtMs: ts},
		}
	}
	if err := saveOrcaNotifyLedger(path, loaded); err != nil {
		t.Fatalf("saveOrcaNotifyLedger err = %v", err)
	}
	reloaded := loadOrcaNotifyLedger(path)
	if len(reloaded.SeenEvents) != orcaNotifyMaxSeenEvents || len(reloaded.Pending) != orcaNotifyMaxOutbox {
		t.Fatalf("pruned sizes = (%d, %d)", len(reloaded.SeenEvents), len(reloaded.Pending))
	}
}

func TestCrossPlatformCoverageOrcaNotifyScannersPaginationAndErrors(t *testing.T) {
	// Paginated needs-you items + duplicate cursor stop + max pages stop.
	f := scriptedOrca(t,
		orcaOK("bot item list --bot bot-1 --status needs-you --limit 50", `{"items":[{"uid":"u1","status":"needs_you"}],"nextCursor":"c1"}`),
		orcaOK("bot item list --bot bot-1 --status needs-you --limit 50 --cursor c1", `{"items":[{"uid":"u2","status":"needs_you"}],"nextCursor":"c1"}`),
	)
	items, ok := f.listBotNeedsYouItems(context.Background(), "bot-1")
	if !ok || len(items) != 2 {
		t.Fatalf("paginated items = (%d, %v)", len(items), ok)
	}

	// Max pages cap.
	var maxSteps []orcaStep
	for i := 0; i < orcaNotifyMaxPages; i++ {
		cmd := "bot item list --bot bot-1 --status needs-you --limit 50"
		if i > 0 {
			cmd += fmt.Sprintf(" --cursor p%d", i)
		}
		maxSteps = append(maxSteps, orcaOK(cmd, fmt.Sprintf(`{"items":[{"uid":"u%d","status":"needs_you"}],"nextCursor":"p%d"}`, i, i+1)))
	}
	fMax := scriptedOrca(t, maxSteps...)
	items, ok = fMax.listBotNeedsYouItems(context.Background(), "bot-1")
	if !ok || len(items) != orcaNotifyMaxPages {
		t.Fatalf("max pages items = (%d, %v)", len(items), ok)
	}

	// Error & malformed JSON in items / automations / runs.
	fBad := scriptedOrca(t,
		orcaFailure("bot item list --bot bot-1 --status needs-you --limit 50", "runtime_error"),
		orcaOK("bot item list --bot bot-1 --status needs-you --limit 50", `{"items":"bad"}`),
	)
	if _, ok := fBad.listBotNeedsYouItems(context.Background(), "bot-1"); ok {
		t.Fatal("expected failure on item list error")
	}
	if _, ok := fBad.listBotNeedsYouItems(context.Background(), "bot-1"); ok {
		t.Fatal("expected failure on item list malformed json")
	}
}

func TestCrossPlatformCoverageRunnerContractNotifyOwnerAndRateLimitLogging(t *testing.T) {
	caller := &runnerFakeMCPCaller{
		responses: map[string][]string{
			runnerToolNotify: {
				`{"success":true,"data":{"eventId":"ev-1","deliveryState":"bridged","bridgeReady":true}}`,
			},
		},
	}
	oldDeps := deps
	deps = &Deps{Caller: caller}
	t.Cleanup(func() { deps = oldDeps })

	out, err := newRunnerBridgeClient().NotifyOwner(context.Background(), runnerNotifyRequest{
		BindingID: "b1",
		EventID:   "ev-1",
		Kind:      runnerNotifyKindNeedsYou,
		BotID:     "bot-1",
		Summary:   "Please review",
	})
	if err != nil || out.DeliveryState != "bridged" || !out.BridgeReady {
		t.Fatalf("NotifyOwner = (%+v, %v)", out, err)
	}
	if len(caller.calls) != 1 || caller.calls[0].productID != xiaodingRunnerServerID || caller.calls[0].toolName != runnerToolNotify || caller.calls[0].args["eventId"] != "ev-1" {
		t.Fatalf("unexpected MCP call: %+v", caller.calls)
	}

	// Rate limit error code allowed in logError without panic.
	w := &runnerWorker{binding: runnerBinding{Channel: "orca"}}
	w.logError("notify", "", "RPC_FAILED", &runnerRPCError{Tool: runnerToolNotify, Code: runnerErrRateLimited, Message: "limit"})

	// Verify Heartbeat propagates proactiveNotifyEnabled dynamically.
	client := &stubRunnerBridgeClient{orcaBotsEnabled: true, proactiveNotifyEnabled: true}
	wHB := &runnerWorker{
		binding:                runnerBinding{BindingID: "b1", Channel: "orca"},
		client:                 client,
		fwd:                    &orcaForwarder{bin: "orca", localRunner: true},
		proactiveNotifyTrigger: make(chan struct{}, 1),
	}
	if err := wHB.sendHeartbeat(context.Background(), 1, nil, nil); err != nil {
		t.Fatalf("sendHeartbeat err = %v", err)
	}
	if !wHB.proactiveNotifyEnabled.Load() {
		t.Fatal("heartbeat should enable proactive notify")
	}
	client.proactiveNotifyEnabled = false
	if err := wHB.sendHeartbeat(context.Background(), 1, nil, nil); err != nil {
		t.Fatalf("sendHeartbeat disable err = %v", err)
	}
	if wHB.proactiveNotifyEnabled.Load() {
		t.Fatal("heartbeat should dynamically disable proactive notify")
	}
}

func TestCrossPlatformCoverageOrcaNeedsYouChoiceCard(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	bot := runnerOrcaBotInfo{ID: "bot-66", Name: "66"}

	// 1. Structured single-select Needs you item builds full choice card payload (tags, title, subtitle, context + option details, recommended).
	item := orcaBotItemRecord{
		UID:    "item-850",
		Number: 850,
		Title:  "Release 模板 V53→V55 推全量 (default 100%)",
		Status: "needs_you",
		Chat: &struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
			Gone  bool   `json:"gone"`
		}{ID: "chat-850", Kind: "chat"},
		Question: &orcaBotItemQuestionRec{
			EventID: "e23",
			Text:    "已复核原单，只剩最终审批确认。\n\nAICF 12175607 普通审批2 请你本人点，点完回「批了」？\n   - 好了 (recommended): 立即继续推进\n   - 稍后再说: 先挂起",
			Gist:    "短摘要",
			Decisions: []orcaBotItemDecisionRec{{
				Question: "AICF 12175607 普通审批2 请你本人点，点完回「批了」？",
				Replies: []orcaBotItemReplyRec{
					{Label: "好了", Detail: "立即继续推进", Recommended: true},
					{Label: "稍后再说", Detail: "先挂起"},
				},
			}},
		},
	}
	req, emit := buildNeedsYouNotifyRequest("bind-1", bot, item, nowMs)
	if !emit {
		t.Fatalf("expected needs_you item to emit")
	}
	var meta struct {
		Source     string                   `json:"source"`
		ItemUID    string                   `json:"itemUid"`
		ItemNumber int                      `json:"itemNumber"`
		ItemTitle  string                   `json:"itemTitle"`
		Choice     *orcaNotifyChoicePayload `json:"choice"`
	}
	if err := json.Unmarshal([]byte(req.MetaJSON), &meta); err != nil {
		t.Fatalf("unmarshal metaJson: %v", err)
	}
	if meta.Choice == nil {
		t.Fatalf("expected structured choice payload in metaJson, got %s", req.MetaJSON)
	}
	if meta.ItemNumber != 850 || meta.ItemTitle != "Release 模板 V53→V55 推全量 (default 100%)" {
		t.Fatalf("unexpected item metadata: %+v", meta)
	}
	if len(meta.Choice.Tags) != 2 || meta.Choice.Tags[0] != "Orca · 66" || meta.Choice.Tags[1] != "Needs you" {
		t.Fatalf("unexpected tags: %+v", meta.Choice.Tags)
	}
	if meta.Choice.Title != "AICF 12175607 普通审批2 请你本人点，点完回「批了」？" {
		t.Fatalf("unexpected choice title: %q", meta.Choice.Title)
	}
	if meta.Choice.Text != "事项 #850 · Release 模板 V53→V55 推全量 (default 100%)" {
		t.Fatalf("unexpected choice subtitle: %q", meta.Choice.Text)
	}
	if !strings.Contains(meta.Choice.Context, "已复核原单，只剩最终审批确认。") || !strings.Contains(meta.Choice.Context, "A. 好了：立即继续推进") {
		t.Fatalf("unexpected choice context: %q", meta.Choice.Context)
	}
	if meta.Choice.Recommended == nil || *meta.Choice.Recommended != 0 {
		t.Fatalf("expected recommended=0, got %+v", meta.Choice.Recommended)
	}

	// 2. Context fallbacks (gist, desc, detail-only) + subtitle variants + nameless bot + UTF-8 truncation.
	if got := truncateUTF8Bytes("你好世界", 5); got != "你" {
		t.Fatalf("expected clean UTF-8 truncation, got %q", got)
	}
	gistItem := item
	gistItem.Number = 0
	gistItem.Title = "无编号事项"
	gistItem.Question = &orcaBotItemQuestionRec{
		EventID: "e24",
		Text:    "是否发布？",
		Gist:    "来自 gist 的上下文",
		Decisions: []orcaBotItemDecisionRec{{
			Question: "是否发布？",
			Replies:  []orcaBotItemReplyRec{{Label: "发布"}, {Label: "取消"}},
		}},
	}
	if c := buildNeedsYouChoicePayload(runnerOrcaBotInfo{ID: "bot-noname"}, gistItem); c == nil || c.Tags[0] != "Orca" || c.Text != "无编号事项" || c.Context != "来自 gist 的上下文" {
		t.Fatalf("unexpected gist fallback choice: %+v", c)
	}

	descItem := gistItem
	descItem.Number = 12
	descItem.Title = ""
	descItem.Desc = "来自 description 的上下文"
	descItem.Question = &orcaBotItemQuestionRec{
		EventID: "e25",
		Text:    "继续吗？",
		Decisions: []orcaBotItemDecisionRec{{
			Question: "继续吗？",
			Replies:  []orcaBotItemReplyRec{{Label: "是"}, {Label: "否"}},
		}},
	}
	if c := buildNeedsYouChoicePayload(bot, descItem); c == nil || c.Text != "事项 #12" || c.Context != "来自 description 的上下文" {
		t.Fatalf("unexpected desc fallback choice: %+v", c)
	}

	detailOnly := descItem
	detailOnly.Desc = ""
	detailOnly.Question = &orcaBotItemQuestionRec{
		EventID: "e26",
		Text:    "选哪个？",
		Decisions: []orcaBotItemDecisionRec{{
			Question: "选哪个？",
			Replies:  []orcaBotItemReplyRec{{Label: "甲", Detail: "快"}, {Label: "乙"}},
		}},
	}
	if c := buildNeedsYouChoicePayload(bot, detailOnly); c == nil || c.Context != "A. 甲：快" {
		t.Fatalf("unexpected detail-only context: %+v", c)
	}

	// 3. Guardrails & data-driven contract eval matrix:
	// non-resumable chat, multi-select, multi-decision, <2/>6 options, empty prompt/label,
	// duplicate labels, exact 80/40 rune boundaries vs 81/41 over-limit (must NOT truncate — fall back to Markdown).
	noChat := item
	noChat.Chat = nil
	reqNoChat, emitNoChat := buildNeedsYouNotifyRequest("bind-1", bot, noChat, nowMs)
	if !emitNoChat || strings.Contains(reqNoChat.MetaJSON, `"choice"`) {
		t.Fatalf("non-resumable item must not emit choice card: %s", reqNoChat.MetaJSON)
	}
	evalCases := []struct {
		name        string
		item        orcaBotItemRecord
		wantChoice  bool
		wantOpts    int
		wantRec     *int
		wantTitleIn string
	}{
		{
			name:       "nil_question_falls_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-nil-q", Status: "needs_you"},
			wantChoice: false,
		},
		{
			name:       "multi_select_falls_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-multi", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "多选？", Multi: true, Replies: []orcaBotItemReplyRec{{Label: "A"}, {Label: "B"}}}}}},
			wantChoice: false,
		},
		{
			name: "multi_decision_falls_back_to_markdown",
			item: orcaBotItemRecord{UID: "u-two-ask", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{
				{Question: "问题1？", Replies: []orcaBotItemReplyRec{{Label: "A"}, {Label: "B"}}},
				{Question: "问题2？", Replies: []orcaBotItemReplyRec{{Label: "C"}, {Label: "D"}}},
			}}},
			wantChoice: false,
		},
		{
			name:       "zero_options_falls_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-zero-opt", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "纯文本问询？"}}}},
			wantChoice: false,
		},
		{
			name:       "one_option_falls_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-one-opt", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "单选？", Replies: []orcaBotItemReplyRec{{Label: "A"}}}}}},
			wantChoice: false,
		},
		{
			name: "seven_options_falls_back_to_markdown",
			item: orcaBotItemRecord{UID: "u-seven-opt", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "七选一？", Replies: []orcaBotItemReplyRec{
				{Label: "1"}, {Label: "2"}, {Label: "3"}, {Label: "4"}, {Label: "5"}, {Label: "6"}, {Label: "7"},
			}}}}},
			wantChoice: false,
		},
		{
			name: "six_options_allowed_with_recommended",
			item: orcaBotItemRecord{UID: "u-six-opt", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "六选一？", Replies: []orcaBotItemReplyRec{
				{Label: "1"}, {Label: "2"}, {Label: "3", Recommended: true}, {Label: "4"}, {Label: "5"}, {Label: "6"},
			}}}}},
			wantChoice:  true,
			wantOpts:    6,
			wantRec:     func() *int { v := 2; return &v }(),
			wantTitleIn: "六选一？",
		},
		{
			name:       "empty_question_falls_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-empty-q", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "   ", Replies: []orcaBotItemReplyRec{{Label: "A"}, {Label: "B"}}}}}},
			wantChoice: false,
		},
		{
			name:       "empty_label_falls_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-empty-lbl", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "空标签？", Replies: []orcaBotItemReplyRec{{Label: "A"}, {Label: "   "}}}}}},
			wantChoice: false,
		},
		{
			name:       "duplicate_labels_fall_back_to_markdown",
			item:       orcaBotItemRecord{UID: "u-dup-lbl", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{Question: "重复？", Replies: []orcaBotItemReplyRec{{Label: "A"}, {Label: "A"}}}}}},
			wantChoice: false,
		},
		{
			name: "exact_80_rune_question_and_40_rune_option_allowed",
			item: orcaBotItemRecord{UID: "u-exact-limit", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{
				Question: strings.Repeat("问", 80),
				Replies:  []orcaBotItemReplyRec{{Label: strings.Repeat("选", 40)}, {Label: "取消"}},
			}}}},
			wantChoice:  true,
			wantOpts:    2,
			wantTitleIn: strings.Repeat("问", 80),
		},
		{
			name: "question_too_long_for_any_card_falls_back",
			item: orcaBotItemRecord{UID: "u-over-q", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{
				Question: strings.Repeat("问", 634),
				Replies:  []orcaBotItemReplyRec{{Label: "同意"}, {Label: "拒绝"}},
			}}}},
			wantChoice: false,
		},
		{
			name: "over_100_rune_option_must_not_truncate_and_falls_back",
			item: orcaBotItemRecord{UID: "u-over-opt", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{
				Question: "是否执行？",
				Replies:  []orcaBotItemReplyRec{{Label: strings.Repeat("选", 101)}, {Label: "暂缓"}},
			}}}},
			wantChoice: false,
		},
		{
			name: "whitespace_collapsed_within_limit_allowed",
			item: orcaBotItemRecord{UID: "u-ws-collapse", Status: "needs_you", Question: &orcaBotItemQuestionRec{Decisions: []orcaBotItemDecisionRec{{
				Question: "   " + strings.Repeat("问", 78) + "   \n\t  吗 ",
				Replies:  []orcaBotItemReplyRec{{Label: "  " + strings.Repeat("选", 38) + "   项 "}, {Label: "取消"}},
			}}}},
			wantChoice: true,
			wantOpts:   2,
		},
	}
	for _, tc := range evalCases {
		t.Run(tc.name, func(t *testing.T) {
			c := buildNeedsYouChoicePayload(bot, tc.item)
			if !tc.wantChoice {
				if c != nil {
					t.Fatalf("expected nil choice for %s, got %+v", tc.name, c)
				}
				return
			}
			if c == nil {
				t.Fatalf("expected choice payload for %s, got nil", tc.name)
			}
			if len(c.Options) != tc.wantOpts {
				t.Fatalf("expected %d options, got %d (%+v)", tc.wantOpts, len(c.Options), c.Options)
			}
			if tc.wantRec != nil && (c.Recommended == nil || *c.Recommended != *tc.wantRec) {
				t.Fatalf("expected recommended=%d, got %+v", *tc.wantRec, c.Recommended)
			}
			if tc.wantTitleIn != "" && c.Title != tc.wantTitleIn {
				t.Fatalf("expected exact untruncated title %q, got %q", tc.wantTitleIn, c.Title)
			}
		})
	}

	// 4. Post-question approval constraints must be preserved while duplicate prompt/option lines are removed.
	postConstraintItem := orcaBotItemRecord{
		UID:    "item-post-constraint",
		Number: 851,
		Title:  "发布审批",
		Status: "needs_you",
		Question: &orcaBotItemQuestionRec{
			EventID: "e27",
			Text:    "已复核。\n是否发布？\n\n- 发布 (recommended): 先发灰度\n* 暂缓\n仅批准灰度，禁止全量\n- 发布：禁止在周五执行",
			Decisions: []orcaBotItemDecisionRec{{
				Question: "是否发布？",
				Replies: []orcaBotItemReplyRec{
					{Label: "发布", Detail: "先发灰度", Recommended: true},
					{Label: "暂缓"},
				},
			}},
		},
	}
	cPost := buildNeedsYouChoicePayload(bot, postConstraintItem)
	if cPost == nil {
		t.Fatalf("expected choice payload for post-constraint item")
	}
	if !strings.Contains(cPost.Context, "已复核。") || !strings.Contains(cPost.Context, "仅批准灰度，禁止全量") || !strings.Contains(cPost.Context, "- 发布：禁止在周五执行") {
		t.Fatalf("post-question approval constraints must be preserved, got %q", cPost.Context)
	}
	if strings.Contains(cPost.Context, "是否发布？") || strings.Contains(cPost.Context, "- 发布 (recommended)") || strings.Contains(cPost.Context, "* 暂缓") {
		t.Fatalf("duplicate prompt/option lines should be stripped from context, got %q", cPost.Context)
	}
	if !strings.Contains(cPost.Context, "A. 发布：先发灰度") {
		t.Fatalf("expected structured option detail in context, got %q", cPost.Context)
	}

	// Non-duplicate bullet lines inside option block (different detail or non-matching text) must be preserved.
	nonDupBulletItem := orcaBotItemRecord{
		UID:    "item-nondup-bullet",
		Number: 852,
		Title:  "额外约束审批",
		Status: "needs_you",
		Question: &orcaBotItemQuestionRec{
			EventID: "e28",
			Text:    "是否发布？\n- 发布：仅限灰度集群\n- 发布前先备份",
			Decisions: []orcaBotItemDecisionRec{{
				Question: "是否发布？",
				Replies: []orcaBotItemReplyRec{
					{Label: "发布", Detail: "常规发布"},
					{Label: "取消"},
				},
			}},
		},
	}
	cNonDup := buildNeedsYouChoicePayload(bot, nonDupBulletItem)
	if cNonDup == nil || !strings.Contains(cNonDup.Context, "- 发布：仅限灰度集群") || !strings.Contains(cNonDup.Context, "- 发布前先备份") {
		t.Fatalf("non-duplicate bullet constraints must not be stripped, got %+v", cNonDup)
	}

	// Question at line 0 followed immediately by constraint (no pre-question text).
	afterOnlyItem := orcaBotItemRecord{
		UID:    "item-after-only",
		Number: 853,
		Title:  "后置约束",
		Status: "needs_you",
		Question: &orcaBotItemQuestionRec{
			EventID: "e29",
			Text:    "是否发布？\n仅批准灰度，禁止全量",
			Gist:    "不应该覆盖后置正文",
			Decisions: []orcaBotItemDecisionRec{{
				Question: "是否发布？",
				Replies:  []orcaBotItemReplyRec{{Label: "发布"}, {Label: "取消"}},
			}},
		},
	}
	cAfterOnly := buildNeedsYouChoicePayload(bot, afterOnlyItem)
	if cAfterOnly == nil || cAfterOnly.Context != "仅批准灰度，禁止全量" {
		t.Fatalf("expected post-question constraint preserved over gist, got %+v", cAfterOnly)
	}
}

func TestCrossPlatformCoverageOrcaNeedsYouChoiceMixedBatchIsolation(t *testing.T) {
	nowMs := int64(1_700_001_000_000)
	f := scriptedOrca(t,
		orcaOK("bot list", `{"bots":[{"id":"bot-1","name":"小6"}]}`),
		orcaOK("bot item list --bot bot-1 --status needs-you --limit 50", `{"items":[
			{
				"uid":"u-bad-decisions-obj",
				"number":101,
				"title":"异常 decisions 对象",
				"status":"needs_you",
				"updatedAt":1700000900000,
				"chat":{"id":"chat-101","kind":"chat"},
				"question":{
					"eventId":"e1",
					"text":"请确认异常 decisions 事项",
					"decisions":{"question":"旧形状对象"},
					"partiallyAnswered":{"nested":true}
				}
			},
			{
				"uid":"u-bad-detail-obj",
				"number":102,
				"title":"异常 detail 对象",
				"status":"needs_you",
				"updatedAt":1700000901000,
				"chat":{"id":"chat-102","kind":"chat"},
				"question":{
					"eventId":"e2",
					"text":"请确认异常 detail 事项",
					"decisions":[{"question":"是否继续？","replies":[{"label":"是","detail":{"nested":"obj"}},{"label":"否"}]}]
				}
			},
			{
				"uid":"u-bad-gist-valid-choice",
				"number":103,
				"title":"异常 gist 但卡片正常",
				"description":"来自 desc 的兜底上下文",
				"status":"needs_you",
				"updatedAt":1700000902000,
				"chat":{"id":"chat-103","kind":"chat"},
				"question":{
					"eventId":"e3",
					"text":"是否上线？",
					"gist":{"unexpected":"obj"},
					"partiallyAnswered":"legacy-string",
					"decisions":[{"question":"是否上线？","replies":[{"label":"上线"},{"label":"暂缓"}]}]
				}
			},
			{
				"uid":"u-good-choice",
				"number":104,
				"title":"正常单选事项",
				"status":"needs_you",
				"updatedAt":1700000903000,
				"chat":{"id":"chat-104","kind":"chat"},
				"question":{
					"eventId":"e4",
					"text":"是否通过？",
					"gist":"来自 JSON raw gist",
					"decisions":[{"question":"是否通过？","replies":[{"label":"通过","recommended":true},{"label":"打回"}]}]
				}
			},
			{
				"uid":"u-plain-no-decisions",
				"number":105,
				"title":"无 decisions 纯文本",
				"status":"needs_you",
				"updatedAt":1700000904000,
				"chat":{"id":"chat-105","kind":"chat"},
				"question":{
					"eventId":"e5",
					"text":"请补充说明"
				}
			}
		]}`),
	)

	w := &runnerWorker{binding: runnerBinding{BindingID: "b-mix", Channel: "orca", Profile: "p1"}}
	ledger := newOrcaNotifyLedgerState()
	ledger.BaselineDone = true

	events, _, complete := w.collectProactiveEvents(context.Background(), f, ledger, nowMs)
	if !complete {
		t.Fatalf("mixed batch with malformed optional choice fields must still complete")
	}
	if len(events) != 5 {
		t.Fatalf("expected all 5 items emitted without blocking batch, got %d: %+v", len(events), events)
	}

	byID := make(map[string]runnerNotifyRequest, len(events))
	for _, ev := range events {
		byID[ev.EventID] = ev
	}
	parseMeta := func(ev runnerNotifyRequest) (choice *orcaNotifyChoicePayload) {
		var m struct {
			Choice *orcaNotifyChoicePayload `json:"choice"`
		}
		if err := json.Unmarshal([]byte(ev.MetaJSON), &m); err != nil {
			t.Fatalf("unmarshal metaJson for %s: %v", ev.EventID, err)
		}
		return m.Choice
	}

	// Malformed decisions object -> falls back to Markdown, original summary intact.
	ev1 := byID["item:u-bad-decisions-obj:e1"]
	if ev1.Summary != "请确认异常 decisions 事项" || parseMeta(ev1) != nil {
		t.Fatalf("expected Markdown fallback for bad decisions object, got %+v", ev1)
	}
	// Malformed reply.detail object -> falls back to Markdown, original summary intact.
	ev2 := byID["item:u-bad-detail-obj:e2"]
	if ev2.Summary != "请确认异常 detail 事项" || parseMeta(ev2) != nil {
		t.Fatalf("expected Markdown fallback for bad reply detail object, got %+v", ev2)
	}
	// Malformed gist + string partiallyAnswered -> ignored safely, valid choice card still built with desc fallback.
	ev3 := byID["item:u-bad-gist-valid-choice:e3"]
	c3 := parseMeta(ev3)
	if c3 == nil || c3.Title != "是否上线？" || c3.Context != "来自 desc 的兜底上下文" {
		t.Fatalf("expected valid choice card with desc fallback, got %+v", c3)
	}
	// Normal choice item in same batch -> emits full choice card with JSON raw gist.
	ev4 := byID["item:u-good-choice:e4"]
	c4 := parseMeta(ev4)
	if c4 == nil || c4.Title != "是否通过？" || c4.Context != "来自 JSON raw gist" || c4.Recommended == nil || *c4.Recommended != 0 {
		t.Fatalf("expected full choice card for normal item, got %+v", c4)
	}
	// Plain item without decisions -> emits Markdown.
	ev5 := byID["item:u-plain-no-decisions:e5"]
	if ev5.Summary != "请补充说明" || parseMeta(ev5) != nil {
		t.Fatalf("expected Markdown for plain item without decisions, got %+v", ev5)
	}
}
