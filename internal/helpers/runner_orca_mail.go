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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Mail is the asynchronous way to a Bot: a task only delivers the owner's
// words, and whatever the Bot answers later reaches the owner as a notification.

const (
	runnerCapOrcaMail = "orca-mail"
	orcaMailDelivered = "delivered"
	orcaMailObjective = "DingTalk mail for local Orca Bots"
	orcaMailPageSize  = 50
	orcaMailReadTries = 3
	orcaMailLateTries = 5 // for mail older than orcaMailMaxAge
	orcaMailSentMax   = 100

	orcaMailNote = "\n\n（这是主人在钉钉单聊里发来的。用 `orca orchestration reply` 回这封信，主人在钉钉里就能看到，不用再另外发钉钉。要问主人什么也写在回信里，Orca 里弹出的提问主人在手机上看不到。回信是写给主人的，请用“你”称呼。）"
)

var (
	orcaMailDeliverTimeout = 8 * time.Second
	orcaMailPollInterval   = 5 * time.Second
	orcaMailQuietInterval  = 30 * time.Second // each read starts an Orca process
	orcaMailExpectWindow   = 10 * time.Minute
	orcaMailMaxAge         = 24 * time.Hour // the server recognizes a repeat this long
	orcaMailCoverWindow    = 30 * time.Second
	orcaMailRunPattern     = regexp.MustCompile(`^run_[A-Za-z0-9_-]+$`)
	orcaMailAboutPattern   = regexp.MustCompile(`your question (msg_[A-Za-z0-9]+)`)
)

// orcaMailState is what a restart must not forget. The answers themselves stay
// in the Orca Run.
type orcaMailState struct {
	RunID    string         `json:"runId"`
	Terminal string         `json:"terminal"`
	Sequence int64          `json:"sequence"`       // the last mail that was dealt with
	Sent     []orcaSentMail `json:"sent,omitempty"` // the latest ones
}

type orcaSentMail struct {
	ID      string `json:"id"`
	Session string `json:"session"` // the Bot session that took it
}

type orcaMail struct {
	mu       sync.Mutex
	state    *orcaMailState   // nil until read from disk
	bound    string           // the terminal known to hold the Run
	replied  map[string]int64 // chat → when its Bot last wrote to the owner
	expected time.Time        // until then an answer is likely, so look often
}

func (w *runnerWorker) orcaMailStatePath() string {
	return filepath.Join(filepath.Dir(w.proactiveNotifyLedgerPath()), "orca-mail-state.json")
}

func (w *runnerWorker) orcaMailState() orcaMailState {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	return w.orcaMailStateLocked()
}

func (w *runnerWorker) orcaMailStateLocked() orcaMailState {
	if w.mail.state == nil {
		w.mail.state = &orcaMailState{}
		if raw, err := os.ReadFile(w.orcaMailStatePath()); err == nil && json.Unmarshal(raw, w.mail.state) != nil {
			w.mail.state = &orcaMailState{}
		}
	}
	return *w.mail.state
}

func (w *runnerWorker) updateOrcaMailState(change func(*orcaMailState)) {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	next := w.orcaMailStateLocked()
	change(&next)
	w.mail.state = &next
	if err := writeEmployeeJSON(w.orcaMailStatePath(), next); err != nil {
		w.logError("mail", "", "STATE_SAVE_FAILED", err)
	}
}

func (w *runnerWorker) bindOrcaMail(terminal string) {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	w.mail.bound = terminal
}

func (w *runnerWorker) expectOrcaMail() {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	w.mail.expected = runnerNow().Add(orcaMailExpectWindow)
}

func (w *runnerWorker) expectsOrcaMail() bool {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	return runnerNow().Before(w.mail.expected)
}

