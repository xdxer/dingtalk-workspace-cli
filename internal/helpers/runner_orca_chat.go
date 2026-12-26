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
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The owner's words go into a Bot's own chat, as if typed in Orca, and what the
// Bot says there goes back. A task for a node with runnerCapOrcaMail ends once
// the words are delivered; the answer follows as a notification.

const (
	runnerCapOrcaMail = "orca-mail"
	orcaAskDelivered  = "delivered"
	orcaAskMax        = 100
	orcaAskMatchRunes = 120
	orcaAskReadTries  = 3

	orcaAskNote = "> 来自千问小钉 · 每步先说在做什么，12 字内 · 最后先说结论，五句内 · 要我拍板走 Needs you，别弹选择题 · 以后要通知用 `dws event send-local`"
)

var (
	orcaAskDeliverTimeout = 8 * time.Second
	orcaAskTick           = 3 * time.Second
	orcaAskMaxWait        = 30 * time.Second
	orcaAskMaxAge         = 24 * time.Hour // the server recognizes a repeat this long
	orcaAskHandOffMargin  = 20 * time.Second
)

// orcaAsk is one message from the owner to a Bot.
type orcaAsk struct {
	RequestID string `json:"requestId"`
	TaskID    string `json:"taskId,omitempty"`
	BotID     string `json:"botId"`
	BotName   string `json:"botName"`
	Chat      string `json:"chat"`
	Title     string `json:"title"`
	Text      string `json:"text"` // how it starts, to find it in the chat
	SentMs    int64  `json:"sentMs"`
	DoneMs    int64  `json:"doneMs,omitempty"`  // 0 while the owner waits for the answer
	Waiting   bool   `json:"waiting,omitempty"` // the owner knows that Orca waits for them
}

type orcaAsks struct {
	mu     sync.Mutex
	loaded bool
	list   []orcaAsk // oldest first
}

func (w *runnerWorker) orcaAsksPath() string {
	return filepath.Join(filepath.Dir(w.proactiveNotifyLedgerPath()), "orca-asks.json")
}

// changeAsks is the only way to the list. A nil result leaves it as it is.
func (w *runnerWorker) changeAsks(change func([]orcaAsk) []orcaAsk) {
	w.asks.mu.Lock()
	defer w.asks.mu.Unlock()
	if !w.asks.loaded {
		w.asks.loaded = true
		if raw, err := os.ReadFile(w.orcaAsksPath()); err == nil {
			_ = json.Unmarshal(raw, &w.asks.list)
		}
	}
	next := change(w.asks.list)
	if next == nil {
		return
	}
	w.asks.list = next[max(0, len(next)-orcaAskMax):]
	if err := writeEmployeeJSON(w.orcaAsksPath(), w.asks.list); err != nil {
		w.logError("ask", "", "STATE_SAVE_FAILED", err)
	}
}

func (w *runnerWorker) rememberAsk(ask orcaAsk) {
	w.changeAsks(func(list []orcaAsk) []orcaAsk {
		oldest := runnerNow().Add(-orcaAskMaxAge).UnixMilli()
		list = slices.DeleteFunc(slices.Clone(list), func(a orcaAsk) bool { return a.RequestID == ask.RequestID || a.SentMs < oldest })
		return append(list, ask)
	})
}

func (w *runnerWorker) updateAsk(id string, change func(*orcaAsk)) {
	w.changeAsks(func(list []orcaAsk) []orcaAsk {
		list = slices.Clone(list)
		for i := range list {
			if list[i].RequestID == id {
				change(&list[i])
			}
		}
		return list
	})
}

func (w *runnerWorker) recentAsks() (list []orcaAsk) {
	w.changeAsks(func(all []orcaAsk) []orcaAsk {
		list = slices.Clone(all)
		return nil
	})
	oldest := runnerNow().Add(-orcaAskMaxAge).UnixMilli()
	return slices.DeleteFunc(list, func(a orcaAsk) bool { return a.SentMs < oldest })
}

