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
	"fmt"
	"strings"
	"time"
)

// A snoozed item, or one of a paused bot, is not listed but still waits.
const orcaCardRecheck = time.Minute

// orcaOpenCard is a question that waits as a card in the owner's chat.
type orcaOpenCard struct {
	BotID   string `json:"botId"`
	SentMs  int64  `json:"sentMs"`
	checkMs int64
}

// sentAsChoiceCard reports whether the server could show the notice as a card.
func sentAsChoiceCard(req runnerNotifyRequest) bool {
	return req.Kind == runnerNotifyKindNeedsYou && req.ChatID != "" && strings.Contains(req.MetaJSON, `"choice":{`)
}

// showBotItem reads one item, by its uid or number, with its event log.
func (f *orcaForwarder) showBotItem(ctx context.Context, id string) (item orcaBotItemRecord, events []orcaBotItemEventRecord, ok bool) {
	ctx, cancel := context.WithTimeout(ctx, orcaNotifyCallTimeout)
	defer cancel()
	res := f.call(ctx, []string{"bot", "item", "show", id})
	var out struct {
		Item   orcaBotItemRecord        `json:"item"`
		Events []orcaBotItemEventRecord `json:"events"`
	}
	if !res.parsed || !res.env.OK || json.Unmarshal(res.env.Result, &out) != nil || (out.Item.UID != id && fmt.Sprint(out.Item.Number) != id) {
		return orcaBotItemRecord{}, nil, false
	}
	return out.Item, out.Events, true
}

// queueSettledCards tells the server about questions that no longer wait for the
// owner, so that their cards stop offering a choice. It reports whether the
// ledger changed.
func (w *runnerWorker) queueSettledCards(ctx context.Context, f *orcaForwarder, ledger *orcaNotifyLedgerState, active map[string]bool, nowMs int64) (changed bool) {
	for id, card := range ledger.OpenCards {
		if card == nil || nowMs-card.SentMs > orcaNotifyMaxEventAge.Milliseconds() {
			delete(ledger.OpenCards, id)
			changed = true
			continue
		}
		if active[id] || card.checkMs > nowMs {
			continue
		}
		card.checkMs = nowMs + orcaCardRecheck.Milliseconds()
		uid, question, _ := strings.Cut(strings.TrimPrefix(id, "item:"), ":")
		item, events, ok := f.showBotItem(ctx, uid)
		if !ok {
			continue
		}
		item.SnoozeMs = nil
		if now, waits := buildNeedsYouNotifyRequest("", runnerOrcaBotInfo{}, item, nowMs); waits && now.EventID == id {
			continue
		}
		answer := ""
		for _, ev := range events {
			if ev.Kind == "commented" && ev.Actor != nil && ev.Actor.Kind == "owner" && ev.Data.Answers == question {
				answer = sanitizeOrcaBotText(ev.Data.Text, orcaChoiceOptionMaxRunes)
			}
		}
		meta, _ := json.Marshal(map[string]string{"source": "orca_bot_item", "itemUid": uid, "answer": answer})
		ledger.Pending[id+":settled"] = &orcaNotifyPendingItem{NextAttemptMs: nowMs, Request: runnerNotifyRequest{
			BindingID: w.binding.BindingID, EventID: id, Kind: runnerNotifyKindNeedsYouSettled, BotID: card.BotID,
			Summary: "已在 Orca 里处理", OccurredAtMs: nowMs, MetaJSON: string(meta),
		}}
		delete(ledger.OpenCards, id)
		changed = true
	}
	return changed
}