// openOrcaMailbox returns the terminal that mail is sent from and the Run that
// receives the answers. Answers go to the Run its sender coordinates, so they
// outlive the terminal and a restart of Orca.
func (w *runnerWorker) openOrcaMailbox(ctx context.Context, f *orcaForwarder) (terminal, runID string, err error) {
	release, err := w.turns.acquire(ctx, "orca-mail")
	if err != nil {
		return "", "", err
	}
	defer release()

	state := w.orcaMailState()
	title := "dws-orca-mail-" + strings.TrimPrefix(f.mailboxTitle, "dws-orca-runner-")
	terminal, err = f.mailboxTerminal(ctx, title, state.Terminal)
	if terminal != "" && terminal != state.Terminal {
		w.updateOrcaMailState(func(s *orcaMailState) { s.Terminal = terminal })
	}
	if err != nil {
		return "", "", err
	}
	w.mail.mu.Lock()
	bound := w.mail.bound == terminal
	w.mail.mu.Unlock()
	if bound && state.RunID != "" {
		return terminal, state.RunID, nil
	}

	if state.RunID != "" {
		res := f.botTerminalCall(ctx, "orchestration", "run-use", "--id", state.RunID, "--from", terminal, "--full")
		if res.runErr == nil && res.env.OK {
			w.bindOrcaMail(terminal)
			return terminal, state.RunID, nil
		}
		if res.errorCode() != "run_not_found" {
			return "", "", &orcaTurnError{Code: f.unavailableOr(res, orcaCodeBotRefused), Detail: "无法打开 Orca 收件箱，本轮未发送"}
		}
	}
	res := f.botTerminalCall(ctx, "orchestration", "run-create", "--objective", orcaMailObjective, "--from", terminal, "--full")
	var created struct {
		Run struct {
			ID string `json:"id"`
		} `json:"run"`
	}
	if res.runErr != nil || !res.env.OK || json.Unmarshal(res.env.Result, &created) != nil || !orcaMailRunPattern.MatchString(created.Run.ID) {
		return "", "", &orcaTurnError{Code: f.unavailableOr(res, orcaCodeBotRefused), Detail: "无法新建 Orca 收件箱，本轮未发送"}
	}
	w.updateOrcaMailState(func(s *orcaMailState) { s.RunID, s.Sequence = created.Run.ID, 0 })
	w.bindOrcaMail(terminal)
	return terminal, created.Run.ID, nil
}

// deliverBotMail hands the owner's words to a Bot and does not wait for the
// answer. Nothing is sent twice: mail that may have arrived counts as unknown.
func (w *runnerWorker) deliverBotMail(ctx context.Context, f *orcaForwarder, key, resumeID string, route *runnerOrcaBotRoute, prompt string) (string, string, error) {
	chat, err := w.issuedBotChat(f, runnerSessions(w.fwd, key), route.BotID, resumeID)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, orcaMailDeliverTimeout)
	defer cancel()
	terminal, runID, err := w.openOrcaMailbox(ctx, f)
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.Canceled):
		return "", "", context.Canceled
	case ctx.Err() != nil:
		return "", "", &orcaTurnError{Code: orcaCodeUnavailable, Detail: "Orca 没有及时响应，本轮未发送"}
	default:
		return "", "", err
	}

	// No --run here. A Bot whose chat coordinates a Run of its own takes mail
	// under that Run, and Orca refuses any other (recipient_run_mismatch).
	args := []string{"orchestration", "send", "--to", "bot:" + route.BotID, "--from", terminal,
		"--type", "question", "--subject", runnerBotSubject(route.SessionTitle), "--body-file", "-", "--full"}
	if chat != "" {
		args = append(args, "--chat", chat) // the default is the Bot's Home
	} else if route.NewSession {
		args = append(args, "--chat", "new")
	}
	send := func() (orcaBotSendReceipt, error) {
		return readBotSendReceipt(f.callWithInput(ctx, args, strings.NewReader(prompt+orcaMailNote)), chat)
	}
	receipt, err := send()
	if chat != "" && errors.Is(err, errOrcaSessionMissing) && f.reopenBotChat(ctx, route.BotID, chat) {
		receipt, err = send()
	}
	if errors.Is(err, errOrcaSessionMissing) {
		return "", "", &orcaTurnError{Code: orcaCodeBotChatClosed, Detail: "原 Orca Bot 会话已关闭或不存在，本轮未发送"}
	}
	// The mail is on our Run, or on the Run that the Bot's own chat coordinates.
	misrouted := receipt.runID != runID && receipt.to != "run:"+receipt.runID
	if err == nil && (misrouted || chat != "" && receipt.session != "" && receipt.session != chat) {
		err = &orcaTurnError{Code: orcaCodeResultUnknown, Submitted: true, Detail: "Orca Bot 投递回执不一致，本轮结果待确认"}
	}
	if err != nil {
		w.bindOrcaMail("") // the Run may be gone; the next mail checks it
		return "", "", err
	}

	if receipt.session != "" {
		chat = receipt.session
	} else if chat == "" && !route.NewSession {
		chat, _ = f.resolveBotHomeChatID(ctx, route.BotID)
	}
	w.expectOrcaMail()
	// The mail is out. Without a session the owner only cannot quote this one.
	sessionID, err := w.registerProactiveBotChatSession(route.BotID, chat)
	if err != nil {
		w.logError("mail", "", "SESSION_PERSIST_FAILED", err)
	}
	w.updateOrcaMailState(func(s *orcaMailState) {
		s.Sent = append(s.Sent[max(0, len(s.Sent)-orcaMailSentMax+1):], orcaSentMail{ID: receipt.messageID, Session: sessionID})
	})
	return orcaMailDelivered, sessionID, nil
}

