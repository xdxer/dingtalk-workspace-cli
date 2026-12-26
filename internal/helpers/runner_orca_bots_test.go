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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/event/transport"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

func TestCrossPlatformCoverageRunnerOrcaBotSessionIDCodec(t *testing.T) {
	encoded := encodeOrcaBotSessionID("weekly-report", "chat:chat_123")
	if encoded != "orca-bot:weekly-report:chat_123" {
		t.Fatalf("encoded = %q", encoded)
	}
	botID, chatID, ok := parseOrcaBotSessionID(encoded)
	if !ok || botID != "weekly-report" || chatID != "chat_123" {
		t.Fatalf("parsed = (%q, %q, %v)", botID, chatID, ok)
	}
	if _, _, ok := parseOrcaBotSessionID("562d8e9a-f7a1-4e36-844e-a1ba5f64052d"); ok {
		t.Fatal("plain chat UUID should not parse as bot session")
	}
	if _, _, ok := parseOrcaBotSessionID("orca-bot:weekly:new"); ok {
		t.Fatal("'new' should not parse as valid bot chat")
	}
	if _, _, ok := parseOrcaBotSessionID("orca-bot:bad/id:chat1"); ok {
		t.Fatal("invalid bot id should not parse")
	}
	if encodeOrcaBotSessionID("weekly", strings.Repeat("a", 120)) != "" {
		t.Fatal("oversized chat id should not encode")
	}
}

func TestCrossPlatformCoverageExtractRunnerOrcaBotRoute(t *testing.T) {
	t.Run("plain task unchanged", func(t *testing.T) {
		route, prompt, err := extractRunnerOrcaBotRoute(runnerClaimedTask{
			Instruction: "检查当前目录",
		})
		if err != nil || route != nil || prompt != "检查当前目录" {
			t.Fatalf("got (%+v, %q, %v)", route, prompt, err)
		}
	})

	t.Run("empty bot input has no route", func(t *testing.T) {
		for _, input := range []string{"", "{}", "null"} {
			task := runnerClaimedTask{Operation: runnerOpELOrcaBotV1, Instruction: "hello", InputJSON: input}
			if route, prompt, err := extractRunnerOrcaBotRoute(task); err != nil || route != nil || prompt != "hello" {
				t.Fatalf("input %q: route=%+v prompt=%q err=%v", input, route, prompt, err)
			}
		}
	})

	t.Run("route stripped cleanly", func(t *testing.T) {
		route, prompt, err := extractRunnerOrcaBotRoute(runnerClaimedTask{
			Operation:   runnerOpELOrcaBotV1,
			Instruction: "整理一下本周工作",
			InputJSON:   `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report","botName":"周报助手","sessionTitle":"本周工作整理"}}`,
		})
		if err != nil || route == nil {
			t.Fatalf("route=%+v err=%v", route, err)
		}
		if route.BotID != "weekly-report" || route.BotName != "周报助手" || route.SessionTitle != "本周工作整理" {
			t.Fatalf("unexpected route: %+v", route)
		}
		if prompt != "整理一下本周工作" {
			t.Fatalf("prompt polluted: %q", prompt)
		}
	})

	t.Run("extra user fields preserved without internal route", func(t *testing.T) {
		route, prompt, err := extractRunnerOrcaBotRoute(runnerClaimedTask{
			Operation:   runnerOpELOrcaBotV1,
			Instruction: "汇总数据",
			InputJSON:   `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly"},"range":"7d"}`,
		})
		if err != nil || route == nil || strings.Contains(prompt, "_xiaoding_route") || !strings.Contains(prompt, `"range":"7d"`) {
			t.Fatalf("route=%+v prompt=%q err=%v", route, prompt, err)
		}
	})

	t.Run("invalid route rejected fail-closed", func(t *testing.T) {
		_, _, err := extractRunnerOrcaBotRoute(runnerClaimedTask{
			Operation:   runnerOpELOrcaBotV1,
			Instruction: "hello",
			InputJSON:   `{"_xiaoding_route":{"kind":"orca_bot","botId":"../bad"}}`,
		})
		if err == nil {
			t.Fatal("expected error for invalid botId")
		}
	})
}

// fakeRunnerOrcaMultiBotScript faithfully mirrors Orca 1.4.308 real CLI
// contracts:
//   - `bot asks` ALWAYS refuses non-bot callers (`invalid_argument` when bots
//     are enabled, `bots_disabled` when disabled).
//   - `bot chats` (without --bot) calls assertEnabled() first (`bots_disabled`
//     when off, `invalid_argument` when on).
//   - `orchestration inbox` returns messages ordered by `sequence DESC` (newest first).
//   - `agent read` returns structured `state` + `entries` (`approval`/`question`
//     with `pending:true`, omitting `state` when pending or stopped non-success).
const fakeRunnerOrcaMultiBotScript = `#!/bin/sh
d="$ORCA_FAKE_DIR"
printf '%s\n' "$*" >> "$d/log"
cmd="$1 $2"
case "$cmd" in
"agent installed")
  echo '{"ok":true,"result":{"agents":[{"id":"codex","default":true}]}}';;
"agent launch")
  echo '{"ok":true,"result":{"outcome":{"kind":"structured","sessionId":"chat-uuid-1"}}}';;
"agent send")
  chat="${4#orca_session_id:}"
  if [ "$chat" = "chat-uuid-1" ]; then
    echo '{"ok":true,"result":{"status":"accepted","receipt":{"requestId":"chat-req-1","orcaSessionId":"chat-uuid-1"}}}'
    exit 0
  fi
  printf '%s' "$6" > "$d/last_prompt"
  echo '{"ok":true,"result":{"status":"accepted","receipt":{"requestId":"req-'"$chat"'","orcaSessionId":"'"$chat"'"}}}';;
"agent wait")
  echo '{"ok":true,"result":{"requestId":"'"$3"'","turn":"own","status":"done","outcome":"success"}}';;
"agent read")
  chat="${3#orca_session_id:}"
  if [ "$chat" = "chat-uuid-1" ]; then
    echo '{"ok":true,"result":{"orcaSessionId":"chat-uuid-1","kind":"chat","state":"done","limited":false,"entries":[{"kind":"message","role":"user","text":"hello chat"},{"kind":"message","role":"assistant","text":"chat reply"}]}}'
  else
    echo '{"ok":true,"result":{"orcaSessionId":"'"$chat"'","kind":"chat","state":"done","limited":true,"entries":[{"kind":"message","role":"assistant","text":"reply on '"$chat"'"}]}}'
  fi;;
"bot list")
  case "$ORCA_FAKE_MODE" in
  disabled)
    echo '{"ok":true,"result":{"bots":[],"unreachable":[]}}';;
  unavailable)
    echo '{"ok":false,"error":{"code":"runtime_unavailable","message":"offline"}}'; exit 1;;
  slow_discover)
    sleep 0.15
    echo '{"ok":true,"result":{"bots":[{"id":"weekly-report","name":"周报助手","specialty":"周报整理","agent":"codex","paused":false,"server":null}],"unreachable":[]}}';;
  many_bots)
    printf '{"ok":true,"result":{"bots":['
    i=1
    while [ "$i" -le 35 ]; do
      if [ "$i" -gt 1 ]; then printf ','; fi
      id=$(printf 'bot-%02d' "$i")
      printf '{"id":"%s","name":"助手%02d","specialty":"职责%02d","agent":"codex","paused":false,"server":null}' "$id" "$i" "$i"
      i=$((i + 1))
    done
    printf '],"unreachable":[]}}\n';;
  *)
    cat <<'JSON'
{"ok":true,"result":{"bots":[
  {"id":"remote-bot","name":"Remote","specialty":"Should be filtered","agent":"codex","paused":false,"server":{"name":"mac-mini","on":"mac-mini"}},
  {"id":"paused-bot","name":"暂停助手","specialty":"paused","agent":"codex","paused":true,"server":null},
  {"id":"weekly-report","name":"周报\n助手","specialty":"整理本周工作\n并分析风险","agent":"codex","paused":false,"server":null},
  {"id":"risk-bot","name":"风险分析","specialty":"做风险评估","agent":"claude","paused":false,"server":null}
],"unreachable":[]}}
JSON
    ;;
  esac;;
"bot asks")
  if [ "$ORCA_FAKE_MODE" = "disabled" ]; then
    echo '{"ok":false,"error":{"code":"bots_disabled","message":"Bots are turned off"}}'; exit 1
  fi
  echo '{"ok":false,"error":{"code":"invalid_argument","message":"Run this from the bot'\''s chat; a bot lists only its own asks."}}'; exit 1;;
"bot chats")
  if [ "$3" = "--bot" ]; then
    bot="$4"
    case "$ORCA_FAKE_MODE" in
    disabled)
      echo '{"ok":false,"error":{"code":"bots_disabled","message":"Bots are turned off"}}'; exit 1;;
    bot_home_missing)
      echo '{"ok":true,"result":{"chats":[]}}';;
    bot_home_closed)
      echo '{"ok":true,"result":{"chats":[{"id":"chat-w1","home":true,"closed":true}]}}';;
    bot_home_ambiguous)
      echo '{"ok":true,"result":{"chats":[{"id":"chat-w1","home":true,"closed":false},{"id":"chat-w2","home":true,"closed":false}]}}';;
    *)
      if [ "$bot" = "risk-bot" ]; then
        echo '{"ok":true,"result":{"chats":[{"id":"chat-r1","home":true,"closed":false}]}}'
      else
        echo '{"ok":true,"result":{"chats":[{"id":"chat-w1","home":true,"closed":false}]}}'
      fi;;
    esac
  else
    if [ "$ORCA_FAKE_MODE" = "disabled" ]; then
      echo '{"ok":false,"error":{"code":"bots_disabled","message":"Bots are turned off"}}'; exit 1
    fi
    echo '{"ok":false,"error":{"code":"invalid_argument","message":"Name the bot with --bot, or run this from the bot'\''s chat."}}'; exit 1
  fi;;
*)
  echo '{"ok":false,"error":{"code":"unknown_cmd","message":"unknown"}}'; exit 1;;
esac
`

