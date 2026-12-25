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
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	orcaNotifyLedgerVersion     = 1
	orcaNotifySummaryMaxRunes   = 3000 // what the server shows
	orcaNotifyTitleMaxRunes     = 140
	orcaNotifyChatTitleMaxRunes = 60
	orcaNotifyMaxPages          = 10
	orcaNotifyMaxOutbox         = 64
	orcaNotifyMaxSeenEvents     = 2048
	orcaNotifyMaxAttempts       = 12
)

var (
	errProactiveBotChatFenced = errors.New("orca bot chat is fenced")
	// Bots end some turns with a marker such as <!-- GOAL_COMPLETE -->. Orca hides
	// it, DingTalk would show it as text.
	orcaNotifyHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)

	orcaNotifyPollInterval = 30 * time.Second
	orcaNotifyCallTimeout  = 10 * time.Second
	orcaNotifyRPCTimeout   = 20 * time.Second
	orcaNotifyRetryBase    = 15 * time.Second
	orcaNotifyRetryMax     = 5 * time.Minute
	orcaNotifyMaxEventAge  = 7 * 24 * time.Hour
)

type orcaBotItemReplyRec struct {
	Label       string `json:"label"`
	Detail      string `json:"detail"`
	Recommended bool   `json:"recommended"`
}

type orcaBotItemDecisionRec struct {
	Question string                `json:"question"`
	Replies  []orcaBotItemReplyRec `json:"replies"`
	Multi    bool                  `json:"multi"`
}

// Kept just under the card limits enforced by the server, which falls back to
// Markdown when a card does not fit.
const (
	orcaChoiceTitleMaxRunes    = 80
	orcaChoiceHeadlineRunes    = 60
	orcaChoiceHeadlineMinRunes = 16
	orcaChoiceTextMaxBytes     = 480
	orcaChoiceContextMaxBytes  = 1900
	orcaChoiceOptionMaxRunes   = 100
)

type orcaNotifyChoicePayload struct {
	Tags        []string `json:"tags,omitempty"`
	Title       string   `json:"title"`
	Text        string   `json:"text,omitempty"`
	Context     string   `json:"context,omitempty"`
	Options     []string `json:"options"`
	Recommended *int     `json:"recommended,omitempty"`
}

type orcaBotItemQuestionRec struct {
	EventID      string                   `json:"eventId"`
	Text         string                   `json:"text"`
	Gist         string                   `json:"-"`
	RawGist      json.RawMessage          `json:"gist,omitempty"`
	Decisions    []orcaBotItemDecisionRec `json:"-"`
	RawDecisions json.RawMessage          `json:"decisions,omitempty"`
}

func (q *orcaBotItemQuestionRec) resolvedGist() string {
	if q.Gist != "" {
		return q.Gist
	}
	if len(q.RawGist) == 0 {
		return ""
	}
	var gist string
	if err := json.Unmarshal(q.RawGist, &gist); err != nil {
		return ""
	}
	return gist
}

func (q *orcaBotItemQuestionRec) resolvedDecisions() ([]orcaBotItemDecisionRec, bool) {
	if q == nil {
		return nil, false
	}
	if len(q.Decisions) > 0 {
		return q.Decisions, true
	}
	if len(q.RawDecisions) == 0 {
		return nil, false
	}
	var decisions []orcaBotItemDecisionRec
	if err := json.Unmarshal(q.RawDecisions, &decisions); err != nil {
		return nil, false
	}
	return decisions, true
}

type orcaBotItemRecord struct {
	UID      string `json:"uid"`
	Number   int    `json:"number"`
	Title    string `json:"title"`
	Desc     string `json:"description"`
	Status   string `json:"status"`
	Version  int    `json:"version"`
	LastEvID string `json:"lastEventId"`
	SnoozeMs *int64 `json:"snoozedUntil"`
	Updated  int64  `json:"updatedAt"`
	Chat     *struct {
		ID    string `json:"id"`
		Kind  string `json:"kind"`
		Title string `json:"title"`
		Gone  bool   `json:"gone"`
	} `json:"chat"`
	Question *orcaBotItemQuestionRec `json:"question"`
	Wait     *struct {
		Text string `json:"text"`
		At   int64  `json:"at"`
	} `json:"wait"`
}

type orcaBotItemEventRecord struct {
	Kind  string `json:"kind"`
	Actor *struct {
		Kind string `json:"kind"`
	} `json:"actor"`
	Data struct {
		To      string `json:"to"`
		Text    string `json:"text"`
		Answers string `json:"answers"` // event ID of the question
	} `json:"data"`
}