func (w *runnerWorker) startOrcaMailLoop(ctx context.Context, f *orcaForwarder) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(orcaMailPollInterval)
		defer ticker.Stop()
		var retry orcaMailRetry
		var read time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if w.expectsOrcaMail() || runnerNow().Sub(read) >= orcaMailQuietInterval {
					read = runnerNow()
					w.forwardOrcaMail(ctx, f, &retry)
				}
			}
		}
	}()
}

type orcaMailRetry struct {
	attempts int
	late     int // of these, how many since the mail is older than orcaMailMaxAge
	atMs     int64
}

// forwardOrcaMail passes on what Bots wrote since the last one, in order. It
// stops at a mail that cannot be passed on yet, so none is skipped or repeated.
func (w *runnerWorker) forwardOrcaMail(ctx context.Context, f *orcaForwarder, retry *orcaMailRetry) {
	state := w.orcaMailState()
	if state.RunID == "" || !w.notifiesOwner() || runnerNow().UnixMilli() < retry.atMs {
		return
	}
	for _, row := range f.readOrcaMailAfter(ctx, state.RunID, state.Sequence) {
		if err := w.forwardOrcaMailRow(ctx, f, row, retry.attempts); err != nil {
			if ctx.Err() != nil || !w.notifiesOwner() {
				return
			}
			// A computer that slept for days may read its mail before it is online.
			if runnerNow().Sub(row.createdAt()) >= orcaMailMaxAge {
				retry.late++
			}
			if retry.late <= orcaMailLateTries {
				retry.attempts++
				retry.atMs = runnerNow().Add(orcaNotifyRetryDelay(retry.attempts)).UnixMilli()
				w.logError("mail", "", "FORWARD_FAILED", err)
				return
			}
			w.logError("mail", "", "GAVE_UP", err)
		}
		*retry = orcaMailRetry{}
		w.expectOrcaMail() // a Bot often says "on it" first
		w.updateOrcaMailState(func(s *orcaMailState) {
			if s.RunID == state.RunID {
				s.Sequence = row.Sequence
			}
		})
	}
}

func (row orcaBotInboxRow) createdAt() time.Time {
	created, err := time.Parse(time.RFC3339, row.Created)
	if err != nil {
		return runnerNow()
	}
	return created
}

// readOrcaMailAfter returns the newer mail, oldest first. All Orca mailboxes
// share one sequence, so a gap in it means nothing.
func (f *orcaForwarder) readOrcaMailAfter(ctx context.Context, runID string, after int64) []orcaBotInboxRow {
	for limit := orcaMailPageSize; ; limit *= 4 {
		rows, ok := f.readBotInbox(ctx, "run:"+runID, limit)
		if !ok {
			return nil
		}
		slices.SortFunc(rows, func(a, b orcaBotInboxRow) int { return cmp.Compare(a.Sequence, b.Sequence) })
		if len(rows) >= limit && rows[0].Sequence > after {
			continue // the page does not reach back to what was read
		}
		return slices.DeleteFunc(rows, func(row orcaBotInboxRow) bool { return row.Sequence <= after })
	}
}