type stubRunnerBridgeClient struct {
	mu                     sync.Mutex
	rejectBots             bool
	rejectRegister         error
	rejectClaimOps         bool
	orcaBotsEnabled        bool
	proactiveNotifyEnabled bool
	proactiveNotifyOmit    bool
	registerReqs           []runnerRegisterRequest
	hbReqs                 []runnerHeartbeatRequest
	hbErr                  error
	claimReqs              []runnerClaimRequest
	startReqs              []runnerStartRequest
	events                 []runnerEventRequest
	completes              []runnerCompleteRequest
	notifies               []runnerNotifyRequest
	notifyFn               func(runnerNotifyRequest) (runnerNotifyData, error)
}

func (c *stubRunnerBridgeClient) Register(_ context.Context, req runnerRegisterRequest) (runnerRegisterData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.registerReqs = append(c.registerReqs, req)
	if c.rejectRegister != nil && slices.Contains(req.Operations, runnerOpELOrcaBotV1) {
		return runnerRegisterData{}, c.rejectRegister
	}
	if c.rejectBots && req.BotsJSON != "" {
		return runnerRegisterData{}, &runnerRPCError{Tool: runnerToolRegister, Code: runnerErrInvalidArgument, Message: "unknown field botsJson"}
	}
	var notifyPtr *bool
	if !c.proactiveNotifyOmit {
		v := c.proactiveNotifyEnabled
		notifyPtr = &v
	}
	return runnerRegisterData{
		BindingID:                req.BindingID,
		State:                    "ready",
		HeartbeatIntervalSeconds: 25,
		OrcaBotsEnabled:          c.orcaBotsEnabled,
		ProactiveNotifyEnabled:   notifyPtr,
	}, nil
}

func (c *stubRunnerBridgeClient) Heartbeat(_ context.Context, req runnerHeartbeatRequest) (runnerHeartbeatData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hbReqs = append(c.hbReqs, req)
	if c.hbErr != nil {
		return runnerHeartbeatData{}, c.hbErr
	}
	if c.rejectBots && req.BotsJSON != "" {
		return runnerHeartbeatData{}, &runnerRPCError{Tool: runnerToolHeartbeat, Code: runnerErrInvalidArgument, Message: "unknown field botsJson"}
	}
	var notifyPtr *bool
	if !c.proactiveNotifyOmit {
		v := c.proactiveNotifyEnabled
		notifyPtr = &v
	}
	return runnerHeartbeatData{
		BindingID:              req.BindingID,
		Online:                 true,
		OrcaBotsEnabled:        c.orcaBotsEnabled,
		ProactiveNotifyEnabled: notifyPtr,
	}, nil
}

func (c *stubRunnerBridgeClient) List(_ context.Context, _ runnerListRequest) (runnerListData, error) {
	return runnerListData{}, nil
}

func (c *stubRunnerBridgeClient) Claim(_ context.Context, req runnerClaimRequest) (runnerClaimData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claimReqs = append(c.claimReqs, req)
	if c.rejectClaimOps && len(req.Operations) > 0 {
		return runnerClaimData{}, &runnerRPCError{Tool: runnerToolClaim, Code: runnerErrInvalidArgument, Message: "unknown field operations"}
	}
	return runnerClaimData{}, nil
}

func (c *stubRunnerBridgeClient) Start(_ context.Context, req runnerStartRequest) (runnerStartData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startReqs = append(c.startReqs, req)
	if c.rejectClaimOps && len(req.Operations) > 0 {
		return runnerStartData{}, &runnerRPCError{Tool: runnerToolStart, Code: runnerErrInvalidArgument, Message: "unknown field operations"}
	}
	return runnerStartData{TaskID: req.TaskID, State: "running"}, nil
}

func (c *stubRunnerBridgeClient) ReportEvent(_ context.Context, req runnerEventRequest) (runnerEventData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, req)
	return runnerEventData{TaskID: req.TaskID, AssignmentID: req.AssignmentID, Seq: req.Seq}, nil
}

func (c *stubRunnerBridgeClient) Complete(_ context.Context, req runnerCompleteRequest) (runnerCompleteData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completes = append(c.completes, req)
	return runnerCompleteData{TaskID: req.TaskID, AssignmentID: req.AssignmentID, State: req.Status}, nil
}

func (c *stubRunnerBridgeClient) Unregister(_ context.Context, req runnerUnregisterRequest) (runnerUnregisterData, error) {
	return runnerUnregisterData{BindingID: req.BindingID, State: "disabled"}, nil
}

func (c *stubRunnerBridgeClient) NotifyOwner(_ context.Context, req runnerNotifyRequest) (runnerNotifyData, error) {
	c.mu.Lock()
	c.notifies = append(c.notifies, req)
	fn := c.notifyFn
	c.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return runnerNotifyData{EventID: req.EventID, DeliveryState: "bridged", BridgeReady: req.ChatID != ""}, nil
}

func setupFakeRunnerOrcaWorker(t *testing.T, mode string) (*fakeOrca, *runnerWorker, *stubRunnerBridgeClient) {
	t.Helper()
	origRescan := orcaBotRescanInterval
	orcaBotRescanInterval = time.Hour
	t.Cleanup(func() {
		orcaBotRescanInterval = origRescan
	})

	clearChannelEnv(t)
	t.Setenv("DWS_ORCA_AGENT", "")
	t.Setenv("DWS_ORCA_BOT", "")
	t.Setenv("DWS_ORCA_TERMINAL", "")
	t.Setenv(orcaBotsLocalEnableEnv, "")
	o := newFakeOrca(t, mode)
	if err := os.WriteFile(o.bin, []byte(fakeRunnerOrcaMultiBotScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", o.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DWS_CONFIG_DIR", filepath.Join(o.dir, "dws-cfg"))

	binding := runnerBinding{
		BindingID:      "lr-test-orca-1",
		Name:           "orca1",
		Channel:        "orca",
		MaxConcurrency: 2,
		Profile:        "corp1:user1",
		Options: connectAgentOptions{
			WorkDir:            o.dir,
			OrcaAgent:          "codex",
			Memory:             true,
			PrivateDiagnostics: true,
		},
	}
	fwd, err := runnerNewForwarder(context.Background(), binding)
	if err != nil {
		t.Fatalf("runnerNewForwarder failed: %v", err)
	}
	client := &stubRunnerBridgeClient{orcaBotsEnabled: true}
	w := &runnerWorker{
		binding:         binding,
		client:          client,
		fwd:             fwd,
		sem:             make(chan struct{}, 2),
		wakeups:         make(chan runnerWakeup, 8),
		botsRefresh:     make(chan struct{}, 1),
		botsScanTrigger: make(chan struct{}, 1),
		fatal:           make(chan error, 4),
		deliveryCtx:     context.Background(),
	}
	w.botsEnabled.Store(true)
	return o, w, client
}

func TestCrossPlatformCoverageOrcaDiscoverLocalBotsAndTruncation(t *testing.T) {
	t.Run("filters remote and sanitizes local bots", func(t *testing.T) {
		o, w, _ := setupFakeRunnerOrcaWorker(t, "")
		f := w.fwd.(*orcaForwarder)
		snap := f.discoverLocalBots(context.Background())
		if snap.Status != "ready" || snap.TotalCount != 3 || snap.Truncated {
			t.Fatalf("snap = %+v", snap)
		}
		if len(snap.Bots) != 3 {
			t.Fatalf("expected 3 local bots (remote filtered), got %+v", snap.Bots)
		}
		var weekly runnerOrcaBotInfo
		for _, b := range snap.Bots {
			if b.ID == "remote-bot" {
				t.Fatal("remote bot must be filtered out")
			}
			if b.ID == "weekly-report" {
				weekly = b
			}
		}
		if weekly.Name != "周报 助手" || weekly.Specialty != "整理本周工作 并分析风险" || weekly.Paused {
			t.Fatalf("unexpected weekly bot: %+v", weekly)
		}
		if o.count("bot asks") != 0 {
			t.Fatalf("discovery must never call bot asks:\n%s", o.log())
		}
	})

	t.Run("distinguishes bots_disabled via bot chats (not bot asks)", func(t *testing.T) {
		o, w, _ := setupFakeRunnerOrcaWorker(t, "disabled")
		snap := w.fwd.(*orcaForwarder).discoverLocalBots(context.Background())
		if snap.Status != "disabled" || len(snap.Bots) != 0 {
			t.Fatalf("expected disabled, got %+v", snap)
		}
		if o.count("bot chats") == 0 || o.count("bot asks") != 0 {
			t.Fatalf("expected probe via bot chats and zero bot asks:\n%s", o.log())
		}
	})

	t.Run("unavailable when CLI fails", func(t *testing.T) {
		_, w, _ := setupFakeRunnerOrcaWorker(t, "unavailable")
		snap := w.fwd.(*orcaForwarder).discoverLocalBots(context.Background())
		if snap.Status != "unavailable" {
			t.Fatalf("expected unavailable, got %+v", snap)
		}
	})

	t.Run("truncated roster exposes totalCount and truncated without breaking local lookup by ID", func(t *testing.T) {
		_, w, _ := setupFakeRunnerOrcaWorker(t, "many_bots")
		f := w.fwd.(*orcaForwarder)
		snap := f.discoverLocalBots(context.Background())
		if snap.Status != "ready" || len(snap.Bots) != 32 || snap.TotalCount != 35 || !snap.Truncated {
			t.Fatalf("expected truncated 32/35 snapshot, got status=%s len=%d total=%d truncated=%v",
				snap.Status, len(snap.Bots), snap.TotalCount, snap.Truncated)
		}
		// Bot #35 is outside the 32-bot upload cap, yet local lookup by exact ID must succeed.
		info, err := f.lookupLocalBot(context.Background(), "bot-35")
		if err != nil || info.ID != "bot-35" {
			t.Fatalf("lookupLocalBot(bot-35) = (%+v, %v)", info, err)
		}
	})

	t.Run("16KiB marshal trim marks truncated=true", func(t *testing.T) {
		big := runnerOrcaBotsSnapshot{
			Status:     "ready",
			TotalCount: 45,
		}
		for i := 0; i < 45; i++ {
			big.Bots = append(big.Bots, runnerOrcaBotInfo{
				ID:        fmt.Sprintf("bot-%02d", i),
				Name:      strings.Repeat("名", 64),
				Specialty: strings.Repeat("责", 120),
			})
		}
		// 45 * (~472B after specialty trim) > 16KiB, forcing bot-level trimming.
		raw := marshalOrcaBotsSnapshot(big)
		if len(raw) == 0 || len(raw) > runnerMaxOrcaBotsBytes {
			t.Fatalf("marshaled len=%d", len(raw))
		}
		var decoded runnerOrcaBotsSnapshot
		if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
			t.Fatalf("unmarshal trimmed snapshot: %v", err)
		}
		if decoded.TotalCount != 45 || !decoded.Truncated || len(decoded.Bots) >= 45 {
			t.Fatalf("expected byte-trimmed truncated snapshot, got len=%d total=%d truncated=%v",
				len(decoded.Bots), decoded.TotalCount, decoded.Truncated)
		}
	})
}

