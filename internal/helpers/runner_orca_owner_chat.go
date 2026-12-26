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
	"os"
	"path/filepath"
	"strings"
)

// Messages from DingTalk share one chat per Bot. Its Home belongs to the person
// at the computer.

const (
	orcaOwnerChatTitle = "小钉"
	orcaOwnerChatIntro = "这是千问小钉专用的会话，主人从钉钉派来的活都会发到这里，以前聊的在 Home 会话里。现在什么都不用做，回“好”就行。"
)

// ownerChat returns that chat, and makes it when the Bot has none. An Orca that
// cannot make one takes the message in the Bot's Home.
func (f *orcaForwarder) ownerChat(ctx context.Context, botID string) (string, error) {
	f.ownerChatMu.Lock()
	defer f.ownerChatMu.Unlock()
	if f.ownerChats == nil {
		f.ownerChats = newOpencodeSessions("")
	}
	if chat := normalizeOrcaBotChatID(f.ownerChats.id(botID)); chat != "" {
		return chat, nil
	}
	chat := f.findOwnerChat(ctx, botID)
	if chat == "" {
		chat = f.createOwnerChat(ctx, botID)
	}
	if chat == "" {
		return f.resolveBotHomeChatID(ctx, botID)
	}
	f.ownerChats.set(botID, chat)
	return chat, nil
}

// freeOwnerChat leaves the owner's chat while a dialog is open in it. Only a
// person in Orca can close that, and until then the chat hears nothing else.
// The answer to the dialog still comes from the chat that was left.
func (f *orcaForwarder) freeOwnerChat(ctx context.Context, botID, chat string) string {
	f.ownerChatMu.Lock()
	defer f.ownerChatMu.Unlock()
	if f.ownerChats == nil || normalizeOrcaBotChatID(f.ownerChats.id(botID)) != chat {
		return chat
	}
	history, err := f.history(ctx, chat, true)
	if err != nil || len(history.Entries) == 0 || !history.Entries[len(history.Entries)-1].Pending {
		return chat
	}
	fresh := f.createOwnerChat(ctx, botID)
	if fresh == "" {
		return chat
	}
	f.ownerChats.set(botID, fresh)
	return fresh
}

// reopenOwnerChat brings back a chat that Orca has closed, or makes a new one.
func (f *orcaForwarder) reopenOwnerChat(ctx context.Context, botID, chat string) (string, error) {
	if res := f.botTerminalCall(ctx, "bot", "chats", "open", chat, "--bot", botID); res.runErr == nil && res.env.OK {
		return chat, nil
	}
	f.ownerChats.set(botID, "")
	return f.ownerChat(ctx, botID)
}

// findOwnerChat serves a node that lost its list, so that no second chat appears.
func (f *orcaForwarder) findOwnerChat(ctx context.Context, botID string) string {
	res := f.botTerminalCall(ctx, "bot", "chats", "--bot", botID)
	var out struct {
		Chats []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Closed bool   `json:"closed"`
		} `json:"chats"`
	}
	if res.runErr != nil || !res.env.OK || json.Unmarshal(res.env.Result, &out) != nil {
		return ""
	}
	for _, chat := range out.Chats {
		// Orca puts the sender before the title.
		if !chat.Closed && (chat.Title == orcaOwnerChatTitle || strings.HasSuffix(chat.Title, ": "+orcaOwnerChatTitle)) {
			return normalizeOrcaBotChatID(chat.ID)
		}
	}
	return ""
}

// createOwnerChat needs a terminal to send from. It exists only for this call.
func (f *orcaForwarder) createOwnerChat(ctx context.Context, botID string) string {
	worktrees, _ := f.botMailboxFallbackWorktrees(ctx, "")
	for _, worktree := range worktrees {
		terminal, retry := f.createShellOnWorktree(ctx, worktree, orcaOwnerChatTitle)
		if terminal == "" {
			if retry {
				continue
			}
			return ""
		}
		defer f.botTerminalCall(context.WithoutCancel(ctx), "terminal", "close", "--terminal", terminal, "--tab")
		_, chat, err := f.sendBotAs(ctx, botID, terminal, "new", "handoff", orcaOwnerChatTitle, orcaOwnerChatIntro)
		if err != nil {
			fmt.Fprintln(os.Stderr, "[runner] level=warn stage=orca_owner_chat code=CREATE_FAILED")
		}
		return chat
	}
	return ""
}

func orcaOwnerChatsPath(sessionPath string) string {
	if sessionPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(sessionPath), "orca-owner-chats.json")
}
