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
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCrossPlatformCoverageOwnerChat(t *testing.T) {
	const (
		noChat    = `{"chats":[{"id":"home","home":true,"title":"Home"}]}`
		worktrees = `{"worktrees":[{"hostId":"local","address":{"environment":"local","worktree":"id:1"}},{"hostId":"local","address":{"environment":"local","worktree":"id:2"}}]}`
	)
	list := func(result string) orcaStep { return orcaOK("bot chats --bot b1", result) }
	ps := orcaOK("worktree ps", worktrees)
	first := orcaFailure("terminal create --worktree id:1 --title 小钉", "worktree_not_found")
	second := orcaOK("terminal create --worktree id:2 --title 小钉", `{"terminal":{"handle":"term_1"}}`)
	closed := orcaOK("terminal close --terminal term_1 --tab", `{}`)
	made := orcaOK("orchestration send --to bot:b1 --from term_1 --chat new --type handoff --subject 小钉", `{"message":{"id":"m1","to_handle":"orca_session_id:new-1"}}`)

	t.Run("made once and kept", func(t *testing.T) {
		f := scriptedOrca(t, list(noChat), ps, first, second, made, closed)
		for range 2 {
			if chat, err := f.ownerChat(t.Context(), "b1"); err != nil || chat != "new-1" {
				t.Fatalf("chat = %q, %v", chat, err)
			}
		}
	})
	t.Run("Orca cannot make one", func(t *testing.T) {
		for _, steps := range [][]orcaStep{
			{ps, first, orcaFailure("terminal create", "runtime_timeout")},
			{ps, first, second, orcaFailure("orchestration send", "bot_not_found"), closed},
			{orcaOK("worktree ps", `{"worktrees":[]}`)},
		} {
			steps = append(append([]orcaStep{list(noChat)}, steps...), list(noChat))
			if chat, err := scriptedOrca(t, steps...).ownerChat(t.Context(), "b1"); err != nil || chat != "home" {
				t.Fatalf("chat = %q, %v", chat, err)
			}
		}
	})
	t.Run("closed by Orca", func(t *testing.T) {
		gone := orcaFailure("agent send --id orca_session_id:c1", "agent_unknown")
		unread := orcaFailure("agent read orca_session_id:c1", "agent_unknown")
		open := "bot chats open c1 --bot b1"
		f := scriptedOrca(t, orcaOK("bot list", orcaTestBots), list(orcaTestHome), unread, gone, orcaOK(open, `{}`), orcaSendStep("c1", "r1"),
			orcaOK("bot list", orcaTestBots), unread, gone, orcaFailure(open, "runtime_error"), orcaFailure("bot chats --bot b1", "runtime_error"), ps, first, second, made, closed, orcaSendStep("new-1", "r2"))
		for _, want := range []string{"c1", "new-1"} {
			if ask, err := f.askBot(t.Context(), "b1", "", "", "hi"); err != nil || ask.Chat != want {
				t.Fatalf("ask = %+v, %v", ask, err)
			}
		}
	})
	t.Run("a dialog blocks it", func(t *testing.T) {
		bots, blocked := orcaOK("bot list", orcaTestBots), orcaReadStep("c1", "", orcaSaidUser("q"), `{"kind":"question","text":"选哪个","pending":true}`)
		f := scriptedOrca(t, bots, list(orcaTestHome), orcaReadStep("c1", "", `{"kind":"question","text":"选哪个"}`), orcaSendStep("c1", "r1"),
			bots, blocked, ps, orcaFailure("terminal create", "runtime_timeout"), orcaSendStep("c1", "r2"),
			bots, blocked, ps, first, second, made, closed, orcaSendStep("new-1", "r3"),
			bots, orcaReadStep("new-1", ""), orcaSendStep("new-1", "r4"),
			bots, orcaSendStep("c1", "r5"))
		for i, tc := range []struct{ chat, want string }{{"", "c1"}, {"", "c1"}, {"c1", "new-1"}, {"", "new-1"}, {"c1", "c1"}} {
			if ask, err := f.askBot(t.Context(), "b1", "", tc.chat, "hi"); err != nil || ask.Chat != tc.want {
				t.Fatalf("%d: ask = %+v, %v", i, ask, err)
			}
		}
	})
}