func (w *runnerWorker) forwardOrcaMailRow(ctx context.Context, f *orcaForwarder, row orcaBotInboxRow, attempts int) error {
	req, isReply, err := w.orcaMailNotification(ctx, f, row, attempts)
	if err != nil || req.Summary == "" {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, orcaNotifyRPCTimeout)
	defer cancel()
	_, err = w.client.NotifyOwner(callCtx, req)
	switch {
	case err == nil:
		if isReply {
			w.noteOrcaMailReply(req)
		}
	case isRunnerNotifyToolUnsupportedErr(err):
		w.logError("mail", "", "NOTIFY_UNSUPPORTED", err)
		w.disableUnsupportedProactiveNotify()
	case isRunnerProactiveNotifyDisabledErr(err):
		w.setServerProactiveNotifyEnabled(false)
	case isRunnerNotifyPermanentDropErr(err):
		w.logError("mail", "", "NOTIFY_DROPPED", err)
		return nil
	}
	return err
}

// orcaMailNotification turns one mail into a message for the owner. The summary
// is empty when the owner need not hear of it.
func (w *runnerWorker) orcaMailNotification(ctx context.Context, f *orcaForwarder, row orcaBotInboxRow, attempts int) (req runnerNotifyRequest, isReply bool, err error) {
	botID, chat := w.orcaMailSession(row)
	if row.Body == nil {
		return req, false, nil
	}
	var payload struct {
		BotAnswer *struct {
			From string `json:"from"`
		} `json:"botAnswer"`
	}
	_ = json.Unmarshal([]byte(row.Payload), &payload)
	text, botName := *row.Body, ""
	switch {
	case payload.BotAnswer != nil:
		botName, isReply = payload.BotAnswer.From, true
	case strings.Contains(text, "ended its turn without answering"):
		// The Bot may have answered in its chat only, or still answer by mail.
		text, isReply = "", true
		if chat == "" || row.ThreadID == "" {
			break
		}
		read, ok := f.readBotChatTurn(ctx, chat)
		if !ok && attempts < orcaMailReadTries {
			return req, false, errors.New("cannot read the Orca chat")
		}
		for _, turn := range read.Turns {
			if strings.Contains(turn.User, row.ThreadID) {
				text = turn.Assistant
			}
		}
	default:
		if text = orcaMailNotice(text); text == "" {
			w.logError("mail", "", "NOTICE_SKIPPED", errors.New(row.ID))
		}
	}
	text = sanitizeOrcaNotifyMultiline(text, orcaNotifySummaryMaxRunes)
	if isOrcaNoReplyText(text) {
		return req, false, nil
	}

	bot := f.orcaMailBot(ctx, botID, botName)
	meta, _ := json.Marshal(map[string]string{"source": "orca_bot_mail", "chatId": chat})
	req = runnerNotifyRequest{
		BindingID: w.binding.BindingID, EventID: "mail:" + row.ID, Kind: runnerNotifyKindBotReport,
		BotID: bot.ID, BotName: bot.Name,
		Title: sanitizeOrcaBotText(strings.TrimPrefix(row.Subject, "Re: "), orcaNotifyTitleMaxRunes), Summary: text,
		OccurredAtMs: row.createdAt().UnixMilli(), MetaJSON: string(meta),
	}
	if bot.ID == "" || chat == "" {
		return req, isReply, nil
	}
	switch _, err := w.registerProactiveBotChatSession(bot.ID, chat); {
	case err == nil:
		req.ChatID = chat
	case !errors.Is(err, errProactiveBotChatFenced) && !errors.Is(err, errRunnerResumeStrictFailed):
		return runnerNotifyRequest{}, false, err
	}
	return req, isReply, nil
}