func TestCrossPlatformCoverageRunnerOrcaMultiBotLifecycleAndUnifiedSessionSelection(t *testing.T) {
	o, w, client := setupFakeRunnerOrcaWorker(t, "")

	// 1. A plain Orca Chat task.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000001",
		AssignmentID: "asg_1",
		BindingID:    w.binding.BindingID,
		Operation:    runnerOpELTaskV1,
		SessionKey:   "dm-chat",
		Instruction:  "hello chat",
	})
	if len(client.completes) != 1 || client.completes[0].Status != "completed" || client.completes[0].OutputText != "chat reply" ||
		client.completes[0].Meta.ExternalSessionID != "chat-uuid-1" {
		t.Fatalf("chat complete = %+v", client.completes)
	}

	// 2. A Bot task goes to the Bot's Home (chat-w1) and returns a namespaced ID.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000002",
		AssignmentID: "asg_2",
		BindingID:    w.binding.BindingID,
		Operation:    runnerOpELOrcaBotV1,
		SessionKey:   "dm-bot-weekly",
		Instruction:  "整理一下本周工作",
		InputJSON:    `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report","botName":"周报助手","sessionTitle":"本周工作整理"}}`,
	})
	c2 := client.completes[1]
	if c2.Status != "completed" || c2.Meta.ExternalSessionID != "orca-bot:weekly-report:chat-w1" ||
		c2.OutputText != "reply on chat-w1" || c2.Meta.SessionTitle != "本周工作整理" {
		t.Fatalf("bot turn 1 complete = %+v", c2)
	}
	promptBytes, err := os.ReadFile(filepath.Join(o.dir, "last_prompt"))
	if err != nil || string(promptBytes) != "整理一下本周工作\n\n"+orcaAskNote {
		t.Fatalf("bot prompt polluted: %q, err=%v", string(promptBytes), err)
	}

	// 3. Follow-up on same bot with explicit ResumeSessionID reuses chat-w1.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:          "tsk_10000000000000000000000000000003",
		AssignmentID:    "asg_3",
		BindingID:       w.binding.BindingID,
		Operation:       runnerOpELOrcaBotV1,
		SessionKey:      "dm-bot-weekly",
		Instruction:     "补一下风险分析",
		ResumeSessionID: "orca-bot:weekly-report:chat-w1",
		ResumeStrict:    true,
		InputJSON:       `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report","botName":"周报助手"}}`,
	})
	c3 := client.completes[2]
	if c3.Status != "completed" || c3.Meta.ExternalSessionID != "orca-bot:weekly-report:chat-w1" {
		t.Fatalf("bot follow-up complete = %+v", c3)
	}

	// 4. An older server may ask for a new session. The Bot's own chat takes it.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000004",
		AssignmentID: "asg_4",
		BindingID:    w.binding.BindingID,
		Operation:    runnerOpELOrcaBotV1,
		SessionKey:   "dm-bot-weekly",
		Instruction:  "新开一个周报会话",
		InputJSON:    `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report","botName":"周报助手","newSession":true}}`,
	})
	c4 := client.completes[3]
	if c4.Status != "completed" || c4.Meta.ExternalSessionID != "orca-bot:weekly-report:chat-w1" {
		t.Fatalf("newSession complete = %+v", c4)
	}

	// 5. A second Bot has its own Home (chat-r1). No Bot turn opens a tab in Orca.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000005",
		AssignmentID: "asg_5",
		BindingID:    w.binding.BindingID,
		Operation:    runnerOpELOrcaBotV1,
		SessionKey:   "dm-bot-risk",
		Instruction:  "做个风险评估",
		InputJSON:    `{"_xiaoding_route":{"kind":"orca_bot","botId":"risk-bot","botName":"风险分析"}}`,
	})
	c5 := client.completes[4]
	if c5.Status != "completed" || c5.Meta.ExternalSessionID != "orca-bot:risk-bot:chat-r1" {
		t.Fatalf("second bot complete = %+v", c5)
	}
	if o.count("terminal ") != 0 {
		t.Fatalf("a Bot turn opened a tab:\n%s", o.log())
	}

	// 6. Cross-bot session mismatch, chat-with-bot-session, unissued session, and
	// el.orca_bot.v1 missing route are all rejected before any send.
	sendsBefore := o.count("agent send ")
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:          "tsk_10000000000000000000000000000006",
		AssignmentID:    "asg_6",
		BindingID:       w.binding.BindingID,
		Operation:       runnerOpELOrcaBotV1,
		SessionKey:      "dm-bot-risk",
		Instruction:     "串会话测试",
		ResumeSessionID: "orca-bot:weekly-report:chat-w1",
		InputJSON:       `{"_xiaoding_route":{"kind":"orca_bot","botId":"risk-bot"}}`,
	})
	if c := client.completes[5]; c.Status != "failed" || c.ErrorCode != "ORCA_BOT_SESSION_MISMATCH" {
		t.Fatalf("expected ORCA_BOT_SESSION_MISMATCH, got %+v", c)
	}

	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:          "tsk_10000000000000000000000000000007",
		AssignmentID:    "asg_7",
		BindingID:       w.binding.BindingID,
		Operation:       runnerOpELTaskV1,
		SessionKey:      "dm-chat",
		Instruction:     "chat with bot session",
		ResumeSessionID: "orca-bot:weekly-report:chat-w1",
	})
	if c := client.completes[6]; c.Status != "failed" || c.ErrorCode != "ORCA_BOT_SESSION_MISMATCH" {
		t.Fatalf("expected ORCA_BOT_SESSION_MISMATCH for chat, got %+v", c)
	}

	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:          "tsk_10000000000000000000000000000008",
		AssignmentID:    "asg_8",
		BindingID:       w.binding.BindingID,
		Operation:       runnerOpELOrcaBotV1,
		SessionKey:      "dm-bot-weekly",
		Instruction:     "forged resume",
		ResumeSessionID: "orca-bot:weekly-report:chat-forged",
		InputJSON:       `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report"}}`,
	})
	if c := client.completes[7]; c.Status != "failed" || c.ErrorCode != "RESUME_FAILED" {
		t.Fatalf("expected RESUME_FAILED, got %+v", c)
	}

	// el.orca_bot.v1 without _xiaoding_route must fail-closed, never run in plain Chat.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000009",
		AssignmentID: "asg_9",
		BindingID:    w.binding.BindingID,
		Operation:    runnerOpELOrcaBotV1,
		SessionKey:   "dm-bot-weekly",
		Instruction:  "missing route",
		InputJSON:    `{"range":"7d"}`,
	})
	if c := client.completes[8]; c.Status != "failed" || c.ErrorCode != "ORCA_BOT_REFUSED" {
		t.Fatalf("expected ORCA_BOT_REFUSED when el.orca_bot.v1 lacks route, got %+v", c)
	}

	// Unknown operation is rejected fail-closed.
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000010",
		AssignmentID: "asg_10",
		BindingID:    w.binding.BindingID,
		Operation:    "unknown.op.v9",
		SessionKey:   "dm-chat",
		Instruction:  "bad op",
	})
	if c := client.completes[9]; c.Status != "failed" || c.ErrorCode != "OPERATION_NOT_ALLOWED" {
		t.Fatalf("expected OPERATION_NOT_ALLOWED, got %+v", c)
	}

	// When server gate botsEnabled=false, Bot task is rejected before any send.
	w.botsEnabled.Store(false)
	w.executeTask(context.Background(), runnerClaimedTask{
		TaskID:       "tsk_10000000000000000000000000000011",
		AssignmentID: "asg_11",
		BindingID:    w.binding.BindingID,
		Operation:    runnerOpELOrcaBotV1,
		SessionKey:   "dm-bot-weekly",
		Instruction:  "gray off",
		InputJSON:    `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report"}}`,
	})
	if c := client.completes[10]; c.Status != "failed" || c.ErrorCode != "ORCA_BOTS_DISABLED" {
		t.Fatalf("expected ORCA_BOTS_DISABLED when botsEnabled=false, got %+v", c)
	}

	if o.count("agent send ") != sendsBefore {
		t.Fatalf("rejected turns must not reach Orca:\n%s", o.log())
	}
}