type orcaNotifyPendingItem struct {
	Request       runnerNotifyRequest `json:"request"`
	Attempts      int                 `json:"attempts"`
	NextAttemptMs int64               `json:"nextAttemptMs"`
}

type orcaNotifyLedgerState struct {
	Version      int                               `json:"version"`
	BaselineDone bool                              `json:"baselineDone"`
	SeenEvents   map[string]int64                  `json:"seenEvents,omitempty"`
	PausedBots   map[string]bool                   `json:"pausedBots,omitempty"`
	Pending      map[string]*orcaNotifyPendingItem `json:"pending,omitempty"`
	OpenCards    map[string]*orcaOpenCard          `json:"openCards,omitempty"`
}

func newOrcaNotifyLedgerState() *orcaNotifyLedgerState {
	return &orcaNotifyLedgerState{
		Version:    orcaNotifyLedgerVersion,
		SeenEvents: make(map[string]int64),
		PausedBots: make(map[string]bool),
		Pending:    make(map[string]*orcaNotifyPendingItem),
		OpenCards:  make(map[string]*orcaOpenCard),
	}
}

func (w *runnerWorker) proactiveNotifyLedgerPath() string {
	return filepath.Join(runnerConfigDir(), "runners", runnerScopeHash(w.binding.Profile+"\x00"+w.binding.BindingID), "orca-notify-state.json")
}

func loadOrcaNotifyLedger(path string) *orcaNotifyLedgerState {
	state := newOrcaNotifyLedgerState()
	raw, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	var loaded orcaNotifyLedgerState
	if err := json.Unmarshal(raw, &loaded); err != nil || loaded.Version != orcaNotifyLedgerVersion {
		return state
	}
	if loaded.SeenEvents == nil {
		loaded.SeenEvents = make(map[string]int64)
	}
	if loaded.PausedBots == nil {
		loaded.PausedBots = make(map[string]bool)
	}
	if loaded.Pending == nil {
		loaded.Pending = make(map[string]*orcaNotifyPendingItem)
	}
	if loaded.OpenCards == nil {
		loaded.OpenCards = make(map[string]*orcaOpenCard)
	}
	return &loaded
}

func pruneTimestampMap(m map[string]int64, limit int) map[string]int64 {
	if len(m) <= limit {
		return m
	}
	type tsEntry struct {
		id string
		ts int64
	}
	entries := make([]tsEntry, 0, len(m))
	for id, ts := range m {
		entries = append(entries, tsEntry{id: id, ts: ts})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].ts != entries[j].ts {
			return entries[i].ts > entries[j].ts
		}
		return entries[i].id < entries[j].id
	})
	trimmed := make(map[string]int64, limit)
	for _, e := range entries[:limit] {
		trimmed[e.id] = e.ts
	}
	return trimmed
}

func pruneOrcaNotifyLedger(state *orcaNotifyLedgerState) {
	if len(state.Pending) > orcaNotifyMaxOutbox {
		ids := make([]string, 0, len(state.Pending))
		for id := range state.Pending {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			ai, aj := state.Pending[ids[i]], state.Pending[ids[j]]
			if ai.Request.OccurredAtMs != aj.Request.OccurredAtMs {
				return ai.Request.OccurredAtMs > aj.Request.OccurredAtMs
			}
			return ids[i] < ids[j]
		})
		trimmed := make(map[string]*orcaNotifyPendingItem, orcaNotifyMaxOutbox)
		for _, id := range ids[:orcaNotifyMaxOutbox] {
			trimmed[id] = state.Pending[id]
		}
		if state.SeenEvents == nil {
			state.SeenEvents = make(map[string]int64)
		}
		nowMs := runnerNow().UnixMilli()
		for _, id := range ids[orcaNotifyMaxOutbox:] {
			ts := nowMs
			if item := state.Pending[id]; item != nil && item.Request.OccurredAtMs > ts {
				ts = item.Request.OccurredAtMs
			}
			state.SeenEvents[id] = ts
		}
		state.Pending = trimmed
	}
	state.SeenEvents = pruneTimestampMap(state.SeenEvents, orcaNotifyMaxSeenEvents)
}

func saveOrcaNotifyLedger(path string, state *orcaNotifyLedgerState) error {
	pruneOrcaNotifyLedger(state)
	return writeEmployeeJSON(path, state)
}