// awaitsAnswer reports whether a task is over but its answer is still to come.
func (w *runnerWorker) awaitsAnswer(taskID string) bool {
	return slices.ContainsFunc(w.recentAsks(), func(a orcaAsk) bool { return a.TaskID == taskID && a.DoneMs == 0 })
}

// askBot says something in a Bot's chat, the one for the owner's messages from
// DingTalk unless another is given. A busy Bot hears it during its turn.
func (f *orcaForwarder) askBot(ctx context.Context, botID, title, chat, prompt string) (orcaAsk, error) {
	bot, err := f.lookupLocalBot(ctx, botID)
	if err != nil {
		return orcaAsk{}, err
	}
	own := chat == ""
	if own {
		if chat, err = f.ownerChat(ctx, botID); err != nil {
			return orcaAsk{}, err
		}
	}
	chat = f.freeOwnerChat(ctx, botID, chat)
	text := prompt + "\n\n" + orcaAskNote
	if title = sanitizeOrcaBotText(title, orcaNotifyChatTitleMaxRunes); title == "" {
		title = sanitizeOrcaBotText(firstNonEmptyLine(prompt), orcaNotifyChatTitleMaxRunes)
	}
	ask := orcaAsk{BotID: botID, BotName: bot.Name, Chat: chat, Title: title, Text: askMatchText(text), SentMs: runnerNow().UnixMilli()}
	ask.RequestID, _, err = f.send(ctx, chat, text, "--now")
	if own && errors.Is(err, errOrcaSessionMissing) {
		// Orca closes quiet chats. Nothing was sent, so this one opens again.
		if ask.Chat, err = f.reopenOwnerChat(ctx, botID, chat); err != nil {
			return orcaAsk{}, err
		}
		ask.RequestID, _, err = f.send(ctx, ask.Chat, text, "--now")
	}
	if errors.Is(err, errOrcaSessionMissing) {
		err = &orcaTurnError{Code: orcaCodeBotChatClosed, Detail: "原 Orca Bot 会话已不存在，本轮未发送"}
	}
	return ask, err
}

func askMatchText(text string) string {
	return truncateRunes(strings.TrimSpace(text), orcaAskMatchRunes)
}

// orcaAskState is what Orca knows about a message right now.
type orcaAskState struct {
	Done      bool
	BlockedOn string // Orca waits for a person
	Question  string // the dialog that the Bot opened
	Queued    bool
	Step      string // what the Bot said before its latest action
	Text      string
	Silent    bool // the owner has a card for all that the Bot said
	Failure   *orcaTurnError
}

// checkAsk never sends anything, so it may be repeated. later counts the asks
// after this one that read the same.
func (f *orcaForwarder) checkAsk(ctx context.Context, ask orcaAsk, wait time.Duration, later int) (orcaAskState, error) {
	callCtx, cancel := context.WithTimeout(ctx, wait+orcaShortCallTimeout)
	defer cancel()
	res := f.call(callCtx, []string{"agent", "wait", ask.RequestID, "--timeout", fmt.Sprint(max(1, int(wait.Seconds())))})
	var turn struct {
		Turn      string `json:"turn"`
		Status    string `json:"status"`
		Outcome   string `json:"outcome"`
		Stage     string `json:"stage"`
		BlockedOn string `json:"blockedOn"`
	}
	if !res.parsed || !res.env.OK || json.Unmarshal(res.env.Result, &turn) != nil {
		return orcaAskState{}, &orcaTurnError{Code: orcaCodeResultUnknown, Submitted: true, Detail: "无法确认 Orca 本轮结果，未自动重发"}
	}
	state := orcaAskState{Done: true}
	switch turn.Status {
	case "timed_out":
		state = orcaAskState{BlockedOn: turn.BlockedOn, Queued: turn.Stage == "queued" || turn.Stage == "turn_queued"}
		asks := state.BlockedOn == "question" && !ask.Waiting
		if ask.TaskID != "" && !state.Queued && (asks || state.BlockedOn == "") {
			if chat, err := f.history(ctx, ask.Chat, true); err == nil {
				state.Step, state.Question = chat.step(), chat.question()
			}
		}
		return state, nil
	case "refused":
		state.Failure = &orcaTurnError{Code: orcaCodeTurnRefused, Submitted: true, Detail: "Orca Bot 没有接受这条消息"}
		return state, nil
	case "fenced":
		state.Failure = &orcaTurnError{Code: orcaCodeTurnFenced, Submitted: true, Detail: "Orca Bot 的会话已被替换，无法跟踪本轮"}
		return state, nil
	case "done":
		if turn.Outcome != "success" {
			state.Failure = &orcaTurnError{Code: orcaCodeBotTurnFailed, Submitted: true, Detail: "Orca Bot 本轮没有正常结束"}
		}
	default: // Orca cannot tell which turn took it, but the chat shows the answer
		turn.Turn = "shared"
	}
	chat, err := f.history(ctx, ask.Chat, true)
	if err != nil {
		return orcaAskState{}, err
	}
	if state.Text, state.Done = chat.answerTo(ask.Text, later, turn.Turn == "shared"); !state.Done {
		state.Step = chat.step()
	}
	return state, nil
}