func TestCrossPlatformCoverageStepOfABot(t *testing.T) {
	say := func(text string) orcaEntry { return orcaEntry{Kind: "message", Role: "assistant", Text: text} }
	user, tool := orcaEntry{Kind: "message", Role: "user", Text: "q"}, orcaEntry{Kind: "tool"}
	for want, entries := range map[string][]orcaEntry{
		"查磁盘":  {user, say("查磁盘"), tool, tool, say("结论在这")},
		"再看目录": {user, say("查磁盘"), tool, say("再看目录"), tool, say("NO_REPLY")},
		"":     {say("上一轮的"), tool, user, say("直接回答")},
	} {
		if got := (orcaHistory{Entries: entries}).step(); got != want {
			t.Errorf("step = %q, want %q", got, want)
		}
	}
	for raw, want := range map[string]string{
		"**查磁盘余量。** 然后看目录": "查磁盘余量", "\n- 先跑测试\n再说": "先跑测试", "": "", strings.Repeat("长", 50): strings.Repeat("长", 40) + "…",
	} {
		if got := runnerWorkStep(raw); got != want {
			t.Errorf("%q = %q", raw, got)
		}
	}
}

func TestCrossPlatformCoverageHeartbeatCarriesTheWork(t *testing.T) {
	r := newOrcaNotifyRig(t)
	r.w.botsRefresh = make(chan struct{}, 1)
	r.w.hbEvery, r.w.hbTicker = time.Hour, time.NewTicker(time.Hour)
	defer r.w.hbTicker.Stop()
	nudged := func() bool {
		select {
		case <-r.w.botsRefresh:
			return true
		default:
			return false
		}
	}
	beat := func() string {
		if err := r.w.sendHeartbeat(t.Context(), 1, nil, nil); err != nil {
			t.Fatal(err)
		}
		return r.client.hbReqs[len(r.client.hbReqs)-1].ExtJSON
	}
	if beat() != "" || r.w.hasWork() {
		t.Fatal("there is no work yet")
	}

	loop := newOrcaAnswerLoop()
	r.ask("查一下", "r1")
	running := orcaWaitStep("r1", `{"status":"timed_out","stage":"turn_running"}`)
	r.look(loop, running, orcaReadStep("c1", "working", orcaSaidUser("查一下"), orcaSaidBot("查周报。"), `{"kind":"tool"}`))
	if !nudged() || beat() != `{"work":[{"taskId":"t1","state":"running","step":"查周报"}]}` || !r.w.hasWork() {
		t.Fatalf("heartbeat = %+v", r.client.hbReqs)
	}
	// The same again is no news, and a new step shortly after waits its turn.
	r.w.setWork("t1", runnerWorkRunning, "")
	r.w.setWork("t1", runnerWorkRunning, "看草稿")
	if nudged() {
		t.Fatal("a step came too soon")
	}
	r.look(loop, orcaWaitStep("r1", `{"status":"timed_out","blockedOn":"question"}`), orcaReadStep("c1", "waiting"))
	if !nudged() || !strings.Contains(beat(), `"state":"waiting"`) {
		t.Fatal("the owner is needed")
	}
	r.look(loop, orcaWaitStep("r1", orcaTurnDone), orcaReadStep("c1", "done", orcaSaidBot("写完了")))
	if !nudged() || !strings.Contains(beat(), `"state":"done"`) || beat() != "" {
		t.Fatal("the end is told once")
	}

	// Only the newest work is kept, and nothing is told without a task.
	r.w.setWork("", runnerWorkRunning, "")
	r.w.setWork("gone", runnerWorkDone, "")
	for i := range runnerWorkMax + 1 {
		r.w.setWork(string(rune('a'+i)), runnerWorkRunning, "")
	}
	if _, sent := r.w.workPayload(""); len(sent) != runnerWorkMax || slices.ContainsFunc(sent, func(i runnerWork) bool { return i.TaskID == "a" }) {
		t.Fatalf("work = %+v", sent)
	}
}