// registerProactiveBotChatSession durably records a verified local Orca Bot
// chat into w.issued before Runtime publishes a resumable quote anchor (P0-1).
// It never clears an existing "fenced" marker and fails closed if disk
// persistence fails so restarts cannot lose quote-to-resume continuity.
func (w *runnerWorker) registerProactiveBotChatSession(botID, chatID string) (string, error) {
	fullID := encodeOrcaBotSessionID(botID, chatID)
	if fullID == "" {
		return "", errors.New("invalid orca bot chat session id")
	}
	s := runnerSessions(w.fwd, "")
	if s.mu == nil {
		return "", errRunnerResumeStrictFailed
	}
	unlock := w.lockSessionUpdate(s)
	defer unlock()
	w.ensureIssuedLoadedLocked(s)
	normalizedChat := normalizeOrcaBotChatID(chatID)
	isDefaultBot := false
	if f, ok := w.fwd.(*orcaForwarder); ok && f.bot != "" && strings.TrimSpace(botID) == f.bot {
		isDefaultBot = true
	}
	if w.issued[fullID] == "fenced" || (isDefaultBot && w.issued[normalizedChat] == "fenced") {
		return "", errProactiveBotChatFenced
	}
	if w.issued[fullID] != "" {
		return fullID, nil
	}
	w.issued[fullID] = "1"
	addedPlain := false
	if isDefaultBot && w.issued[normalizedChat] == "" {
		w.issued[normalizedChat] = "1"
		addedPlain = true
	}
	if err := saveConvSessionMapStrict(s.issuedPath(), w.issued); err != nil {
		delete(w.issued, fullID)
		if addedPlain {
			delete(w.issued, normalizedChat)
		}
		return "", err
	}
	return fullID, nil
}

func (f *orcaForwarder) listBotNeedsYouItems(ctx context.Context, botID string) ([]orcaBotItemRecord, bool) {
	var all []orcaBotItemRecord
	seenCursors := make(map[string]bool)
	cursor := ""
	for page := 0; page < orcaNotifyMaxPages; page++ {
		args := []string{"bot", "item", "list", "--bot", botID, "--status", "needs-you", "--limit", "50"}
		if cursor != "" {
			args = append(args, "--cursor", cursor)
		}
		callCtx, cancel := context.WithTimeout(ctx, orcaNotifyCallTimeout)
		res := f.call(callCtx, args)
		cancel()
		if !res.parsed || !res.env.OK {
			return nil, false
		}
		var out struct {
			Items      []orcaBotItemRecord `json:"items"`
			NextCursor string              `json:"nextCursor"`
		}
		if err := json.Unmarshal(res.env.Result, &out); err != nil {
			return nil, false
		}
		all = append(all, out.Items...)
		next := strings.TrimSpace(out.NextCursor)
		if next == "" || seenCursors[next] {
			return all, true
		}
		seenCursors[next] = true
		cursor = next
	}
	return all, true
}

func isOrcaNoReplyText(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	cleaned := strings.Trim(trimmed, "`*\"'.。!！ \t\r\n")
	return strings.EqualFold(cleaned, "NO_REPLY")
}

func firstNonEmptyLine(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func truncateUTF8Bytes(raw string, maxBytes int) string {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return raw
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return strings.TrimSpace(raw[:cut])
}

func stripNeedsYouOptionBullet(line string) (string, bool) {
	trimmed := sanitizeOrcaBotText(line, 0)
	for _, prefix := range []string{"- ", "* ", "• "} {
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix)), true
		}
	}
	return "", false
}

func isDuplicateNeedsYouOptionLine(line string, replies []orcaBotItemReplyRec) bool {
	content, ok := stripNeedsYouOptionBullet(line)
	if !ok {
		return false
	}
	for _, reply := range replies {
		label := sanitizeOrcaBotText(reply.Label, 0)
		if label == "" || !strings.HasPrefix(content, label) {
			continue
		}
		rest := strings.TrimSpace(content[len(label):])
		for _, tag := range []string{"(recommended)", "(Recommended)", "（推荐）", "(推荐)"} {
			if strings.HasPrefix(rest, tag) {
				rest = strings.TrimSpace(strings.TrimPrefix(rest, tag))
				break
			}
		}
		if rest == "" {
			return true
		}
		afterSep := ""
		matchedSep := false
		for _, sep := range []string{":", "："} {
			if strings.HasPrefix(rest, sep) {
				afterSep = strings.TrimSpace(strings.TrimPrefix(rest, sep))
				matchedSep = true
				break
			}
		}
		if matchedSep && afterSep != "" && afterSep == sanitizeOrcaBotText(reply.Detail, 160) {
			return true
		}
	}
	return false
}