// orcaMailNotice says in one line why a Bot does not answer. Orca's own words
// are English and written for another agent.
func orcaMailNotice(body string) string {
	code, _, final := classifyOrcaBotNotice(body)
	lower := strings.ToLower(body)
	switch {
	case strings.Contains(lower, "chat is waiting for its owner"):
		return "它在 Orca 里等你确认，你点过之后它才会接着做。"
	case strings.Contains(lower, "didn't hand your") && strings.Contains(lower, "retry card"):
		return "它的会话没启动起来，还没看到这条。去 Orca 里点一下重试，它才会收到。"
	case strings.Contains(lower, "didn't hand your"):
		return "它的会话没启动起来，还没看到这条，下次启动时会收到。"
	case strings.Contains(lower, "continues on its own when the limit resets"):
		return "它的用量到上限了，恢复后会自己接着做。"
	case !final:
		return ""
	case code == orcaCodeBotPaused:
		return "它被暂停了，这条还没做完。"
	case code == orcaCodeBotChatClosed:
		return "那个会话被关掉了，这条还没做完。"
	case strings.Contains(lower, "was deleted before"):
		return "它被删掉了，这条没做完。"
	case strings.Contains(lower, "removed your"):
		return "这条在 Orca 里被撤掉了，没做完。"
	case strings.Contains(lower, "turn failed"):
		return "它这一轮出错停下了，这条还没做完。"
	default:
		return "它没能做完这条。"
	}
}

// orcaMailSession returns the Bot and chat that a mail is from. Orca signs its
// own notices with the Bot's Run when the chat coordinates one, so those are
// found by the mail they are about.
func (w *runnerWorker) orcaMailSession(row orcaBotInboxRow) (botID, chatID string) {
	raw, fromChat := strings.CutPrefix(row.From, orcaSessionAddressPrefix)
	if chatID = normalizeOrcaBotChatID(raw); !fromChat || chatID == "" {
		about := row.ThreadID
		if about == "" && row.Body != nil { // a Bot waiting for its owner
			if found := orcaMailAboutPattern.FindStringSubmatch(*row.Body); found != nil {
				about = found[1]
			}
		}
		for _, mail := range w.orcaMailState().Sent {
			if mail.ID == about {
				botID, chatID, _ = parseOrcaBotSessionID(mail.Session)
			}
		}
		return botID, chatID
	}
	s := runnerSessions(w.fwd, "")
	if s.mu == nil {
		return "", chatID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w.ensureIssuedLoadedLocked(s)
	for id := range w.issued {
		if bot, chat, ok := parseOrcaBotSessionID(id); ok && chat == chatID {
			return bot, chatID
		}
	}
	return "", chatID
}

// orcaMailBot fills in the half of a Bot's identity that is missing.
func (f *orcaForwarder) orcaMailBot(ctx context.Context, id, name string) runnerOrcaBotInfo {
	bot := runnerOrcaBotInfo{ID: id, Name: sanitizeOrcaBotText(name, runnerOrcaBotNameMax)}
	if bot.ID != "" && bot.Name != "" {
		return bot
	}
	_, all := f.listAllLocalBots(ctx)
	matches := slices.DeleteFunc(all, func(b runnerOrcaBotInfo) bool {
		if id != "" {
			return b.ID != id
		}
		return bot.Name == "" || b.Name != bot.Name
	})
	if len(matches) == 1 {
		return matches[0]
	}
	return bot
}

func (w *runnerWorker) noteOrcaMailReply(req runnerNotifyRequest) {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	if w.mail.replied == nil {
		w.mail.replied = map[string]int64{}
	}
	w.mail.replied[req.ChatID] = req.OccurredAtMs
}

// dropMailedNotices leaves out "finished" messages about work whose result the
// owner just read in the Bot's own reply.
func (w *runnerWorker) dropMailedNotices(ledger *orcaNotifyLedgerState, nowMs int64) (dropped bool) {
	w.mail.mu.Lock()
	defer w.mail.mu.Unlock()
	for id, item := range ledger.Pending {
		if item == nil || item.Request.ChatID == "" || !isDoneItemNotifyRequest(item.Request) && !isChatTurnNotifyRequest(item.Request) {
			continue
		}
		replied, ok := w.mail.replied[item.Request.ChatID]
		if gap := time.Duration(item.Request.OccurredAtMs-replied) * time.Millisecond; ok && gap.Abs() <= orcaMailCoverWindow {
			ledger.SeenEvents[id] = nowMs
			delete(ledger.Pending, id)
			dropped = true
		}
	}
	return dropped
}
