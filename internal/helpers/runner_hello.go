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
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// Each time the owner runs connect, the computer introduces itself in their
// chat. One heartbeat asks the server for it and an older server ignores that.
// A reconnect or a restart after login says nothing.

func newRunnerHello() string { return uuid.NewString() }

func runnerHelloPath(dir string) string { return filepath.Join(dir, "hello") }

// leaveRunnerHello hands the introduction to the background worker. It is no
// reason to fail a connection.
func leaveRunnerHello(dir string) {
	_ = os.WriteFile(runnerHelloPath(dir), []byte(newRunnerHello()), 0o600)
}

func (h *connectHealth) hello() string {
	if h == nil {
		return ""
	}
	raw, _ := os.ReadFile(runnerHelloPath(h.dir))
	return strings.TrimSpace(string(raw))
}

// hello waits until the server knows the Bots, as the introduction names them.
func (w *runnerWorker) hello() string {
	if f, isOrca := w.fwd.(*orcaForwarder); isOrca && f.localRunner && w.botsEnabled.Load() && w.supportsOrcaBots() {
		w.botsMu.RLock()
		defer w.botsMu.RUnlock()
		if !w.botsReady {
			return ""
		}
	}
	return w.binding.Hello
}

func (w *runnerWorker) helloSent() {
	w.binding.Hello = ""
	if w.binding.Health == nil {
		return
	}
	if err := os.Remove(runnerHelloPath(w.binding.Health.dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logError("hello", "", "STATE_FAILED", err)
	}
}