func extractNeedsYouChoiceContext(item orcaBotItemRecord, questionPrompt string, replies []orcaBotItemReplyRec) string {
	var body string
	if item.Question != nil {
		rawText := strings.ReplaceAll(strings.ReplaceAll(item.Question.Text, "\r\n", "\n"), "\r", "\n")
		normalizedPrompt := sanitizeOrcaBotText(questionPrompt, 0)
		lines := strings.Split(rawText, "\n")
		kept := make([]string, 0, len(lines))
		removedPrompt := false
		inOptionBlock := false
		for _, line := range lines {
			normalizedLine := sanitizeOrcaBotText(line, 0)
			if !removedPrompt && normalizedPrompt != "" && normalizedLine == normalizedPrompt {
				removedPrompt = true
				inOptionBlock = true
				continue
			}
			if inOptionBlock {
				if normalizedLine == "" {
					continue
				}
				if isDuplicateNeedsYouOptionLine(line, replies) {
					continue
				}
				inOptionBlock = false
			}
			kept = append(kept, line)
		}
		body = sanitizeOrcaNotifyMultiline(strings.Join(kept, "\n"), 0)
		if body == "" {
			body = sanitizeOrcaNotifyMultiline(item.Question.resolvedGist(), 0)
		}
	}
	if body == "" {
		body = sanitizeOrcaNotifyMultiline(item.Desc, 0)
	}
	var detailLines []string
	for i, reply := range replies {
		if detail := sanitizeOrcaBotText(reply.Detail, 160); detail != "" {
			label := sanitizeOrcaBotText(reply.Label, 40)
			detailLines = append(detailLines, fmt.Sprintf("%c. %s：%s", 'A'+i, label, detail))
		}
	}
	if len(detailLines) > 0 {
		detailBlock := strings.Join(detailLines, "\n")
		if body != "" {
			body = body + "\n\n" + detailBlock
		} else {
			body = detailBlock
		}
	}
	return strings.TrimSpace(body)
}

// splitLongQuestion cuts after the last punctuation mark that still fits a
// headline, or in the middle of a sentence when there is none.
func splitLongQuestion(question string) (string, string) {
	runes := []rune(question)
	cut := orcaChoiceHeadlineRunes
	for i := cut - 1; i >= orcaChoiceHeadlineMinRunes; i-- {
		if strings.ContainsRune("，。；：、！？,;:!?", runes[i]) {
			cut = i + 1
			break
		}
	}
	return strings.TrimSpace(string(runes[:cut])), strings.TrimSpace(string(runes[cut:]))
}

func fitChoiceContext(body string) string {
	if len(body) <= orcaChoiceContextMaxBytes {
		return body
	}
	const more = "…\n\n后面的在 Orca 里看。"
	return truncateUTF8Bytes(body, orcaChoiceContextMaxBytes-len(more)) + more
}

