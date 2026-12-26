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
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// Heartbeats carry what this node is working on, so that the server can show it
// without a call of its own. An older server ignores the field.

const (
	runnerWorkRunning = "running"
	runnerWorkWaiting = "waiting" // for a person at the computer
	runnerWorkDone    = "done"

	runnerWorkMax       = 20
	runnerWorkStepRunes = 40
)

var (
	// The owner's status line closes when nothing refreshes it for 30 seconds.
	runnerWorkHeartbeatEvery = 12 * time.Second
	runnerWorkStepEvery      = 5 * time.Second
)

type runnerWork struct {
	TaskID string `json:"taskId"`
	State  string `json:"state"`
	Step   string `json:"step,omitempty"`
}

type runnerWorkList struct {
	mu     sync.Mutex
	list   []runnerWork // oldest first
	sentAt time.Time
}

// setWork records what a task is doing. An empty step keeps the last one.
func (w *runnerWorker) setWork(taskID, state, step string) {
	if taskID == "" {
		return
	}
	step = runnerWorkStep(step)
	w.work.mu.Lock()
	defer w.work.mu.Unlock()
	at := -1
	for i := range w.work.list {
		if w.work.list[i].TaskID == taskID {
			at = i
		}
	}
	if at < 0 {
		if state == runnerWorkDone {
			return
		}
		w.work.list = append(w.work.list, runnerWork{TaskID: taskID})
		w.work.list = w.work.list[max(0, len(w.work.list)-runnerWorkMax):]
		at = len(w.work.list) - 1
	}
	item := &w.work.list[at]
	if step == "" {
		step = item.Step
	}
	changed := item.State != state
	if !changed && item.Step == step {
		return
	}
	item.State, item.Step = state, step
	// A step can wait for the next heartbeat, a new state cannot.
	if changed || runnerNow().Sub(w.work.sentAt) >= runnerWorkStepEvery {
		select {
		case w.botsRefresh <- struct{}{}:
		default:
		}
	}
}

// workPayload is empty when there is nothing to tell.
func (w *runnerWorker) workPayload(hello string) (payload string, sent []runnerWork) {
	w.work.mu.Lock()
	defer w.work.mu.Unlock()
	if len(w.work.list) == 0 && hello == "" {
		return "", nil
	}
	w.work.sentAt = runnerNow()
	sent = append(sent, w.work.list...)
	raw, _ := json.Marshal(struct {
		Work  []runnerWork `json:"work,omitempty"`
		Hello string       `json:"hello,omitempty"`
	}{sent, hello})
	return string(raw), sent
}

// workSent forgets the finished work that the server now knows about.
func (w *runnerWorker) workSent(sent []runnerWork) {
	w.work.mu.Lock()
	defer w.work.mu.Unlock()
	kept := w.work.list[:0]
	for _, item := range w.work.list {
		told := false
		for _, s := range sent {
			told = told || s == item
		}
		if item.State != runnerWorkDone || !told {
			kept = append(kept, item)
		}
	}
	w.work.list = kept
}

func (w *runnerWorker) hasWork() bool {
	w.work.mu.Lock()
	defer w.work.mu.Unlock()
	return len(w.work.list) > 0
}

// runnerWorkStep cuts what an Agent said about its next step to one short line.
func runnerWorkStep(text string) string {
	line := firstNonEmptyLine(text)
	if end := strings.IndexAny(line, "。；;！!"); end > 0 {
		line = line[:end]
	}
	return sanitizeRunnerSingleLine(strings.Trim(line, "*#>-` "), runnerWorkStepRunes)
}
