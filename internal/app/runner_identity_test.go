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

package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	authpkg "github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/auth"
	"github.com/DingTalk-Real-AI/dingtalk-workspace-cli/internal/executor"
)

// A runner names its account exactly and calls every few seconds, so it must
// not queue for the login lock behind the other dws processes on the computer.
func TestRunWithExactIdentityDoesNotWaitForLoginLock(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DWS_CONFIG_DIR", dir)
	profiles := `{"version":2,"currentProfile":"corp-a:u1","profiles":[{"name":"a","corpId":"corp-a","userId":"u1"}]}`
	if err := os.WriteFile(filepath.Join(dir, "profiles.json"), []byte(profiles), 0o600); err != nil {
		t.Fatal(err)
	}
	before := authpkg.RuntimeProfile()
	t.Cleanup(func() { authpkg.SetRuntimeProfile(before) })
	lock, err := authpkg.AcquireDualLock(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	run := func(profile string) <-chan error {
		done := make(chan error, 1)
		authpkg.SetRuntimeProfile(profile)
		go func() {
			_, err := (&runtimeRunner{fallback: runnerCoverageFallback{}}).Run(context.Background(), executor.Invocation{})
			done <- err
		}()
		return done
	}

	select {
	case err := <-run("corp-a:u1"):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call waited for the login lock")
	}

	// Any other selector is still resolved under the lock.
	unknown := run("corp-a:u2")
	select {
	case err := <-unknown:
		t.Fatalf("an unknown account was not resolved under the lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	lock.Release()
	if err := <-unknown; err == nil {
		t.Fatal("an unknown account was accepted")
	}
}

// An account whose user is still unknown has only its organization for a name,
// and that name may stand for another account.
func TestIsRegisteredIdentityNeedsAUser(t *testing.T) {
	dir := t.TempDir()
	profiles := `{"version":2,"profiles":[{"name":"a","corpId":"corp-a"},{"name":"b","corpId":"corp-b","userId":"u1"}]}`
	if err := os.WriteFile(filepath.Join(dir, "profiles.json"), []byte(profiles), 0o600); err != nil {
		t.Fatal(err)
	}
	for selector, want := range map[string]bool{"corp-a": false, "corp-b": false, "corp-b:u1": true} {
		if got := isRegisteredIdentity(dir, selector); got != want {
			t.Errorf("isRegisteredIdentity(%q) = %v", selector, got)
		}
	}
}