func buildNeedsYouChoicePayload(bot runnerOrcaBotInfo, item orcaBotItemRecord) *orcaNotifyChoicePayload {
	decisions, ok := item.Question.resolvedDecisions()
	if !ok || len(decisions) != 1 {
		return nil
	}
	dec := decisions[0]
	if dec.Multi || len(dec.Replies) < 2 || len(dec.Replies) > 6 {
		return nil
	}
	title := sanitizeOrcaBotText(dec.Question, 0)
	if title == "" || len(title) > orcaChoiceContextMaxBytes {
		return nil
	}
	options := make([]string, 0, len(dec.Replies))
	seen := make(map[string]struct{}, len(dec.Replies))
	var recommended *int
	for i, reply := range dec.Replies {
		label := sanitizeOrcaBotText(reply.Label, 0)
		if label == "" || utf8.RuneCountInString(label) > orcaChoiceOptionMaxRunes {
			return nil
		}
		if _, dup := seen[label]; dup {
			return nil
		}
		seen[label] = struct{}{}
		options = append(options, label)
		if reply.Recommended && recommended == nil {
			idx := i
			recommended = &idx
		}
	}
	botTag := "Orca"
	if name := sanitizeOrcaBotText(bot.Name, 16); name != "" {
		botTag = "Orca · " + name
	}
	tags := []string{botTag, "Needs you"}

	itemTitle := sanitizeOrcaBotText(item.Title, 120)
	subtitle := ""
	switch {
	case item.Number > 0 && itemTitle != "":
		subtitle = fmt.Sprintf("事项 #%d · %s", item.Number, itemTitle)
	case item.Number > 0:
		subtitle = fmt.Sprintf("事项 #%d", item.Number)
	default:
		subtitle = itemTitle
	}
	subtitle = truncateUTF8Bytes(subtitle, orcaChoiceTextMaxBytes)
	ctxBody := extractNeedsYouChoiceContext(item, dec.Question, dec.Replies)
	if utf8.RuneCountInString(title) > orcaChoiceTitleMaxRunes {
		// The answer sent back to the bot quotes only the title, so the title must
		// say which question it was. The body carries on where the title stops.
		question := title
		head, rest := splitLongQuestion(question)
		title = head + "…"
		if body := "…" + rest; len(body) <= orcaChoiceTextMaxBytes {
			ctxBody = strings.TrimSpace(subtitle + "\n\n" + ctxBody)
			subtitle = body
		} else {
			ctxBody = strings.TrimSpace(question + "\n\n" + subtitle + "\n\n" + ctxBody)
			subtitle = "问题较长，点“查看更多”看全文"
		}
	}
	ctxBody = fitChoiceContext(ctxBody)

	return &orcaNotifyChoicePayload{
		Tags:        tags,
		Title:       title,
		Text:        subtitle,
		Context:     ctxBody,
		Options:     options,
		Recommended: recommended,
	}
}

func buildNeedsYouNotifyRequest(bindingID string, bot runnerOrcaBotInfo, item orcaBotItemRecord, nowMs int64) (runnerNotifyRequest, bool) {
	uid := strings.TrimSpace(item.UID)
	status := strings.ToLower(strings.TrimSpace(item.Status))
	if uid == "" || strings.HasPrefix(uid, "-") || (status != "needs_you" && status != "needs-you") {
		return runnerNotifyRequest{}, false
	}
	if item.SnoozeMs != nil && *item.SnoozeMs > nowMs {
		return runnerNotifyRequest{}, false
	}
	marker := ""
	if item.Question != nil {
		marker = strings.TrimSpace(item.Question.EventID)
	}
	if marker == "" {
		marker = strings.TrimSpace(item.LastEvID)
	}
	if marker == "" {
		marker = fmt.Sprintf("v%d", item.Version)
	}
	eventID := fmt.Sprintf("item:%s:%s", uid, marker)

	rawItemTitle := sanitizeOrcaBotText(item.Title, orcaNotifyTitleMaxRunes)
	title := rawItemTitle
	if item.Number > 0 && title != "" {
		title = sanitizeOrcaBotText(fmt.Sprintf("#%d %s", item.Number, title), orcaNotifyTitleMaxRunes)
	}

	summary := ""
	if item.Question != nil {
		summary = sanitizeOrcaNotifyMultiline(item.Question.Text, orcaNotifySummaryMaxRunes)
	}
	if summary == "" && item.Wait != nil {
		summary = sanitizeOrcaNotifyMultiline(item.Wait.Text, orcaNotifySummaryMaxRunes)
	}
	if summary == "" {
		summary = sanitizeOrcaNotifyMultiline(item.Desc, orcaNotifySummaryMaxRunes)
	}
	if summary == "" {
		summary = title
	}
	if summary == "" {
		summary = "有事项需要你确认"
	}

	chatID := ""
	if item.Chat != nil && !item.Chat.Gone {
		chatID = normalizeOrcaBotChatID(item.Chat.ID)
	}
	occurredAt := item.Updated
	if occurredAt <= 0 {
		occurredAt = nowMs
	}
	var choice *orcaNotifyChoicePayload
	if chatID != "" {
		choice = buildNeedsYouChoicePayload(bot, item)
	}
	metaRaw, _ := json.Marshal(struct {
		Source     string                   `json:"source"`
		ItemUID    string                   `json:"itemUid"`
		ItemNumber int                      `json:"itemNumber,omitempty"`
		ItemTitle  string                   `json:"itemTitle,omitempty"`
		Choice     *orcaNotifyChoicePayload `json:"choice,omitempty"`
	}{
		Source:     "orca_bot_item",
		ItemUID:    uid,
		ItemNumber: item.Number,
		ItemTitle:  rawItemTitle,
		Choice:     choice,
	})
	return runnerNotifyRequest{
		BindingID:    bindingID,
		EventID:      eventID,
		Kind:         runnerNotifyKindNeedsYou,
		BotID:        bot.ID,
		BotName:      bot.Name,
		ChatID:       chatID,
		Title:        title,
		Summary:      summary,
		OccurredAtMs: occurredAt,
		MetaJSON:     string(metaRaw),
	}, true
}