func TestCrossPlatformCoverageRunnerOrcaBotsAdmissionGateAsyncDiscoveryAndFallback(t *testing.T) {
	t.Run("gray off does not discover or upload local bots; dynamic flip enables async discovery without blocking heartbeat", func(t *testing.T) {
		o, w, client := setupFakeRunnerOrcaWorker(t, "slow_discover")
		client.orcaBotsEnabled = false
		w.botsEnabled.Store(false)

		ctx, cancel := context.WithCancel(context.Background())
		defer func() {
			cancel()
			w.wg.Wait()
		}()
		f := w.fwd.(*orcaForwarder)
		w.startOrcaBotsDiscoveryLoop(ctx, f)

		caps := runnerChannelCapabilities("orca")
		ops := runnerChannelOperations("orca")
		if !slices.Contains(caps, runnerCapOrcaBots) || !slices.Contains(ops, runnerOpELOrcaBotV1) {
			t.Fatalf("expected orca_bots cap and el.orca_bot.v1 op: caps=%v ops=%v", caps, ops)
		}

		// Gray OFF: heartbeat must stay fast and never invoke `orca bot list` or upload botsJson.
		if err := w.sendHeartbeat(ctx, 2, caps, ops); err != nil {
			t.Fatalf("heartbeat failed: %v", err)
		}
		time.Sleep(60 * time.Millisecond)
		if o.count("bot list") != 0 {
			t.Fatalf("gray OFF must never call `orca bot list`:\n%s", o.log())
		}
		if len(client.hbReqs) != 1 || client.hbReqs[0].BotsJSON != "" {
			t.Fatalf("gray OFF must not upload botsJson: %+v", client.hbReqs)
		}

		// Flip server gray ON dynamically: sendHeartbeat returns immediately (does NOT block
		// on slow_discover's 150ms sleep!), while background goroutine discovers and signals botsRefresh.
		client.mu.Lock()
		client.orcaBotsEnabled = true
		client.mu.Unlock()
		start := time.Now()
		if err := w.sendHeartbeat(ctx, 2, caps, ops); err != nil {
			t.Fatalf("heartbeat failed: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("sendHeartbeat blocked on bot discovery: took %v", elapsed)
		}
		select {
		case <-w.botsRefresh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for async bots discovery refresh:\n%s", o.log())
		}
		if err := w.sendHeartbeat(ctx, 2, caps, ops); err != nil {
			t.Fatalf("refresh heartbeat failed: %v", err)
		}
		if len(client.hbReqs) != 3 || !strings.Contains(client.hbReqs[2].BotsJSON, "weekly-report") {
			t.Fatalf("expected botsJson uploaded after async discovery: %+v", client.hbReqs)
		}

		// Flip server gray OFF again: cached payload clears immediately on next heartbeat.
		client.mu.Lock()
		client.orcaBotsEnabled = false
		client.mu.Unlock()
		if err := w.sendHeartbeat(ctx, 2, caps, ops); err != nil {
			t.Fatalf("disable heartbeat failed: %v", err)
		}
		if got := w.cachedBotsPayload(); got != "" {
			t.Fatalf("expected cachedBotsPayload cleared when server disables bots, got %q", got)
		}
	})

	t.Run("register falls back once only for unsupported Bot features", func(t *testing.T) {
		_, w, client := setupFakeRunnerOrcaWorker(t, "")
		req := runnerRegisterRequest{Channel: "orca", Operations: runnerChannelOperations("orca"), Capabilities: runnerChannelCapabilities("orca")}
		for _, err := range []error{
			errors.New("too many concurrent operations"),
			&runnerRPCError{Code: runnerErrInvalidArgument, Message: "too many concurrent operations"},
			&runnerRPCError{Code: runnerErrInvalidArgument, Message: "unknown field unrelated"},
			&runnerRPCError{Code: "RATE_LIMITED", Message: "unsupported operations: el.orca_bot.v1"},
		} {
			client.rejectRegister = err
			client.registerReqs = nil
			if _, got := w.register(t.Context(), req); !errors.Is(got, err) || len(client.registerReqs) != 1 || !w.botsEnabled.Load() {
				t.Fatalf("unexpected downgrade for %v: %v, %+v", err, got, client.registerReqs)
			}
		}
		client.registerReqs = nil
		client.rejectRegister = &runnerRPCError{Code: runnerErrInvalidArgument, Message: "unsupported operation el.orca_bot.v1"}
		if _, err := w.register(t.Context(), req); err != nil || len(client.registerReqs) != 2 || w.botsEnabled.Load() {
			t.Fatalf("register retry: %v, %+v", err, client.registerReqs)
		}
		if retry := client.registerReqs[1]; !slices.Equal(retry.Operations, []string{runnerOpELTaskV1}) || !slices.Equal(retry.Capabilities, []string{runnerCapCancel, runnerCapWork}) {
			t.Fatalf("unexpected legacy request: %+v", retry)
		}
		if !isRunnerExtraFieldUnsupportedErr(errors.New("unknown field operations")) ||
			!isRunnerExtraFieldUnsupportedErr(&runnerRPCError{Code: runnerErrInvalidArgument, Message: "invalid capability orca_bots"}) {
			t.Fatal("legacy schema errors should allow fallback")
		}
	})

	t.Run("legacy gateway rejecting botsJson on heartbeat falls back cleanly", func(t *testing.T) {
		_, w, client := setupFakeRunnerOrcaWorker(t, "")
		client.rejectBots = true
		w.botsMu.Lock()
		w.botsPayload = `{"status":"ready","bots":[{"id":"weekly-report","name":"周报助手"}]}`
		w.botsMu.Unlock()

		caps := runnerChannelCapabilities("orca")
		ops := runnerChannelOperations("orca")
		if err := w.sendHeartbeat(context.Background(), 2, caps, ops); err != nil {
			t.Fatalf("fallback heartbeat failed: %v", err)
		}
		if len(client.hbReqs) != 2 || client.hbReqs[1].BotsJSON != "" ||
			slices.Contains(client.hbReqs[1].Capabilities, runnerCapOrcaBots) ||
			slices.Contains(client.hbReqs[1].Operations, runnerOpELOrcaBotV1) {
			t.Fatalf("unexpected fallback heartbeat sequence: %+v", client.hbReqs)
		}
		if got := w.cachedBotsPayload(); got != "" {
			t.Fatalf("expected empty cachedBotsPayload after fallback, got %q", got)
		}
		if isRunnerBotsJSONUnsupportedErr(errors.New("unrelated network timeout")) {
			t.Fatal("unrelated error should not trigger fallback")
		}
	})

	t.Run("claim and start omit operations while bots disabled, send proof once enabled, and fall back cleanly on legacy gateway", func(t *testing.T) {
		_, wOff, clientOff := setupFakeRunnerOrcaWorker(t, "")
		clientOff.orcaBotsEnabled = false
		wOff.setServerBotsEnabled(false)
		if err := wOff.handleWakeup(context.Background(), runnerWakeup{ExpectedTaskID: "tsk_10000000000000000000000000000095"}); err != nil {
			t.Fatalf("handleWakeup with bots disabled failed: %v", err)
		}
		if len(clientOff.claimReqs) != 1 || len(clientOff.claimReqs[0].Operations) != 0 {
			t.Fatalf("expected claim to omit operations while bots disabled, got %+v", clientOff.claimReqs)
		}
		wOff.executeTask(context.Background(), runnerClaimedTask{
			TaskID:       "tsk_10000000000000000000000000000094",
			AssignmentID: "asg_cap_off",
			BindingID:    wOff.binding.BindingID,
			Operation:    runnerOpELTaskV1,
			SessionKey:   "dm-chat",
			Instruction:  "hello chat",
		})
		if len(clientOff.startReqs) != 1 || len(clientOff.startReqs[0].Operations) != 0 {
			t.Fatalf("expected start to omit operations while bots disabled, got %+v", clientOff.startReqs)
		}

		_, w, client := setupFakeRunnerOrcaWorker(t, "")
		w.setServerBotsEnabled(true)
		if err := w.handleWakeup(context.Background(), runnerWakeup{ExpectedTaskID: "tsk_10000000000000000000000000000099"}); err != nil {
			t.Fatalf("handleWakeup failed: %v", err)
		}
		if len(client.claimReqs) != 1 || !slices.Contains(client.claimReqs[0].Operations, runnerOpELOrcaBotV1) {
			t.Fatalf("expected el.orca_bot.v1 in claim operations proof, got %+v", client.claimReqs)
		}
		w.executeTask(context.Background(), runnerClaimedTask{
			TaskID:       "tsk_10000000000000000000000000000098",
			AssignmentID: "asg_cap_1",
			BindingID:    w.binding.BindingID,
			Operation:    runnerOpELTaskV1,
			SessionKey:   "dm-chat",
			Instruction:  "hello chat",
		})
		if len(client.startReqs) != 1 || !slices.Contains(client.startReqs[0].Operations, runnerOpELOrcaBotV1) {
			t.Fatalf("expected el.orca_bot.v1 in start operations proof, got %+v", client.startReqs)
		}

		assertLegacyHeartbeats := func(w *runnerWorker, client *stubRunnerBridgeClient) {
			t.Helper()
			defer w.wg.Wait()
			for i := 0; i < 2; i++ {
				if err := w.sendHeartbeat(context.Background(), 2, runnerChannelCapabilities("orca"), runnerChannelOperations("orca")); err != nil {
					t.Fatal(err)
				}
				hb := client.hbReqs[i]
				if w.botsEnabled.Load() || len(w.botsScanTrigger) != 0 || len(w.claimOperations()) != 0 ||
					hb.BotsJSON != "" || slices.Contains(hb.Capabilities, runnerCapOrcaBots) ||
					slices.Contains(hb.Operations, runnerOpELOrcaBotV1) || !slices.Contains(hb.Operations, runnerOpELTaskV1) {
					t.Fatalf("heartbeat after gateway fallback restored Bots or broke Chat: %+v", hb)
				}
			}
		}

		_, wLegacy, clientLegacy := setupFakeRunnerOrcaWorker(t, "")
		wLegacy.setServerBotsEnabled(true)
		clientLegacy.rejectClaimOps = true
		if err := wLegacy.handleWakeup(context.Background(), runnerWakeup{ExpectedTaskID: "tsk_10000000000000000000000000000097"}); err != nil {
			t.Fatalf("legacy claim fallback failed: %v", err)
		}
		if len(clientLegacy.claimReqs) != 2 || len(clientLegacy.claimReqs[1].Operations) != 0 {
			t.Fatalf("expected claim fallback without operations, got %+v", clientLegacy.claimReqs)
		}
		assertLegacyHeartbeats(wLegacy, clientLegacy)

		_, wStart, clientStart := setupFakeRunnerOrcaWorker(t, "")
		wStart.setServerBotsEnabled(true)
		clientStart.rejectClaimOps = true
		wStart.executeTask(context.Background(), runnerClaimedTask{
			TaskID: "tsk_10000000000000000000000000000096", AssignmentID: "asg_legacy",
			BindingID: wStart.binding.BindingID, Operation: runnerOpELTaskV1, Instruction: "hello chat",
		})
		if len(clientStart.startReqs) != 2 || len(clientStart.startReqs[1].Operations) != 0 ||
			len(clientStart.completes) != 1 || clientStart.completes[0].Status != "completed" {
			t.Fatalf("ordinary Chat failed after start fallback: %+v, %+v", clientStart.startReqs, clientStart.completes)
		}
		assertLegacyHeartbeats(wStart, clientStart)
	})
}

func TestCrossPlatformCoverageRunnerOrcaDefaultMainBotHomeAndMultiBotConvergence(t *testing.T) {
	t.Run("chooseDefaultOrcaBot selects sole active bot, matches by id or name, and rejects ambiguity or paused", func(t *testing.T) {
		sole := []runnerOrcaBotInfo{
			{ID: "paused-bot", Name: "暂停", Paused: true},
			{ID: "codex-bot", Name: "Codex Bot", Paused: false},
		}
		got, err := chooseDefaultOrcaBot(sole, "")
		if err != nil || got.ID != "codex-bot" {
			t.Fatalf("sole active bot failed: got=%+v err=%v", got, err)
		}
		multi := append(sole, runnerOrcaBotInfo{ID: "handoff-bot", Name: "交班小助手", Paused: false})
		if _, err := chooseDefaultOrcaBot(multi, ""); err == nil || !strings.Contains(err.Error(), "--orca-bot") {
			t.Fatalf("multiple active bots must require --orca-bot, got err=%v", err)
		}
		byName, err := chooseDefaultOrcaBot(multi, "codex bot")
		if err != nil || byName.ID != "codex-bot" {
			t.Fatalf("case-insensitive name match failed: got=%+v err=%v", byName, err)
		}
		byID, err := chooseDefaultOrcaBot(multi, "handoff-bot")
		if err != nil || byID.ID != "handoff-bot" {
			t.Fatalf("ID match failed: got=%+v err=%v", byID, err)
		}
		if _, err := chooseDefaultOrcaBot(multi, "paused-bot"); err == nil || !strings.Contains(err.Error(), "已暂停") {
			t.Fatalf("paused selector must fail, got err=%v", err)
		}
		if _, err := chooseDefaultOrcaBot(nil, ""); err == nil {
			t.Fatal("empty bot list must fail")
		}
	})

	t.Run("default main Bot node reuses Home on plain el.task.v1, supports explicit new chat, reports defaultBotId, and delegates other Bots", func(t *testing.T) {
		o, w, client := setupFakeRunnerOrcaWorker(t, "")
		f := w.fwd.(*orcaForwarder)
		f.bot = "weekly-report"

		// Snapshot reports defaultBotId alongside full local roster.
		snap := f.discoverLocalBots(context.Background())
		if snap.Status != "ready" || snap.DefaultBotID != "weekly-report" || snap.TotalCount != 3 {
			t.Fatalf("unexpected default-bot snapshot: %+v", snap)
		}

		// Even with server botsEnabled=false (legacy Runtime / gray off), plain el.task.v1 hits default Bot Home.
		w.botsEnabled.Store(false)
		w.executeTask(context.Background(), runnerClaimedTask{
			TaskID:       "tsk_70000000000000000000000000000001",
			AssignmentID: "asg_def_1",
			BindingID:    w.binding.BindingID,
			Operation:    runnerOpELTaskV1,
			SessionKey:   "dm-default",
			Instruction:  "帮我创建一个交班小助手",
		})
		if len(client.completes) != 1 || client.completes[0].Status != "completed" ||
			client.completes[0].Meta.ExternalSessionID != "chat-w1" ||
			client.completes[0].OutputText != "reply on chat-w1" {
			t.Fatalf("default Bot first plain turn failed: %+v", client.completes)
		}

		// Turn 2: Runtime passes back plain chat-w1 -> strictly resumes Home chat-w1.
		w.executeTask(context.Background(), runnerClaimedTask{
			TaskID:          "tsk_70000000000000000000000000000002",
			AssignmentID:    "asg_def_2",
			BindingID:       w.binding.BindingID,
			Operation:       runnerOpELTaskV1,
			SessionKey:      "dm-default",
			Instruction:     "继续刚才的交班清单",
			ResumeSessionID: "chat-w1",
			ResumeStrict:    true,
		})
		if len(client.completes) != 2 || client.completes[1].Status != "completed" ||
			client.completes[1].Meta.ExternalSessionID != "chat-w1" {
			t.Fatalf("default Bot plain resume failed: %+v", client.completes[1])
		}

		// Turn 3: a server that asks for a new session gets the Home chat too.
		w.executeTask(context.Background(), runnerClaimedTask{
			TaskID:       "tsk_70000000000000000000000000000003",
			AssignmentID: "asg_def_3",
			BindingID:    w.binding.BindingID,
			Operation:    runnerOpELTaskV1,
			SessionKey:   "dm-default",
			Instruction:  "新开一个会话",
		})
		if len(client.completes) != 3 || client.completes[2].Status != "completed" ||
			client.completes[2].Meta.ExternalSessionID != "chat-w1" {
			t.Fatalf("default Bot explicit new chat failed: %+v\n%s", client.completes[2], o.log())
		}

		// Turn 4: With server botsEnabled=true, the SAME node delegates to risk-bot on its own Home (chat-r1).
		w.botsEnabled.Store(true)
		w.executeTask(context.Background(), runnerClaimedTask{
			TaskID:       "tsk_70000000000000000000000000000004",
			AssignmentID: "asg_def_4",
			BindingID:    w.binding.BindingID,
			Operation:    runnerOpELOrcaBotV1,
			SessionKey:   "dm-default",
			Instruction:  "风险分析",
			InputJSON:    `{"_xiaoding_route":{"kind":"orca_bot","botId":"risk-bot","botName":"风险分析"}}`,
		})
		if len(client.completes) != 4 || client.completes[3].Status != "completed" ||
			client.completes[3].Meta.ExternalSessionID != "orca-bot:risk-bot:chat-r1" {
			t.Fatalf("multi-bot delegation from default-Bot node failed: %+v", client.completes[3])
		}
		if o.count("terminal ") != 0 {
			t.Fatalf("a Bot turn opened a tab:\n%s", o.log())
		}
	})

	t.Run("missing, closed, or ambiguous Home fails closed without sending", func(t *testing.T) {
		for _, mode := range []string{"bot_home_missing", "bot_home_closed", "bot_home_ambiguous"} {
			t.Run(mode, func(t *testing.T) {
				o, w, client := setupFakeRunnerOrcaWorker(t, mode)
				w.executeTask(context.Background(), runnerClaimedTask{
					TaskID:       "tsk_80000000000000000000000000000001",
					AssignmentID: "asg_home_err",
					BindingID:    w.binding.BindingID,
					Operation:    runnerOpELOrcaBotV1,
					SessionKey:   "dm-bot-home-err",
					Instruction:  "hello",
					InputJSON:    `{"_xiaoding_route":{"kind":"orca_bot","botId":"weekly-report"}}`,
				})
				if len(client.completes) != 1 || client.completes[0].Status != "failed" ||
					client.completes[0].ErrorCode != "ORCA_BOT_REFUSED" || o.count("agent send ") != 0 {
					t.Fatalf("mode %s must fail closed with ORCA_BOT_REFUSED and 0 sends: %+v\n%s", mode, client.completes, o.log())
				}
			})
		}
	})
}

func TestCrossPlatformCoverageRunnerOrcaBotsEdgeCoverage(t *testing.T) {
	clearChannelEnv(t)
	t.Setenv("DWS_ORCA_AGENT", "")
	t.Setenv("DWS_ORCA_BOT", "")
	t.Setenv("DWS_ORCA_TERMINAL", "")
	t.Setenv(orcaBotsLocalEnableEnv, "")
	t.Run("turn failure messages, env opt-out, codec, route parsing, and RPC error filter", func(t *testing.T) {
		if f := employeeOrcaTurnFailure(&orcaTurnError{Code: orcaCodeBotNotSupported}); !strings.Contains(f.Reply, "不支持") {
			t.Fatalf("not supported failure = %+v", f)
		}
		if f := employeeOrcaTurnFailure(&orcaTurnError{Code: orcaCodeWaitCancelled}); f.Execution != "unknown" || f.Title != "已停止等待" {
			t.Fatalf("wait cancelled failure = %+v", f)
		}
		t.Setenv(orcaBotsLocalEnableEnv, "false")
		if orcaBotLocalEnabled() {
			t.Fatal("expected orcaBotLocalEnabled=false")
		}
		t.Setenv(orcaBotsLocalEnableEnv, "")

		if encodeOrcaBotSessionID(strings.Repeat("b", 64), strings.Repeat("c", 60)) != "" {
			t.Fatal("oversized encoded bot session should be rejected")
		}
		if route, prompt, err := extractRunnerOrcaBotRoute(runnerClaimedTask{Operation: runnerOpELOrcaBotV1, Instruction: "hi", InputJSON: "{bad"}); err != nil || route != nil || !strings.Contains(prompt, "hi") {
			t.Fatalf("invalid json input: (%+v, %q, %v)", route, prompt, err)
		}
		if _, _, err := extractRunnerOrcaBotRoute(runnerClaimedTask{Operation: runnerOpELOrcaBotV1, Instruction: "hi", InputJSON: `{"_xiaoding_route":"not-object"}`}); err == nil {
			t.Fatal("non-object _xiaoding_route must fail")
		}

		if isRunnerExtraFieldUnsupportedErr(nil) {
			t.Fatal("nil err must return false")
		}
		if isRunnerExtraFieldUnsupportedErr(&runnerRPCError{Code: runnerErrTaskConflict, Message: "unknown field operations"}) {
			t.Fatal("task conflict must not downgrade bots")
		}
	})

	t.Run("snapshot marshaling caps and bots dir fingerprint edge paths", func(t *testing.T) {
		raw := marshalOrcaBotsSnapshot(runnerOrcaBotsSnapshot{
			Status:     "ready",
			TotalCount: 0,
			Bots:       []runnerOrcaBotInfo{{ID: "b1", Name: "B1"}},
		})
		if !strings.Contains(raw, `"totalCount":1`) {
			t.Fatalf("expected normalized totalCount: %s", raw)
		}
		rawTrunc := marshalOrcaBotsSnapshot(runnerOrcaBotsSnapshot{
			Status:     "ready",
			TotalCount: 5,
			Bots:       []runnerOrcaBotInfo{{ID: "b1", Name: "B1"}},
		})
		if !strings.Contains(rawTrunc, `"truncated":true`) {
			t.Fatalf("expected truncated=true: %s", rawTrunc)
		}
		// Fits right after trimming long specialty to 60 runes (>16KB raw, ~3KB trimmed).
		longBots := make([]runnerOrcaBotInfo, 0, 25)
		for i := 0; i < 25; i++ {
			longBots = append(longBots, runnerOrcaBotInfo{
				ID:        fmt.Sprintf("bot-%02d", i),
				Name:      fmt.Sprintf("B%02d", i),
				Specialty: strings.Repeat("a", 800),
			})
		}
		trimmed := marshalOrcaBotsSnapshot(runnerOrcaBotsSnapshot{Status: "ready", TotalCount: 25, Bots: longBots})
		if len(trimmed) > runnerMaxOrcaBotsBytes || strings.Contains(trimmed, `"truncated":true`) {
			t.Fatalf("expected specialty trim alone to fit: len=%d", len(trimmed))
		}
		// Forces fallback minimal summary when metadata alone exceeds budget.
		minimal := marshalOrcaBotsSnapshot(runnerOrcaBotsSnapshot{
			Status:       "ready",
			DefaultBotID: strings.Repeat("x", runnerMaxOrcaBotsBytes),
			TotalCount:   1,
			Bots:         []runnerOrcaBotInfo{{ID: "b1", Name: "B1"}},
		})
		if strings.Contains(minimal, `"bots"`) || !strings.Contains(minimal, `"truncated":true`) {
			t.Fatalf("expected minimal fallback summary: %s", minimal[:120])
		}
	})

	t.Run("listAllLocalBots, lookupLocalBot, resolveDefaultOrcaBot, and chooseDefaultOrcaBot edges", func(t *testing.T) {
		// Non-JSON output -> unavailable
		f1 := scriptedOrca(t, orcaStep{"bot list", "not-json"})
		if st, _ := f1.listAllLocalBots(context.Background()); st != "unavailable" {
			t.Fatalf("non-json status = %q", st)
		}
		// Explicit bots_disabled error -> disabled
		f2 := scriptedOrca(t, orcaFailure("bot list", "bots_disabled"))
		if st, _ := f2.listAllLocalBots(context.Background()); st != "disabled" {
			t.Fatalf("bots_disabled status = %q", st)
		}
		// Malformed result JSON -> unavailable
		f3 := scriptedOrca(t, orcaOK("bot list", `"bad"`))
		if st, _ := f3.listAllLocalBots(context.Background()); st != "unavailable" {
			t.Fatalf("malformed result status = %q", st)
		}
		// Invalid ID, duplicate ID, empty name fallback, invalid agent cleared
		f4 := scriptedOrca(t, orcaOK("bot list", `{"bots":[
			{"id":"../bad","name":"Bad","agent":"codex"},
			{"id":"b1","name":"","agent":"bad agent!"},
			{"id":"b1","name":"dup","agent":"codex"}
		]}`))
		st, bots := f4.listAllLocalBots(context.Background())
		if st != "ready" || len(bots) != 1 || bots[0].Name != "b1" || bots[0].Agent != "" {
			t.Fatalf("sanitized bots = (%q, %+v)", st, bots)
		}

		// lookupLocalBot unavailable
		f5 := scriptedOrca(t, orcaFailure("bot list", "runtime_unavailable"))
		if _, err := f5.lookupLocalBot(context.Background(), "b1"); err == nil {
			t.Fatal("expected unavailable error")
		}
		// selectDefaultLocalBot unavailable
		f6 := scriptedOrca(t, orcaFailure("bot list", "runtime_unavailable"))
		if _, err := f6.selectDefaultLocalBot(context.Background(), ""); err == nil {
			t.Fatal("expected selectDefaultLocalBot unavailable error")
		}
		// resolveDefaultOrcaBot when resolveExecAgent fails
		testseam.Swap(t, &orcaResolveExecAgent, func(string) ([]string, []string, error) {
			return nil, nil, errors.New("missing orca")
		})
		if _, err := resolveDefaultOrcaBot(context.Background(), connectAgentOptions{}); err == nil {
			t.Fatal("expected resolveDefaultOrcaBot error")
		}

		// chooseDefaultOrcaBot remaining branches
		if _, err := chooseDefaultOrcaBot([]runnerOrcaBotInfo{{ID: "b1", Name: "B1"}}, "nope"); err == nil {
			t.Fatal("expected unmatched selector error")
		}
		if _, err := chooseDefaultOrcaBot([]runnerOrcaBotInfo{{ID: "b1", Name: "B1", Paused: true}}, ""); err == nil {
			t.Fatal("expected all-paused error")
		}
		if _, err := chooseDefaultOrcaBot([]runnerOrcaBotInfo{{ID: "../bad", Name: ""}}, "../bad"); err == nil {
			t.Fatal("expected invalid bot identity error")
		}
	})

	t.Run("resolveBotHomeChatID error branches", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		f0 := &orcaForwarder{bin: "orca"}
		if _, err := f0.resolveBotHomeChatID(canceledCtx, "b1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled resolveBotHomeChatID err = %v", err)
		}
		// Canceled during bot chats
		ctxMid, cancelMid := context.WithCancel(context.Background())
		testseam.Swap(t, &orcaExecCommand, func(_ context.Context, _ string, _ ...string) *exec.Cmd {
			cancelMid()
			return exec.Command("sh", "-c", `printf '{"ok":true,"result":{"chats":[]}}'`)
		})
		if _, err := (&orcaForwarder{bin: "orca"}).resolveBotHomeChatID(ctxMid, "b1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-cancel resolveBotHomeChatID err = %v", err)
		}

		for _, code := range []string{"bots_disabled", "bot_not_found", "bot_paused", "runtime_error"} {
			f := scriptedOrca(t, orcaFailure("bot chats --bot b1", code))
			if _, err := f.resolveBotHomeChatID(context.Background(), "b1"); err == nil {
				t.Fatalf("resolveBotHomeChatID(%s) should fail", code)
			}
		}
	})
}

