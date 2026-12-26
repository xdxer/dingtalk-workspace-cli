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
	"testing"
	"testing/synctest"
	"time"
)

// The server sets the pace of heartbeats in its answers, without a reconnect.
func TestCrossPlatformCoverageHeartbeatPaceFollowsServer(t *testing.T) {
	t.Setenv("DWS_CONFIG_DIR", t.TempDir())
	for _, tc := range []struct {
		name, config string
		want         time.Duration
	}{
		{"server without it", "", 25 * time.Second},
		{"other settings only", `{"orcaBotsEnabled":true}`, 25 * time.Second},
		{"broken", `{`, 25 * time.Second},
		{"slower", `{"heartbeatIntervalSeconds":120}`, 120 * time.Second},
		{"too fast", `{"heartbeatIntervalSeconds":1}`, 5 * time.Second},
		{"too slow", `{"heartbeatIntervalSeconds":9999}`, 300 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bridge := &fakeRunnerBridge{hbResp: runnerHeartbeatData{Online: true, ConfigJSON: tc.config}}
				w := &runnerWorker{client: bridge, fwd: &fakeRunnerProgressForwarder{}, binding: runnerBinding{BindingID: "b"}}
				w.hbEvery = 25 * time.Second
				w.hbTicker = time.NewTicker(w.hbEvery)
				defer w.hbTicker.Stop()
				if err := w.sendHeartbeat(context.Background(), 1, nil, nil); err != nil {
					t.Fatal(err)
				}
				sent := time.Now()
				<-w.hbTicker.C
				if got := time.Since(sent); got != tc.want {
					t.Fatalf("next heartbeat after %v, want %v", got, tc.want)
				}
			})
		})
	}
}

// One lost heartbeat, as when the server restarts, is made up for soon.
func TestCrossPlatformCoverageHeartbeatRetriesSoon(t *testing.T) {
	t.Setenv("DWS_CONFIG_DIR", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		bridge := &fakeRunnerBridge{hbErr: errors.New("server is restarting")}
		w := &runnerWorker{client: bridge, fwd: &fakeRunnerProgressForwarder{}, binding: runnerBinding{BindingID: "b"}, hbEvery: 2 * time.Minute}
		w.hbTicker = time.NewTicker(w.hbEvery)
		defer w.hbTicker.Stop()
		for _, want := range []time.Duration{runnerHeartbeatRetryEvery, 2 * time.Minute} {
			if err := w.sendHeartbeat(context.Background(), 1, nil, nil); err != nil {
				t.Fatal(err)
			}
			sent := time.Now()
			<-w.hbTicker.C
			if got := time.Since(sent); got != want {
				t.Fatalf("next heartbeat after %v, want %v", got, want)
			}
			bridge.hbErr = nil
		}
	})
}