func sanitizeOrcaNotifyMultiline(raw string, maxRunes int) string {
	cleaned := orcaNotifyHTMLComment.ReplaceAllString(raw, "")
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	cleaned = strings.ReplaceAll(cleaned, "\r", "\n")
	var stripped strings.Builder
	stripped.Grow(len(cleaned))
	for _, r := range cleaned {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			stripped.WriteRune(r)
		}
	}
	lines := strings.Split(stripped.String(), "\n")
	out := make([]string, 0, len(lines))
	blankCount := 0
	for _, line := range lines {
		rightTrimmed := strings.TrimRightFunc(line, unicode.IsSpace)
		if strings.TrimSpace(rightTrimmed) == "" {
			blankCount++
			if blankCount <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blankCount = 0
		out = append(out, rightTrimmed)
	}
	joined := strings.TrimSpace(strings.Join(out, "\n"))
	if maxRunes > 0 {
		joined = truncateRunes(joined, maxRunes)
	}
	return joined
}

// collectProactiveEvents returns the questions that wait for the owner, and
// nothing else: what a Bot has finished is its own to tell.
func (w *runnerWorker) collectProactiveEvents(ctx context.Context, f *orcaForwarder, ledger *orcaNotifyLedgerState, nowMs int64) (events []runnerNotifyRequest, unpausingBots map[string]bool, complete bool) {
	status, bots := f.listAllLocalBots(ctx)
	if status != "ready" {
		return nil, nil, false
	}
	known := make(map[string]bool, len(bots))
	unpausingBots = make(map[string]bool)
	seen := make(map[string]bool)
	complete = true
	for _, bot := range bots {
		known[bot.ID] = true
		if bot.Paused {
			ledger.PausedBots[bot.ID] = true
			continue
		}
		if ledger.PausedBots[bot.ID] {
			unpausingBots[bot.ID] = true
		}
		items, ok := f.listBotNeedsYouItems(ctx, bot.ID)
		if ctx.Err() != nil {
			return nil, nil, false
		}
		complete = complete && ok
		for _, item := range items {
			req, emit := buildNeedsYouNotifyRequest(w.binding.BindingID, bot, item, nowMs)
			if emit && !seen[req.EventID] {
				seen[req.EventID] = true
				events = append(events, req)
			}
		}
	}
	maps.DeleteFunc(ledger.PausedBots, func(id string, _ bool) bool { return !known[id] })
	return events, unpausingBots, complete
}

func isRunnerNotifyToolUnsupportedErr(err error) bool {
	if err == nil || isRunnerTerminalRPCError(err) {
		return false
	}
	// A structured runnerRPCError proves the MCP gateway found and dispatched
	// local_runner_notify; backend or rolling-deploy RPC errors (including HSF
	// METHOD_NOT_FOUND) must never permanently disable proactive notifications.
	var rpcErr *runnerRPCError
	if errors.As(err, &rpcErr) {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "tool not found") ||
		strings.Contains(lower, "unknown tool") ||
		strings.Contains(lower, "no such tool") ||
		strings.Contains(lower, "unsupported tool") ||
		strings.Contains(lower, fmt.Sprintf("tool %q not found", runnerToolNotify))
}

func isRunnerProactiveNotifyDisabledErr(err error) bool {
	code := runnerErrorCode(err)
	if code == runnerErrProactiveNotifyDisabled {
		return true
	}
	return code == runnerErrServiceDisabled && strings.Contains(strings.ToLower(err.Error()), "proactive notify is disabled")
}

func isRunnerNotifyPermanentDropErr(err error) bool {
	switch runnerErrorCode(err) {
	case runnerErrInvalidArgument, runnerErrOrgForbidden, runnerErrNotifyOutcomeUnknown, runnerErrNotifyDeliveryFailed:
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "outcome unknown")
}

func orcaNotifyRetryDelay(attempts int) time.Duration {
	delay := orcaNotifyRetryBase
	for i := 1; i < attempts && delay < orcaNotifyRetryMax; i++ {
		delay *= 2
	}
	if delay > orcaNotifyRetryMax {
		return orcaNotifyRetryMax
	}
	return delay
}

