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
	"strings"
	"testing"
	"time"

	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/event/transport"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/testseam"
)

func runSupervisedRunner(t *testing.T, consumer InternalPersonalEventConsumer) (string, error) {
	t.Helper()
	dir := t.TempDir()
	testseam.Swap(t, &runnerConfigDir, func() string { return dir })
	testseam.Swap(t, &runnerLockRetryDelay, time.Millisecond)
	testseam.Swap(t, &runnerNewForwarder, func(context.Context, runnerBinding) (forwarder, error) {
		return &fakeRunnerStreamOnlyForwarder{}, nil
	})
	testseam.Swap(t, &runnerNewBridgeClient, func() runnerBridgeClient { return &fakeRunnerBridge{} })
	testseam.Swap(t, &internalPersonalEventConsumer, consumer)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	var err error
	stderr := captureDocFragmentStderr(t, func() {
		err = runRunnerWorker(ctx, runnerBinding{BindingID: "b1", Name: "test"})
	})
	return stderr, err
}

func TestRunnerSurvivesBusyLoginLock(t *testing.T) {
	calls := 0
	stderr, err := runSupervisedRunner(t, func(ctx context.Context, _ string, cb InternalPersonalEventCallbacks) error {
		if calls++; calls < 3 {
			return errors.New("load OAuth identity metadata: acquiring file lock: timeout acquiring token lock after 10s (another dws process may be running)")
		}
		cb.OnReady()
		cb.OnTransport(transport.StatusSource{Observed: true, State: "connected"})
		<-ctx.Done()
		return nil
	})
	if err != nil || calls != 3 || !strings.Contains(stderr, "已连接") {
		t.Fatalf("err=%v calls=%d stderr=%q", err, calls, stderr)
	}
}

func TestRunnerStillExitsOnOtherStreamErrors(t *testing.T) {
	calls := 0
	_, err := runSupervisedRunner(t, func(context.Context, string, InternalPersonalEventCallbacks) error {
		calls++
		return errors.New("subscription rejected")
	})
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestRunnerPrintsNotifyStateOnlyWhenItChanges(t *testing.T) {
	w := &runnerWorker{}
	stderr := captureDocFragmentStderr(t, func() {
		for _, enabled := range []bool{false, true, true, false, false} {
			w.storeProactiveNotifyEnabled(enabled)
		}
	})
	if stderr != "[runner] orca_notify=on\n[runner] orca_notify=off\n" {
		t.Fatalf("stderr=%q", stderr)
	}
}