func TestCrossPlatformCoverageRunnerOrcaBotsWorkerAndRuntimeEdges(t *testing.T) {
	clearChannelEnv(t)
	t.Setenv("DWS_ORCA_AGENT", "")
	t.Setenv("DWS_ORCA_BOT", "")
	t.Setenv("DWS_ORCA_TERMINAL", "")
	t.Setenv(orcaBotsLocalEnableEnv, "")
	t.Run("runnerNewForwarder default-bot Home check, effectiveOperations, triggerBotsScan, and discovery loop ticks", func(t *testing.T) {
		t.Setenv("DWS_CONFIG_DIR", t.TempDir())
		o := newFakeOrca(t, "")
		if err := os.WriteFile(o.bin, []byte(fakeRunnerOrcaMultiBotScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", o.dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		// runnerNewForwarder with OrcaBot set: success and Home missing failure.
		b := runnerBinding{
			BindingID: "lr-bot-home",
			Name:      "home",
			Channel:   "orca",
			Profile:   "c:u",
			Options:   connectAgentOptions{WorkDir: o.dir, OrcaBot: "weekly-report", Memory: true},
		}
		if _, err := runnerNewForwarder(context.Background(), b); err != nil {
			t.Fatalf("runnerNewForwarder default bot failed: %v", err)
		}
		t.Setenv("ORCA_FAKE_MODE", "bot_home_missing")
		if _, err := runnerNewForwarder(context.Background(), b); err == nil {
			t.Fatal("runnerNewForwarder must fail when default bot Home is missing")
		}
		t.Setenv("ORCA_FAKE_MODE", "")

		// triggerBotsScan with nil channel & effectiveOperations empty fallback.
		wNil := &runnerWorker{}
		wNil.disableUnsupportedBots()
		wNil.triggerBotsScan()
		if ops := wNil.effectiveOperations([]string{runnerOpELOrcaBotV1}); len(ops) != 1 || ops[0] != runnerOpELTaskV1 {
			t.Fatalf("effectiveOperations fallback = %v", ops)
		}

		// Discovery loop default period (<=0 clamp), initial enabled scan, rescan, disabled trigger/rescan, and mid-scan disable.
		f := scriptedOrca(t,
			orcaOK("bot list", `{"bots":[{"id":"b1","name":"B1"}]}`),
		)
		f.localRunner = true

		// 1) Clamp rescanPeriod<=0, initial botsEnabled=true runs initial scan.
		testseam.Swap(t, &orcaBotRescanInterval, 0)
		w1 := &runnerWorker{
			fwd:             f,
			botsRefresh:     make(chan struct{}, 2),
			botsScanTrigger: make(chan struct{}, 2),
		}
		w1.botsEnabled.Store(true)
		ctx1, cancel1 := context.WithCancel(context.Background())
		w1.startOrcaBotsDiscoveryLoop(ctx1, f)
		select {
		case <-w1.botsRefresh:
		case <-time.After(3 * time.Second):
			t.Fatal("initial scan did not trigger botsRefresh")
		}
		cancel1()
		w1.wg.Wait()

		// 2) Fast rescan ticker: disabled trigger/rescan skip, then enabled rescan, then mid-scan disable.
		testseam.Swap(t, &orcaBotRescanInterval, 25*time.Millisecond)
		var calls int
		var mu sync.Mutex
		testseam.Swap(t, &orcaExecCommand, func(_ context.Context, _ string, _ ...string) *exec.Cmd {
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			if c >= 3 {
				// Simulate mid-scan disable on 3rd scan.
				time.Sleep(10 * time.Millisecond)
			}
			return exec.Command("sh", "-c", `printf '{"ok":true,"result":{"bots":[{"id":"b1","name":"B1"}]}}'`)
		})
		f2 := &orcaForwarder{bin: "orca", localRunner: true}
		w2 := &runnerWorker{
			fwd:             f2,
			botsRefresh:     make(chan struct{}, 4),
			botsScanTrigger: make(chan struct{}, 4),
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		w2.startOrcaBotsDiscoveryLoop(ctx2, f2)
		w2.triggerBotsScan() // botsEnabled=false -> hits L627-628 & rescan L643-644
		time.Sleep(40 * time.Millisecond)
		w2.botsEnabled.Store(true)
		select {
		case <-w2.botsRefresh:
		case <-time.After(3 * time.Second):
			t.Fatal("rescan did not refresh bots")
		}
		time.Sleep(50 * time.Millisecond) // let rescanTicker fire while enabled
		w2.botsEnabled.Store(false)
		cancel2()
		w2.wg.Wait()
	})

	t.Run("runRunnerWorker starts discovery loop and handles botsRefresh heartbeat error", func(t *testing.T) {
		t.Setenv("DWS_CONFIG_DIR", t.TempDir())
		testseam.Swap(t, &orcaBotRescanInterval, time.Hour)
		testseam.Swap(t, &orcaExecCommand, func(_ context.Context, _ string, _ ...string) *exec.Cmd {
			return exec.Command("sh", "-c", `printf '{"ok":true,"result":{"bots":[{"id":"b1","name":"B1"}]}}'`)
		})
		f := &orcaForwarder{bin: "orca", localRunner: true, sessions: newOpencodeSessions("")}
		testseam.Swap(t, &runnerNewForwarder, func(context.Context, runnerBinding) (forwarder, error) { return f, nil })
		hbErr := &runnerRPCError{Tool: runnerToolHeartbeat, Code: runnerErrRunnerNotFound, Message: "revoked"}
		bridge := &fakeRunnerBridge{
			registerResp: runnerRegisterData{State: "ready", HeartbeatIntervalSeconds: 60, OrcaBotsEnabled: true},
			hbErr:        hbErr,
		}
		testseam.Swap(t, &runnerNewBridgeClient, func() runnerBridgeClient { return bridge })
		testseam.Swap(t, &internalPersonalEventConsumer, func(ctx context.Context, _ string, cb InternalPersonalEventCallbacks) error {
			cb.OnReady()
			cb.OnTransport(transport.StatusSource{Observed: true, State: "connected"})
			<-ctx.Done()
			return nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := runRunnerWorker(ctx, runnerBinding{BindingID: "lr-bots-loop", Name: "orca", Channel: "orca", MaxConcurrency: 1})
		if !errors.Is(err, hbErr) {
			t.Fatalf("runRunnerWorker err = %v, want %v", err, hbErr)
		}
	})

	t.Run("forwardTurn, forwardBotTurn, forwardDefaultBotTask, Start failed, and ensureIssuedLoadedLocked edges", func(t *testing.T) {
		// executeTask when Start returns CancelRequested + State="failed"
		bridgeFail := &fakeRunnerBridge{startResp: runnerStartData{CancelRequested: true, State: "failed"}}
		wFail := &runnerWorker{binding: runnerBinding{BindingID: "lr-1", Channel: "orca"}, client: bridgeFail}
		wFail.executeTask(context.Background(), runnerClaimedTask{TaskID: "t1", AssignmentID: "a1"})
		if len(bridgeFail.completions) != 0 {
			t.Fatalf("failed start must not complete task: %+v", bridgeFail.completions)
		}

		// ensureIssuedLoadedLocked seeds from s.ids (including null JSON file -> nil map init) and persists
		dir := t.TempDir()
		sessPath := filepath.Join(dir, "sessions.json")
		var mu sync.Mutex
		s := runnerSessionMap{mu: &mu, ids: map[string]string{"k1": "s1"}, key: "k1", path: sessPath}
		if err := os.WriteFile(s.issuedPath(), []byte("null"), 0o600); err != nil {
			t.Fatal(err)
		}
		wSeed := &runnerWorker{}
		mu.Lock()
		wSeed.ensureIssuedLoadedLocked(s)
		mu.Unlock()
		if wSeed.issued["s1"] != "1" {
			t.Fatalf("expected s1 seeded: %+v", wSeed.issued)
		}

		// Plain tasks must pass user input through unchanged, even on non-Orca channels.
		wPlain := &runnerWorker{fwd: &fakeRunnerProgressForwarder{fn: func(_ context.Context, _, text string, _ func(agentProgress)) (string, error) {
			return text, nil
		}}}
		for _, op := range []string{"", runnerOpELTaskV1} {
			for _, input := range []string{`{"_xiaoding_route":{"kind":"orca_bot","botId":"b1"}}`, `{"_xiaoding_route":"invalid"}`} {
				task := runnerClaimedTask{Operation: op, Instruction: "hi", InputJSON: input}
				if reply, _, err := wPlain.forwardTurn(t.Context(), "k", "", task, nil); err != nil || reply != buildRunnerPrompt(task) {
					t.Fatalf("plain operation %q: reply=%q err=%v", op, reply, err)
				}
			}
		}
		if _, _, err := wPlain.forwardTurn(t.Context(), "k", "", runnerClaimedTask{
			Operation: runnerOpELOrcaBotV1, Instruction: "hi", InputJSON: `{"_xiaoding_route":{"kind":"orca_bot","botId":"../bad"}}`,
		}, nil); err == nil {
			t.Fatal("invalid bot route must fail")
		}
		_, _, routeErr := wPlain.forwardTurn(t.Context(), "k", "", runnerClaimedTask{
			Operation: runnerOpELOrcaBotV1, Instruction: "hi", InputJSON: `{"_xiaoding_route":{"kind":"orca_bot","botId":"b1"}}`,
		}, nil)
		requireOrcaError(t, routeErr, orcaCodeBotNotSupported, false)
		if _, _, err := wPlain.forwardDefaultBotTask(context.Background(), "k", "", "hi", runnerClaimedTask{}, nil); err == nil {
			t.Fatal("non-orca forwardDefaultBotTask must return bot_not_supported")
		}

		// Canceled ctx fails turns.acquire in both forwardBotTurn and forwardDefaultBotTask
		fBot := &orcaForwarder{bin: "orca", bot: "b1", sessions: newOpencodeSessions("")}
		wBot := &runnerWorker{fwd: fBot}
		wBot.botsEnabled.Store(true)
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := wBot.forwardBotTurn(canceledCtx, "k", "", &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1"}, "hi", runnerClaimedTask{}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("forwardBotTurn canceled err = %v", err)
		}
		if _, _, err := wBot.forwardDefaultBotTask(canceledCtx, "k", "", "hi", runnerClaimedTask{}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("forwardDefaultBotTask canceled err = %v", err)
		}

		// One task at a time per Bot.
		release, err := wBot.turns.acquire(t.Context(), "bot:b1")
		if err != nil {
			t.Fatal(err)
		}
		brief, cancelBrief := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancelBrief()
		if _, _, err := wBot.forwardBotTurn(brief, "k", "", &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1"}, "hi", runnerClaimedTask{TaskID: "t2"}, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		release()

		// Stateless forwarder (s.mu == nil) rejects resume in both forwardBotTurn and forwardDefaultBotTask
		fStateless := &orcaForwarder{bin: "orca", bot: "b1"}
		wStateless := &runnerWorker{fwd: fStateless}
		wStateless.botsEnabled.Store(true)
		if _, _, err := wStateless.forwardBotTurn(context.Background(), "k", "orca-bot:b1:c1", &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1"}, "hi", runnerClaimedTask{}, nil); !errors.Is(err, errRunnerResumeStrictFailed) {
			t.Fatalf("stateless forwardBotTurn resume err = %v", err)
		}
		if _, _, err := wStateless.forwardDefaultBotTask(context.Background(), "k", "c1", "hi", runnerClaimedTask{}, nil); !errors.Is(err, errRunnerResumeStrictFailed) {
			t.Fatalf("stateless forwardDefaultBotTask resume err = %v", err)
		}

		// forwardDefaultBotTask: wrong bot prefix, invalid resume "new", unissued resume, valid orca-bot prefix resume & fallback via issued full ID, forwardRunnerBot error
		if _, _, err := wBot.forwardDefaultBotTask(context.Background(), "k", "orca-bot:other:c1", "hi", runnerClaimedTask{}, nil); err == nil {
			t.Fatal("mismatched bot prefix must fail")
		}
		if _, _, err := wBot.forwardDefaultBotTask(context.Background(), "k", "new", "hi", runnerClaimedTask{}, nil); !errors.Is(err, errRunnerResumeStrictFailed) {
			t.Fatalf("invalid resume 'new' err = %v", err)
		}
		if _, _, err := wBot.forwardDefaultBotTask(context.Background(), "k", "c_missing", "hi", runnerClaimedTask{}, nil); !errors.Is(err, errRunnerResumeStrictFailed) {
			t.Fatalf("unissued resume err = %v", err)
		}

		// forwardBotTurn resumes default bot using plain issued chatID, records both full & plain, and forwardDefaultBotTask resumes using full issued ID
		t.Setenv("DWS_CONFIG_DIR", t.TempDir())
		fBoth := scriptedOrca(t,
			// Call 1: forwardBotTurn for default bot b1 resuming orca-bot:b1:c1 via plain issued "c1"
			orcaOK("bot list", `{"bots":[{"id":"b1","name":"B1"}]}`),
			orcaOK("agent send --id orca_session_id:c1", `{"status":"accepted","receipt":{"requestId":"r1","orcaSessionId":"c1"}}`),
			orcaOK("agent wait r1", `{"status":"done","turn":"own","outcome":"success"}`),
			orcaOK("agent read orca_session_id:c1", `{"orcaSessionId":"c1","state":"done","entries":[{"kind":"message","role":"assistant","text":"ok1"}]}`),
			// Call 2: forwardDefaultBotTask resuming "orca-bot:b1:c2" via full issued "orca-bot:b1:c2"
			orcaOK("bot list", `{"bots":[{"id":"b1","name":"B1"}]}`),
			orcaOK("agent send --id orca_session_id:c2", `{"status":"accepted","receipt":{"requestId":"r2","orcaSessionId":"c2"}}`),
			orcaOK("agent wait r2", `{"status":"done","turn":"own","outcome":"success"}`),
			orcaOK("agent read orca_session_id:c2", `{"orcaSessionId":"c2","state":"done","entries":[{"kind":"message","role":"assistant","text":"ok2"}]}`),
			// Call 3: forwardDefaultBotTask error path
			orcaFailure("bot list", "runtime_unavailable"),
		)
		fBoth.bot = "b1"
		wBoth := &runnerWorker{fwd: fBoth, issued: map[string]string{"c1": "1", "orca-bot:b1:c2": "1"}}
		wBoth.botsEnabled.Store(true)
		if reply, id, err := wBoth.forwardBotTurn(context.Background(), "k", "orca-bot:b1:c1", &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1"}, "hi", runnerClaimedTask{ResumeStrict: true}, nil); err != nil || reply != "ok1" || id != "orca-bot:b1:c1" {
			t.Fatalf("forwardBotTurn default bot plain issued = (%q, %q, %v)", reply, id, err)
		}
		if reply, id, err := wBoth.forwardDefaultBotTask(context.Background(), "k", "orca-bot:b1:c2", "hi", runnerClaimedTask{ResumeStrict: true}, nil); err != nil || reply != "ok2" || id != "c2" {
			t.Fatalf("forwardDefaultBotTask full issued = (%q, %q, %v)", reply, id, err)
		}
		if _, _, err := wBoth.forwardDefaultBotTask(context.Background(), "k", "", "hi", runnerClaimedTask{}, nil); err == nil {
			t.Fatal("expected the Orca error to propagate")
		}
		if _, _, err := wBoth.forwardBotTurn(context.Background(), "k", "", &runnerOrcaBotRoute{Kind: "orca_bot", BotID: "b1"}, "hi", runnerClaimedTask{ResumeStrict: true}, nil); !errors.Is(err, errRunnerResumeStrictFailed) {
			t.Fatalf("expected strict mismatch in forwardBotTurn, got %v", err)
		}
		if _, _, err := wBoth.forwardDefaultBotTask(context.Background(), "k-strict", "", "hi", runnerClaimedTask{ResumeStrict: true}, nil); !errors.Is(err, errRunnerResumeStrictFailed) {
			t.Fatalf("expected strict mismatch in forwardDefaultBotTask, got %v", err)
		}
	})
}
