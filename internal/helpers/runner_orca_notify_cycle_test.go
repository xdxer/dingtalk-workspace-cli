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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

type orcaNotifyRig struct {
	t      *testing.T
	w      *runnerWorker
	client *stubRunnerBridgeClient
	ledger *orcaNotifyLedgerState
	path   string
	now    time.Time
}

func newOrcaNotifyRig(t *testing.T) *orcaNotifyRig {
	t.Helper()
	dir := t.TempDir()
	r := &orcaNotifyRig{t: t, now: time.UnixMilli(1_700_000_000_000), path: filepath.Join(dir, "state.json"), ledger: newOrcaNotifyLedgerState()}
	r.ledger.BaselineDone = true
	testseam.Swap(t, &runnerNow, func() time.Time { return r.now })
	testseam.Swap(t, &runnerConfigDir, func() string { return dir })
	r.client = &stubRunnerBridgeClient{orcaBotsEnabled: true, proactiveNotifyEnabled: true}
	r.w = &runnerWorker{
		binding: runnerBinding{BindingID: "b1", Channel: "orca"}, client: r.client,
		fwd: &orcaForwarder{bin: "orca", localRunner: true, sessions: newOpencodeSessions(filepath.Join(dir, "sessions.json"))},
	}
	r.w.setServerBotsEnabled(true)
	r.w.setServerProactiveNotifyEnabled(true)
	return r
}

func (r *orcaNotifyRig) cycle(steps ...orcaStep) {
	r.t.Helper()
	r.w.runOrcaProactiveNotifyCycle(r.t.Context(), scriptedOrca(r.t, steps...), r.ledger, r.path)
}

// sent returns the notices since the last call.
func (r *orcaNotifyRig) sent() (ids []string) {
	for _, n := range r.client.notifies {
		ids = append(ids, n.EventID)
	}
	r.client.notifies = nil
	return ids
}

func orcaNotifyBots(paused string) orcaStep {
	return orcaOK("bot list", `{"bots":[{"id":"bot-1","name":"B1","paused":`+paused+`}]}`)
}

func orcaNotifyAsks(uids ...string) orcaStep {
	items := make([]string, len(uids))
	for i, uid := range uids {
		items[i] = fmt.Sprintf(`{"uid":%q,"title":"T","status":"needs_you","lastEventId":"e","updatedAt":%d,"chat":{"id":"c1"}}`, uid, 1_699_999_000_000+int64(i))
	}
	return orcaOK("bot item list --bot bot-1 --status needs-you --limit 50", `{"items":[`+strings.Join(items, ",")+`]}`)
}

// What a Bot finished is its own to tell: each round only lists open questions.
func TestCrossPlatformCoverageNotifyCycleOnlyForwardsQuestions(t *testing.T) {
	r := newOrcaNotifyRig(t)
	r.ledger.BaselineDone = false

	// Questions from before the first start are old news, once Orca answers in full.
	r.cycle(orcaNotifyBots("false"), orcaFailure("bot item list", "runtime_error"))
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("old", "old"))
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("old", "u1"))
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("old", "u1"))
	if got := r.sent(); !slices.Equal(got, []string{"item:u1:e"}) {
		t.Fatalf("sent = %v", got)
	}

	// Nothing that waited while a Bot was paused comes at once when it is resumed.
	r.cycle(orcaNotifyBots("true"))
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("u2"))
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("u2", "u3"))
	if got := r.sent(); !slices.Equal(got, []string{"item:u3:e"}) || len(r.ledger.PausedBots) != 0 {
		t.Fatalf("sent = %v, paused = %v", got, r.ledger.PausedBots)
	}

	// Orca is closed, then the owner turns the notices off.
	r.cycle(orcaFailure("bot list", "runtime_unavailable"))
	r.w.setServerProactiveNotifyEnabled(false)
	r.cycle()
	r.w.setServerProactiveNotifyEnabled(true)
	if got := r.sent(); len(got) != 0 {
		t.Fatalf("sent = %v", got)
	}

	// Without a place to save it, a baseline would be lost on the next start.
	r.ledger = newOrcaNotifyLedgerState()
	r.path = filepath.Join(t.TempDir(), "file", "state.json")
	if err := os.WriteFile(filepath.Dir(r.path), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("u4"))
	if r.ledger.BaselineDone {
		t.Fatal("an unsaved baseline must be taken again")
	}
}