// question returns the dialog that is open in the chat. Only Orca can answer it.
func (h orcaHistory) question() string {
	if len(h.Entries) == 0 {
		return ""
	}
	if last := h.Entries[len(h.Entries)-1]; last.Kind == "question" {
		return strings.TrimSpace(last.Text)
	}
	return ""
}

// step returns what the Bot said it is doing. Words with no action after them
// may already be the answer.
func (h orcaHistory) step() string {
	step, said := "", ""
	for _, e := range h.Entries {
		switch text := strings.TrimSpace(e.Text); {
		case e.Kind == "tool":
			step = said
		case e.Kind == "message" && strings.EqualFold(e.Role, "user"):
			step, said = "", ""
		case e.Kind == "message" && !isOrcaNoReplyText(text):
			said = text
		}
	}
	return step
}

// answerTo returns what the Bot said last about a message, and whether that turn
// is over. A message that joined another turn is answered with the next one.
func (h orcaHistory) answerTo(text string, later int, shared bool) (answer string, over bool) {
	isUser := func(e orcaEntry) bool { return e.Kind == "message" && strings.EqualFold(e.Role, "user") }
	at := -1 // a long turn can push the message out of the history
	for i := len(h.Entries) - 1; i >= 0; i-- {
		if isUser(h.Entries[i]) && askMatchText(h.Entries[i].Text) == text {
			if later--; later < 0 {
				at = i
				break
			}
		}
	}
	for {
		turn := h.Entries[at+1:]
		end := slices.IndexFunc(turn, isUser)
		if end < 0 {
			return orcaLastWords(turn), h.State != "working"
		}
		// A message that came in during the work leaves only a step before it.
		if answer = orcaLastWords(turn[:end]); !shared || answer != "" && turn[end-1].Kind != "tool" {
			return answer, true
		}
		at += end + 1
	}
}

// orcaLastWords is the text after the last tool, else the last text before it.
func orcaLastWords(turn []orcaEntry) string {
	var parts []string
	last := ""
	for _, e := range turn {
		switch text := strings.TrimSpace(e.Text); {
		case e.Kind == "tool":
			parts = nil
		case e.Kind == "message" && strings.EqualFold(e.Role, "assistant") && !isOrcaNoReplyText(text):
			parts, last = append(parts, text), text
		}
	}
	if len(parts) == 0 {
		return last
	}
	return strings.Join(parts, "\n\n")
}

