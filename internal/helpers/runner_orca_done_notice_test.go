package helpers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

func doneItemRequest(n int, chat, note string) runnerNotifyRequest {
	var item orcaBotItemRecord
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"uid":"u%d","number":%d,"status":"done","closedAt":%d,"title":"Task %d","closeNote":%q,"chat":{"id":%q}}`,
		n, n, n*1000, n, note, chat)), &item)
	req, _ := buildDoneItemNotifyRequest("b1", runnerOrcaBotInfo{ID: "bot-1", Name: "B1"}, item, "", 0)
	return req
}

func TestComposeDoneItemsNotice(t *testing.T) {
	long := strings.Repeat("log ", 60)

	one := composeDoneItemsNotice([]runnerNotifyRequest{doneItemRequest(1, "c1", long)})
	if one.Title != "已完成 #1" || !strings.HasPrefix(one.Summary, "Task 1\n\nlog ") || !strings.HasSuffix(one.Summary, "…") ||
		one.EventID != "item:u1:done:1000" || one.ChatID != "c1" {
		t.Errorf("single item = %+v", one)
	}
	if bare := composeDoneItemsNotice([]runnerNotifyRequest{doneItemRequest(1, "c1", "")}); bare.Summary != "Task 1" {
		t.Errorf("item without a note = %q", bare.Summary)
	}

	group := func() []runnerNotifyRequest {
		return []runnerNotifyRequest{doneItemRequest(3, "c1", long), doneItemRequest(1, "c1", "all green"), doneItemRequest(2, "c1", "")}
	}
	many := composeDoneItemsNotice(group())
	if want := "- #1 Task 1：all green\n- #2 Task 2\n- #3 Task 3\n\n想看哪项的详情，引用这条消息问就行。"; many.Title != "完成 3 项 #1 #2 #3" || many.Summary != want {
		t.Errorf("merged = %q %q", many.Title, many.Summary)
	}
	if many.ChatID != "c1" || !isDoneItemNotifyRequest(many) || len(many.EventID) > 160 {
		t.Errorf("merged request = %+v", many)
	}
	if reordered := group(); composeDoneItemsNotice([]runnerNotifyRequest{reordered[2], reordered[0], reordered[1]}).EventID != many.EventID {
		t.Error("the event id depends on the scan order")
	}

	// A quoted reply must not reach the chat of an unrelated item.
	apart := composeDoneItemsNotice([]runnerNotifyRequest{doneItemRequest(1, "c1", long), doneItemRequest(2, "c2", "")})
	if apart.ChatID != "" || !strings.HasSuffix(apart.Summary, "详情在 Orca 里看。") {
		t.Errorf("items of two chats = %+v", apart)
	}

	var crowd []runnerNotifyRequest
	for i := 1; i <= orcaNotifyDoneMaxLines+3; i++ {
		crowd = append(crowd, doneItemRequest(i, "c1", ""))
	}
	if got := composeDoneItemsNotice(crowd).Summary; strings.Count(got, "- #") != orcaNotifyDoneMaxLines || !strings.Contains(got, "- 另有 3 项") {
		t.Errorf("crowd = %q", got)
	}

	// The server cuts a long body, which would lose the last lines and the hint.
	var wide []runnerNotifyRequest
	for i := 1; i <= orcaNotifyDoneMaxLines; i++ {
		req := doneItemRequest(i, "c1", strings.Repeat("好", orcaNotifyDoneLineNoteMaxRunes))
		req.Title += strings.Repeat("长", 60)
		wide = append(wide, req)
	}
	got := composeDoneItemsNotice(wide).Summary
	shown := strings.Count(got, "- #")
	if utf8.RuneCountInString(got) > 600 || shown == 0 || !strings.Contains(got, fmt.Sprintf("- 另有 %d 项", len(wide)-shown)) || !strings.HasSuffix(got, "问就行。") {
		t.Errorf("wide list: %d runes, %d shown: %q", utf8.RuneCountInString(got), shown, got)
	}
}

func TestTruncateNoteKeepingLinks(t *testing.T) {
	link := "https://example.com/i/nodes/abcdef"
	for _, tt := range []struct{ in, want string }{
		{"short", "short"},
		{strings.Repeat("好", 12), strings.Repeat("好", 10) + " …"},
		{"结论见 " + link + " 后面还有很多说明文字", "结论见 " + link + " …"},
		{"结论见 " + link, "结论见 " + link},
		{"结论见 " + link + "。完", "结论见 " + link + " …"},
	} {
		if got := truncateNoteKeepingLinks(tt.in, 10); got != tt.want {
			t.Errorf("%q = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// An item that is open again must not be reported as finished.
func TestReopenedItemIsNotReportedAsDone(t *testing.T) {
	for name, tt := range map[string]struct {
		show string
		kept bool
	}{
		"waits for the owner": {`{"item":{"uid":"u1","status":"needs_you","closedAt":1000}}`, false},
		"closed again":        {`{"item":{"uid":"u1","status":"done","closedAt":2000}}`, false},
		"only left the list":  {`{"item":{"uid":"u1","status":"done","closedAt":1000}}`, true},
		"unreadable":          {`{}`, true},
	} {
		ledger := newOrcaNotifyLedgerState()
		req := doneItemRequest(1, "c1", "")
		ledger.Pending[req.EventID] = &orcaNotifyPendingItem{Request: req, Held: true}
		f := scriptedOrca(t, orcaOK("bot item show u1", tt.show))
		dropped := f.dropReopenedItems(context.Background(), ledger, nil, 5)
		if kept := ledger.Pending[req.EventID] != nil; kept != tt.kept || dropped == tt.kept || (ledger.SeenEvents[req.EventID] != 0) == tt.kept {
			t.Errorf("%s: kept = %v, dropped = %v", name, kept, dropped)
		}
	}
}

// Finished items wait for their neighbours, without holding back a decision
// that the same chat needs, and a failed send repeats the same event.
func TestDoneItemsReachTheOwnerAsOneMessage(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	testseam.Swap(t, &runnerNow, func() time.Time { return now })
	dir := t.TempDir()
	testseam.Swap(t, &runnerConfigDir, func() string { return dir })
	client := &stubRunnerBridgeClient{orcaBotsEnabled: true, proactiveNotifyEnabled: true}
	f := &orcaForwarder{bin: "orca", localRunner: true, sessions: newOpencodeSessions(filepath.Join(dir, "orca-sessions.json"))}
	w := &runnerWorker{binding: runnerBinding{BindingID: "b1", Channel: "orca"}, client: client, fwd: f, proactiveNotifyTrigger: make(chan struct{}, 1)}
	w.setServerBotsEnabled(true)
	w.setServerProactiveNotifyEnabled(true)
	ledgerPath := w.proactiveNotifyLedgerPath()
	ledger := newOrcaNotifyLedgerState()
	ledger.BaselineDone, ledger.DoneItemsBaselineDone, ledger.ChatTurnsBaselineDone = true, true, true

	done := func(ids ...int) string {
		var items []string
		for _, n := range ids {
			items = append(items, fmt.Sprintf(`{"uid":"u%d","number":%d,"status":"done","closedAt":%d,"title":"Task %d","closeNote":"ok","chat":{"id":"c1"}}`, n, n, now.UnixMilli(), n))
		}
		return `{"items":[` + strings.Join(items, ",") + `]}`
	}
	cycle := func(needsYou, doneItems string) {
		t.Helper()
		testseam.Swap(t, &orcaExecCommand, func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			result := `{}`
			switch line := strings.Join(args, " "); {
			case strings.HasPrefix(line, "bot list"):
				result = `{"bots":[{"id":"bot-1","name":"B1"}]}`
			case strings.Contains(line, "--status needs-you"):
				result = needsYou
			case strings.Contains(line, "--status done"):
				result = doneItems
			}
			return exec.CommandContext(ctx, "printf", "%s", `{"ok":true,"result":`+result+`}`)
		})
		w.runOrcaProactiveNotifyCycle(context.Background(), f, ledger, ledgerPath)
	}
	first := done(1)
	both := strings.TrimSuffix(first, "]}") + "," + strings.TrimPrefix(done(2), `{"items":[`)

	cycle(`{"items":[]}`, first)
	now = now.Add(20 * time.Second)
	cycle(`{"items":[{"uid":"n1","status":"needs_you","lastEventId":"e1","title":"Pick one","chat":{"id":"c1"}}]}`, both)
	if len(client.notifies) != 1 || client.notifies[0].Kind != runnerNotifyKindNeedsYou {
		t.Fatalf("only the decision may be sent yet: %+v", client.notifies)
	}

	ledger = loadOrcaNotifyLedger(ledgerPath) // a restart keeps what is held
	now = now.Add(45 * time.Second)
	client.notifyFn = func(runnerNotifyRequest) (runnerNotifyData, error) { return runnerNotifyData{}, errors.New("offline") }
	cycle(`{"items":[]}`, both)
	client.notifyFn = nil
	now = now.Add(2 * time.Minute)
	cycle(`{"items":[]}`, both)
	cycle(`{"items":[]}`, both)
	sent := client.notifies[1:]
	last := sent[len(sent)-1]
	if last.Title != "完成 2 项 #1 #2" || last.Summary != "- #1 Task 1：ok\n- #2 Task 2：ok" {
		t.Fatalf("merged message = %+v", last)
	}
	for _, req := range sent {
		if req.EventID != last.EventID {
			t.Errorf("a retry changed the event: %+v", req)
		}
	}
	if len(ledger.Pending) != 0 {
		t.Errorf("left in the queue: %+v", ledger.Pending)
	}
}