func TestCrossPlatformCoverageNotifyCycleRetries(t *testing.T) {
	r := newOrcaNotifyRig(t)
	var refuse error
	r.client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) { return runnerNotifyData{}, refuse }
	round := func(uids ...string) []string {
		r.t.Helper()
		r.cycle(orcaNotifyBots("false"), orcaNotifyAsks(uids...))
		return r.sent()
	}

	// One chat keeps its order: the second waits for the first.
	refuse = errors.New("connection reset")
	if got := round("u1", "u2"); !slices.Equal(got, []string{"item:u1:e"}) {
		t.Fatalf("sent = %v", got)
	}
	if got := round("u1", "u2"); len(got) != 0 {
		t.Fatalf("sent too early: %v", got)
	}
	refuse, r.now = nil, r.now.Add(time.Minute)
	if got := round("u1", "u2"); !slices.Equal(got, []string{"item:u1:e", "item:u2:e"}) {
		t.Fatalf("sent = %v", got)
	}

	// An answered question leaves the queue, a refused one is not repeated.
	refuse = errors.New("connection reset")
	round("u3")
	if round(); len(r.ledger.Pending) != 0 {
		t.Fatalf("pending = %+v", r.ledger.Pending)
	}
	refuse = &runnerRPCError{Code: runnerErrInvalidArgument, Message: "bad"}
	if first, second := round("u4"), round("u4"); len(first) != 1 || len(second) != 0 {
		t.Fatalf("sent = %v, %v", first, second)
	}

	// A chat that was replaced cannot be answered by quoting, the question still arrives.
	r.w.issued["orca-bot:bot-1:c1"] = "fenced"
	refuse = nil
	r.cycle(orcaNotifyBots("false"), orcaNotifyAsks("u5"))
	if n := r.client.notifies; len(n) != 1 || n[0].ChatID != "" {
		t.Fatalf("notices = %+v", n)
	}
	r.sent()
	delete(r.w.issued, "orca-bot:bot-1:c1")
	testseam.Swap(t, &connectSessionRename, func(string, string) error { return errors.New("disk full") })
	if got := round("u6"); len(got) != 0 || r.ledger.Pending["item:u6:e"].Attempts == 0 {
		t.Fatalf("sent = %v", got)
	}

	// The server says no for now, or for good.
	testseam.Swap(t, &connectSessionRename, os.Rename)
	r.now = r.now.Add(time.Hour)
	refuse = &runnerRPCError{Code: runnerErrProactiveNotifyDisabled, Message: "off"}
	if round("u6"); r.w.proactiveNotifyEnabled.Load() {
		t.Fatal("the server turned it off")
	}
	r.w.setServerProactiveNotifyEnabled(true)
	refuse = errors.New("tool not found: local_runner_notify")
	if round("u6"); r.w.supportsOrcaProactiveNotify() {
		t.Fatal("an older server has no such tool")
	}
}

func TestCrossPlatformCoverageNotifyLoop(t *testing.T) {
	r := newOrcaNotifyRig(t)
	if err := saveOrcaNotifyLedger(r.w.proactiveNotifyLedgerPath(), r.ledger); err != nil {
		t.Fatal(err)
	}
	for _, period := range []time.Duration{0, 5 * time.Millisecond} {
		testseam.Swap(t, &orcaNotifyPollInterval, period)
		r.w.proactiveNotifyTrigger = make(chan struct{}, 1)
		r.w.triggerProactiveNotifyScan()
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		r.w.startOrcaProactiveNotifyLoop(ctx, &orcaForwarder{bin: filepath.Join(t.TempDir(), "gone")})
		r.w.wg.Wait()
		cancel()
	}
	if !r.w.notifyScanIncomplete {
		t.Fatal("no round ran")
	}
}