// deliverToBot hands the owner's words to a Bot and does not wait for the answer.
func (w *runnerWorker) deliverToBot(ctx context.Context, f *orcaForwarder, taskID, key, resumeID string, route *runnerOrcaBotRoute, prompt string) (string, string, error) {
	chat, err := w.issuedBotChat(f, runnerSessions(w.fwd, key), route.BotID, resumeID)
	if err != nil {
		return "", "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, orcaAskDeliverTimeout)
	defer cancel()
	ask, err := f.askBot(callCtx, route.BotID, route.SessionTitle, chat, prompt)
	if err != nil {
		if ctx.Err() == nil && callCtx.Err() != nil && !orcaMaySubmitted(err) {
			err = &orcaTurnError{Code: orcaCodeUnavailable, Detail: "Orca 没有及时响应，本轮未发送"}
		}
		return "", "", err
	}
	ask.TaskID = taskID
	w.rememberAsk(ask)
	// The words are out. Without a session the owner only cannot quote this one.
	sessionID, err := w.registerProactiveBotChatSession(route.BotID, ask.Chat)
	if err != nil {
		w.logError("ask", "", "SESSION_PERSIST_FAILED", err)
	}
	return orcaAskDelivered, sessionID, nil
}

func orcaMaySubmitted(err error) bool {
	var turnErr *orcaTurnError
	return errors.As(err, &turnErr) && turnErr.Submitted
}

// askBotAndWait serves a task that ends with the Bot's answer.
func (w *runnerWorker) askBotAndWait(ctx context.Context, f *orcaForwarder, taskID, botID, title, chat, prompt string, emit func(agentProgress)) (string, string, error) {
	ctx, cancel := applyTimeout(ctx, f.timeout)
	defer cancel()
	ask, err := f.askBot(ctx, botID, title, chat, prompt)
	if err != nil {
		return "", "", err
	}
	ask.TaskID = taskID
	w.rememberAsk(ask)
	text, err := w.waitForBot(ctx, f, ask, emit)
	return text, ask.Chat, err
}

func (w *runnerWorker) waitForBot(ctx context.Context, f *orcaForwarder, ask orcaAsk, emit func(agentProgress)) (string, error) {
	settled := func() { w.updateAsk(ask.RequestID, func(a *orcaAsk) { a.DoneMs = runnerNow().UnixMilli() }) }
	// The answer loop must not send what this task returns.
	settled()
	var state orcaAskState
	phase, errs, empty := "", 0, 0
	for {
		next, err := f.checkAsk(ctx, ask, orcaAskMaxWait/3, 0)
		if ctx.Err() != nil {
			return "", orcaAskStopped(ctx, state)
		}
		if err != nil {
			if errs++; errs > orcaAskReadTries {
				return "", err
			}
		} else {
			state, errs = next, 0
		}
		if err == nil && state.Done {
			settled()
			if state.Failure != nil {
				return "", state.Failure
			}
			if state.Text != "" {
				return state.Text, nil
			}
			if empty++; empty > orcaAskReadTries {
				return "", &orcaTurnError{Code: orcaCodeReplyUnreadable, Submitted: true, Detail: "Orca Bot 已结束本轮，但没有留下回复，请在 Orca 中查看"}
			}
		}
		if now, text := orcaAskPhase(state); now != phase && emit != nil {
			emit(agentProgress{Kind: "orca_phase", Status: now, Text: text})
			phase = now
		}
		w.setWork(ask.TaskID, state.work(), state.Step)
		deadline, limited := ctx.Deadline()
		if limited && state.BlockedOn == "" && w.notifiesOwner() && time.Until(deadline) < orcaAskHandOffMargin {
			w.updateAsk(ask.RequestID, func(a *orcaAsk) { a.DoneMs = 0 })
			return "还在处理，有结果会直接发给你，不用再问。", nil
		}
		select {
		case <-ctx.Done():
			return "", orcaAskStopped(ctx, state)
		case <-time.After(orcaAskTick / 3):
		}
	}
}

func (s orcaAskState) work() string {
	switch {
	case s.Done:
		return runnerWorkDone
	case s.BlockedOn != "":
		return runnerWorkWaiting
	}
	return runnerWorkRunning
}

func orcaAskPhase(state orcaAskState) (phase, text string) {
	switch {
	case state.BlockedOn == "permission":
		return "waiting_permission", "请到 Orca 原会话确认授权，Bot 正在等待。"
	case state.BlockedOn != "":
		return "waiting_input", "Orca Bot 正在等待你在 Orca 原会话补充输入或回答问题。"
	case state.Queued:
		return "queued", "Orca 已接单，正在排队。"
	}
	return "running", "Orca Bot 正在处理本轮任务。"
}

func orcaAskStopped(ctx context.Context, state orcaAskState) error {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return &orcaTurnError{Code: orcaCodeWaitCancelled, Submitted: true, Detail: "已停止等待，但本轮任务已提交给 Orca Bot，本机可能仍在继续执行，请在 Orca 中确认或手动停止"}
	case state.BlockedOn == "permission":
		return &orcaTurnError{Code: orcaCodePermissionPending, Submitted: true, Detail: "Orca Bot 正在等待桌面确认授权，本轮结果待确认"}
	case state.BlockedOn != "":
		return &orcaTurnError{Code: orcaCodeResultUnknown, Submitted: true, Detail: "Orca Bot 正在等待你在 Orca 原会话处理，本轮结果待确认，未自动重发"}
	}
	return &orcaTurnError{Code: orcaCodeResultUnknown, Submitted: true, Detail: "等待 Orca Bot 最终回复超时，本轮结果待确认，未自动重发"}
}

