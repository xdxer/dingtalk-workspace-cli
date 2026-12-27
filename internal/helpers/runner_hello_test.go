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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCrossPlatformCoverageTheComputerIntroducesItselfOnce(t *testing.T) {
	r := newOrcaNotifyRig(t)
	r.w.hbEvery, r.w.hbTicker = time.Hour, time.NewTicker(time.Hour)
	defer r.w.hbTicker.Stop()
	dir := t.TempDir()
	r.w.binding.Health = &connectHealth{dir: dir}
	leaveRunnerHello(dir)
	hello := r.w.binding.Health.hello()
	if hello == "" || (*connectHealth)(nil).hello() != "" {
		t.Fatalf("hello = %q", hello)
	}
	r.w.binding.Hello = hello
	beat := func() string {
		if err := r.w.sendHeartbeat(t.Context(), 1, nil, nil); err != nil {
			t.Fatal(err)
		}
		return r.client.hbReqs[len(r.client.hbReqs)-1].ExtJSON
	}
	if got := beat(); got != "" {
		t.Fatalf("it spoke before its Bots were known: %s", got)
	}
	r.w.botsReady = true
	r.client.hbErr = errors.New("down")
	if beat() == "" || r.w.binding.Health.hello() != hello {
		t.Fatal("a failed heartbeat has introduced nobody")
	}
	r.client.hbErr = nil
	if got := beat(); got != `{"hello":"`+hello+`"}` {
		t.Fatalf("heartbeat = %s", got)
	}
	if beat() != "" || r.w.binding.Health.hello() != "" {
		t.Fatal("it introduced itself twice")
	}

	// Without a background worker there is no file, and a leftover is no failure.
	r.w.binding.Health, r.w.binding.Hello = nil, "h"
	r.w.setWork("t1", runnerWorkRunning, "")
	if got := beat(); !strings.HasSuffix(got, `"hello":"h"}`) || !strings.Contains(got, `"taskId":"t1"`) || r.w.binding.Hello != "" {
		t.Fatalf("heartbeat = %s", got)
	}
	r.w.binding.Health = &connectHealth{dir: dir}
	if err := os.MkdirAll(filepath.Join(runnerHelloPath(dir), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.w.helloSent()
}