func proactiveNotifyChatOrderKey(req runnerNotifyRequest) string {
	chatID := strings.TrimSpace(req.ChatID)
	if chatID == "" {
		return ""
	}
	return strings.TrimSpace(req.BotID) + "\x00" + chatID
}

func (w *runnerWorker) persistOrcaNotifyLedger(ledgerPath string, ledger *orcaNotifyLedgerState) bool {
	if err := saveOrcaNotifyLedger(ledgerPath, ledger); err != nil {
		w.logError("notify", "", "LEDGER_SAVE_FAILED", err)
		return false
	}
	return true
}

func (w *runnerWorker) notifiesOwner() bool {
	return w.proactiveNotifyEnabled.Load() && w.botsEnabled.Load() && w.supportsOrcaProactiveNotify()
}

func (w *runnerWorker) runOrcaProactiveNotifyCycle(ctx context.Context, f *orcaForwarder, ledger *orcaNotifyLedgerState, ledgerPath string) {
	if !w.notifiesOwner() {
		return
	}
	nowMs := runnerNow().UnixMilli()
	pausedBefore := len(ledger.PausedBots)
	events, unpausingBots, complete := w.collectProactiveEvents(ctx, f, ledger, nowMs)
	if ctx.Err() != nil {
		return
	}
	if complete == w.notifyScanIncomplete {
		w.notifyScanIncomplete = !complete
		if !complete {
			w.logError("notify", "", "SCAN_INCOMPLETE", errors.New("an orca listing failed; retrying"))
		}
	}
	dirty := len(ledger.PausedBots) != pausedBefore
	if !ledger.BaselineDone {
		if !complete {
			return
		}
		for _, ev := range events {
			ledger.SeenEvents[ev.EventID] = nowMs
		}
		for botID := range unpausingBots {
			delete(ledger.PausedBots, botID)
		}
		ledger.BaselineDone = true
		if !w.persistOrcaNotifyLedger(ledgerPath, ledger) {
			ledger.BaselineDone = false
		}
		return
	}
	if len(unpausingBots) > 0 && complete {
		for _, ev := range events {
			if unpausingBots[ev.BotID] {
				ledger.SeenEvents[ev.EventID] = nowMs
			}
		}
		for botID := range unpausingBots {
			delete(ledger.PausedBots, botID)
		}
		dirty = true
	}

	activeEvents := make(map[string]bool, len(events))
	for _, ev := range events {
		activeEvents[ev.EventID] = true
		if unpausingBots[ev.BotID] {
			continue
		}
		if _, seen := ledger.SeenEvents[ev.EventID]; seen {
			// Refresh LRU recency in memory without forcing idle disk writes.
			ledger.SeenEvents[ev.EventID] = nowMs
			continue
		}
		if _, pending := ledger.Pending[ev.EventID]; pending {
			continue
		}
		ledger.Pending[ev.EventID] = &orcaNotifyPendingItem{Request: ev, NextAttemptMs: nowMs}
		dirty = true
	}
	if complete {
		if w.queueSettledCards(ctx, f, ledger, activeEvents, nowMs) {
			dirty = true
		}
		for id, item := range ledger.Pending {
			if (item == nil || item.Request.Kind != runnerNotifyKindNeedsYouSettled) && !activeEvents[id] {
				ledger.SeenEvents[id] = nowMs
				delete(ledger.Pending, id)
				dirty = true
			}
		}
	}
	if dirty {
		w.persistOrcaNotifyLedger(ledgerPath, ledger)
		dirty = false
	}

	pendingIDs := make([]string, 0, len(ledger.Pending))
	for id, item := range ledger.Pending {
		if item != nil {
			pendingIDs = append(pendingIDs, id)
		}
	}
	sort.Slice(pendingIDs, func(i, j int) bool {
		ai, aj := ledger.Pending[pendingIDs[i]], ledger.Pending[pendingIDs[j]]
		if ai.Request.OccurredAtMs != aj.Request.OccurredAtMs {
			return ai.Request.OccurredAtMs < aj.Request.OccurredAtMs
		}
		return pendingIDs[i] < pendingIDs[j]
	})

	blockedChats := make(map[string]bool)
	for _, id := range pendingIDs {
		if ctx.Err() != nil || !w.proactiveNotifyEnabled.Load() || !w.botsEnabled.Load() || !w.supportsOrcaProactiveNotify() {
			break
		}
		item := ledger.Pending[id]
		chatKey := proactiveNotifyChatOrderKey(item.Request)
		if chatKey != "" && blockedChats[chatKey] {
			continue
		}
		if item.NextAttemptMs > nowMs {
			if chatKey != "" {
				blockedChats[chatKey] = true
			}
			continue
		}
		if item.Request.ChatID != "" {
			if _, err := w.registerProactiveBotChatSession(item.Request.BotID, item.Request.ChatID); err != nil {
				if errors.Is(err, errProactiveBotChatFenced) || errors.Is(err, errRunnerResumeStrictFailed) {
					item.Request.ChatID = ""
					dirty = true
				} else {
					w.scheduleNotifyRetry(ledger, id, item, nowMs, "SESSION_PERSIST_FAILED", err)
					if chatKey != "" && ledger.Pending[id] != nil {
						blockedChats[chatKey] = true
					}
					dirty = true
					continue
				}
			}
		}

		callCtx, cancel := context.WithTimeout(ctx, orcaNotifyRPCTimeout)
		_, err := w.client.NotifyOwner(callCtx, item.Request)
		cancel()
		if err == nil {
			if sentAsChoiceCard(item.Request) {
				ledger.OpenCards[id] = &orcaOpenCard{BotID: item.Request.BotID, SentMs: nowMs}
			}
			ledger.SeenEvents[id] = nowMs
			delete(ledger.Pending, id)
			w.persistOrcaNotifyLedger(ledgerPath, ledger)
			dirty = false
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if isRunnerNotifyToolUnsupportedErr(err) {
			w.logError("notify", "", "NOTIFY_UNSUPPORTED", err)
			w.disableUnsupportedProactiveNotify()
			break
		}
		if isRunnerProactiveNotifyDisabledErr(err) {
			w.setServerProactiveNotifyEnabled(false)
			break
		}
		if isRunnerNotifyPermanentDropErr(err) {
			w.logError("notify", "", "NOTIFY_DROPPED", err)
			ledger.SeenEvents[id] = nowMs
			delete(ledger.Pending, id)
			w.persistOrcaNotifyLedger(ledgerPath, ledger)
			dirty = false
			continue
		}
		w.scheduleNotifyRetry(ledger, id, item, nowMs, "NOTIFY_RPC_FAILED", err)
		if chatKey != "" && ledger.Pending[id] != nil {
			blockedChats[chatKey] = true
		}
		dirty = true
	}

	if dirty {
		w.persistOrcaNotifyLedger(ledgerPath, ledger)
	}
}

func (w *runnerWorker) scheduleNotifyRetry(ledger *orcaNotifyLedgerState, id string, item *orcaNotifyPendingItem, nowMs int64, code string, err error) {
	w.logError("notify", "", code, err)
	// Without an answer from the server the event itself is not the problem, so
	// being offline must not use up its attempts.
	if runnerErrorCode(err) != "" || item.Attempts < orcaNotifyMaxAttempts/2 {
		item.Attempts++
	}
	// Someone still waits for these. They leave the queue once the item moves on.
	if item.Attempts >= orcaNotifyMaxAttempts && item.Request.Kind != runnerNotifyKindNeedsYou {
		w.logError("notify", "", "NOTIFY_DROPPED", err)
		ledger.SeenEvents[id] = nowMs
		delete(ledger.Pending, id)
		return
	}
	item.NextAttemptMs = nowMs + orcaNotifyRetryDelay(item.Attempts).Milliseconds()
}

func (w *runnerWorker) startOrcaProactiveNotifyLoop(ctx context.Context, f *orcaForwarder) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ledgerPath := w.proactiveNotifyLedgerPath()
		ledger := loadOrcaNotifyLedger(ledgerPath)
		period := orcaNotifyPollInterval
		if period <= 0 {
			period = 15 * time.Second
		}
		ticker := time.NewTicker(period)
		defer ticker.Stop()

		if w.proactiveNotifyEnabled.Load() {
			w.runOrcaProactiveNotifyCycle(ctx, f, ledger, ledgerPath)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.proactiveNotifyTrigger:
				w.runOrcaProactiveNotifyCycle(ctx, f, ledger, ledgerPath)
			case <-ticker.C:
				w.runOrcaProactiveNotifyCycle(ctx, f, ledger, ledgerPath)
			}
		}
	}()
}