// startOrcaAnswerLoop starts no Orca process while the owner waits for nothing.
func (w *runnerWorker) startOrcaAnswerLoop(ctx context.Context, f *orcaForwarder) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(orcaAskTick)
		defer ticker.Stop()
		loop := orcaAnswerLoop{next: map[string]time.Time{}, empty: map[string]int{}, said: map[string]int64{}}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.forwardBotAnswers(ctx, f, &loop)
			}
		}
	}()
}

type orcaAnswerLoop struct {
	next  map[string]time.Time // by request, when to look again
	empty map[string]int       // by request, how often its turn was over without words
	said  map[string]int64     // by chat and answer, when the owner got it
}

func (w *runnerWorker) forwardBotAnswers(ctx context.Context, f *orcaForwarder, loop *orcaAnswerLoop) {
	asks := w.recentAsks()
	for i, ask := range asks {
		if ctx.Err() != nil || !w.notifiesOwner() {
			return
		}
		now := runnerNow()
		if ask.DoneMs != 0 || now.Before(loop.next[ask.RequestID]) {
			continue
		}
		// Look often at first, then less and less.
		waited := now.Sub(time.UnixMilli(ask.SentMs))
		loop.next[ask.RequestID] = now.Add(min(max(waited/10, orcaAskTick), orcaAskMaxWait))
		later := 0
		for _, other := range asks[i+1:] {
			if other.Chat == ask.Chat && other.Text == ask.Text {
				later++
			}
		}
		state, err := f.checkAsk(ctx, ask, time.Second, later)
		if err != nil {
			continue // Orca may be closed; its history stays
		}
		w.setWork(ask.TaskID, state.work(), state.Step)
		if state.Done && state.Text == "" && state.Failure == nil {
			if loop.empty[ask.RequestID]++; loop.empty[ask.RequestID] <= orcaAskReadTries {
				loop.next[ask.RequestID] = now
				continue // the history can lag behind the turn
			}
		}
		if state.Done && state.Failure == nil && state.Text != "" {
			state.Text = f.withoutAskedItems(ctx, state.Text, ask.SentMs)
			state.Silent = state.Text == ""
		}
		if w.forwardBotAnswer(ctx, ask, state, loop) {
			delete(loop.next, ask.RequestID)
			delete(loop.empty, ask.RequestID)
		}
	}
}

// forwardBotAnswer reports whether the owner no longer waits for this one.
func (w *runnerWorker) forwardBotAnswer(ctx context.Context, ask orcaAsk, state orcaAskState, loop *orcaAnswerLoop) bool {
	eventID, text := "ask:"+ask.RequestID, state.Text
	switch {
	case !state.Done && (state.BlockedOn == "" || ask.Waiting):
		return false
	case !state.Done:
		eventID, text = eventID+":waiting", "它在电脑上等你确认，去 Orca 里点一下才会继续，这里回复没用。别的事照常交给它，不受影响。"
		if state.Question != "" {
			text = "**" + state.Question + "**\n\n" + text
		}
	case state.Failure != nil:
		text = strings.TrimSpace(text + "\n\n它这一轮没有正常结束，这条可能没做完，去 Orca 里看一下。")
	case text == "":
		text = "它看过了，没有留话。"
	}
	text = sanitizeOrcaNotifyMultiline(text, orcaNotifySummaryMaxRunes)
	nowMs := runnerNow().UnixMilli()
	// Messages that joined one turn have one answer.
	said := ask.Chat + "\n" + text
	repeated := state.Done && ask.SentMs < loop.said[said]
	if !repeated && !state.Silent && !w.tellOwner(ctx, ask, eventID, text, nowMs) {
		return false
	}
	if state.Done {
		maps.DeleteFunc(loop.said, func(_ string, atMs int64) bool { return atMs < nowMs-orcaAskMaxAge.Milliseconds() })
		loop.said[said] = nowMs
	}
	w.updateAsk(ask.RequestID, func(a *orcaAsk) {
		if a.Waiting = true; state.Done {
			a.DoneMs = nowMs
		}
	})
	return state.Done
}

var orcaItemLink = regexp.MustCompile(`\[([^\]\n]*)\]\(item:(\d+)\)`)

// withoutAskedItems leaves out the paragraphs that announce a question asked
// since then, because the owner gets that question as a card. Links to other items keep their words:
// only Orca can open them.
func (f *orcaForwarder) withoutAskedItems(ctx context.Context, text string, sinceMs int64) string {
	var kept []string
	for _, part := range strings.Split(text, "\n\n") {
		asked := slices.ContainsFunc(orcaItemLink.FindAllStringSubmatch(part, -1), func(link []string) bool {
			item, _, ok := f.showBotItem(ctx, link[2])
			if !ok || item.Updated < sinceMs {
				return false
			}
			_, waits := buildNeedsYouNotifyRequest("", runnerOrcaBotInfo{}, item, runnerNow().UnixMilli())
			return waits
		})
		if !asked {
			kept = append(kept, orcaItemLink.ReplaceAllString(part, "$1"))
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n\n"))
}

func (w *runnerWorker) tellOwner(ctx context.Context, ask orcaAsk, eventID, text string, nowMs int64) bool {
	meta, _ := json.Marshal(map[string]string{"source": "orca_bot_mail", "chatId": ask.Chat})
	req := runnerNotifyRequest{
		BindingID: w.binding.BindingID, EventID: eventID, Kind: runnerNotifyKindBotReport,
		BotID: ask.BotID, BotName: ask.BotName, Title: ask.Title, Summary: text, OccurredAtMs: nowMs, MetaJSON: string(meta),
	}
	if _, err := w.registerProactiveBotChatSession(ask.BotID, ask.Chat); err == nil {
		req.ChatID = ask.Chat
	}
	callCtx, cancel := context.WithTimeout(ctx, orcaNotifyRPCTimeout)
	defer cancel()
	_, err := w.client.NotifyOwner(callCtx, req)
	switch {
	case err == nil:
		return true
	case isRunnerNotifyToolUnsupportedErr(err):
		w.disableUnsupportedProactiveNotify()
	case isRunnerProactiveNotifyDisabledErr(err):
		w.setServerProactiveNotifyEnabled(false)
	case isRunnerNotifyPermanentDropErr(err):
		w.logError("ask", "", "NOTIFY_DROPPED", err)
		return true
	}
	w.logError("ask", "", "NOTIFY_FAILED", err)
	return false
}
