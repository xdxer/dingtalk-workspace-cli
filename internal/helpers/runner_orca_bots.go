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
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	runnerCapOrcaBots        = "orca_bots"
	orcaBotSessionPrefix     = "orca-bot:"
	orcaBotsLocalEnableEnv   = "DWS_ORCA_BOTS"
	runnerMaxOrcaBotsCount   = 32
	runnerMaxOrcaBotsBytes   = 16 * 1024
	runnerOrcaBotNameMax     = 64
	runnerOrcaBotSpecMax     = 120
	runnerOrcaBotRescanEvery = 60 * time.Second

	orcaCodeBotsDisabled       = "orca_bots_disabled"
	orcaCodeBotNotFound        = "orca_bot_not_found"
	orcaCodeBotPaused          = "orca_bot_paused"
	orcaCodeBotChatClosed      = "orca_bot_chat_closed"
	orcaCodeBotTurnFailed      = "orca_bot_turn_failed"
	orcaCodeBotSessionMismatch = "orca_bot_session_mismatch"
	orcaCodeBotNotSupported    = "orca_bot_not_supported"
	orcaCodeWaitCancelled      = "orca_wait_cancelled"
)

var (
	orcaBotIDPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	orcaBotDiscoverTimeout = 10 * time.Second
	orcaBotRescanInterval  = runnerOrcaBotRescanEvery
	orcaResolveExecAgent   = resolveExecAgent
)

type runnerOrcaBotInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Specialty string `json:"specialty,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Paused    bool   `json:"paused,omitempty"`
}

type runnerOrcaBotsSnapshot struct {
	Status       string              `json:"status"` // ready | disabled | unavailable
	DefaultBotID string              `json:"defaultBotId,omitempty"`
	UpdatedAtMS  int64               `json:"updatedAtMs,omitempty"`
	TotalCount   int                 `json:"totalCount,omitempty"`
	Truncated    bool                `json:"truncated,omitempty"`
	Bots         []runnerOrcaBotInfo `json:"bots,omitempty"`
}

type runnerOrcaBotRoute struct {
	Kind         string `json:"kind"`
	BotID        string `json:"botId"`
	BotName      string `json:"botName,omitempty"`
	SessionTitle string `json:"sessionTitle,omitempty"`
	Mail         bool   `json:"mail,omitempty"` // deliver only; the answer comes back as a notification
}

// orcaBotLocalEnabled allows local opt-out via DWS_ORCA_BOTS=0|false|off|no.
// Even when locally enabled, DWS never discovers or uploads local Bots until
// the server explicitly grants orcaBotsEnabled=true.
func orcaBotLocalEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(orcaBotsLocalEnableEnv))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

func validOrcaBotID(raw string) bool {
	return orcaBotIDPattern.MatchString(strings.TrimSpace(raw))
}

func normalizeOrcaBotChatID(raw string) string {
	id := strings.TrimSpace(raw)
	id = strings.TrimPrefix(id, "chat:")
	if id == "" || id == "new" || !orcaBotChatPattern.MatchString(id) || len(id) > 63 {
		return ""
	}
	return id
}

func encodeOrcaBotSessionID(botID, chatID string) string {
	botID = strings.TrimSpace(botID)
	chatID = normalizeOrcaBotChatID(chatID)
	if !validOrcaBotID(botID) || chatID == "" {
		return ""
	}
	full := orcaBotSessionPrefix + botID + ":" + chatID
	if len(full) > 128 {
		return ""
	}
	return full
}

func parseOrcaBotSessionID(raw string) (botID, chatID string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	rest, found := strings.CutPrefix(trimmed, orcaBotSessionPrefix)
	if !found {
		return "", "", false
	}
	b, c, hasColon := strings.Cut(rest, ":")
	if !hasColon || !validOrcaBotID(b) {
		return "", "", false
	}
	chat := normalizeOrcaBotChatID(c)
	if chat == "" || strings.Contains(c, ":") {
		return "", "", false
	}
	return b, chat, true
}

// extractRunnerOrcaBotRoute extracts the host-trusted `_xiaoding_route` envelope
// from task.InputJSON without leaking internal routing metadata into the prompt.
func extractRunnerOrcaBotRoute(task runnerClaimedTask) (*runnerOrcaBotRoute, string, error) {
	if strings.TrimSpace(task.Operation) != runnerOpELOrcaBotV1 {
		return nil, buildRunnerPrompt(task), nil
	}
	rawInput := strings.TrimSpace(task.InputJSON)
	if rawInput == "" || rawInput == "{}" || rawInput == "null" {
		return nil, buildRunnerPrompt(task), nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawInput), &obj); err != nil || obj == nil {
		return nil, buildRunnerPrompt(task), nil
	}
	rawRoute, hasRoute := obj["_xiaoding_route"]
	if !hasRoute {
		return nil, buildRunnerPrompt(task), nil
	}
	var route runnerOrcaBotRoute
	if err := json.Unmarshal(rawRoute, &route); err != nil {
		return nil, "", &orcaTurnError{Code: orcaCodeBotRefused, Detail: "无效的 Orca Bot 路由参数，本轮未发送"}
	}
	route.Kind = strings.TrimSpace(route.Kind)
	route.BotID = strings.TrimSpace(route.BotID)
	route.BotName = sanitizeOrcaBotText(route.BotName, runnerOrcaBotNameMax)
	route.SessionTitle = sanitizeOrcaBotText(route.SessionTitle, orcaNotifyChatTitleMaxRunes)
	if route.Kind != "orca_bot" || !validOrcaBotID(route.BotID) {
		return nil, "", &orcaTurnError{Code: orcaCodeBotRefused, Detail: "无效的 Orca Bot 目标标识，本轮未发送"}
	}
	delete(obj, "_xiaoding_route")
	if len(obj) == 0 {
		return &route, strings.TrimSpace(task.Instruction), nil
	}
	restBytes, _ := json.Marshal(obj)
	cleanTask := task
	cleanTask.InputJSON = string(restBytes)
	return &route, buildRunnerPrompt(cleanTask), nil
}

func sanitizeOrcaBotText(raw string, maxRunes int) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	out := strings.TrimSpace(b.String())
	if maxRunes > 0 {
		out = truncateRunes(out, maxRunes)
	}
	return out
}

// listAllLocalBots reads the complete, untruncated local bot roster from Orca.
// Local lookups by exact ID always use this untruncated view so upload caps
// never hide valid local bots.
func (f *orcaForwarder) listAllLocalBots(ctx context.Context) (string, []runnerOrcaBotInfo) {
	callCtx, cancel := context.WithTimeout(ctx, orcaBotDiscoverTimeout)
	defer cancel()
	res := f.call(callCtx, []string{"bot", "list"})
	if !res.parsed {
		return "unavailable", nil
	}
	if !res.env.OK {
		if res.errorCode() == "bots_disabled" {
			return "disabled", nil
		}
		return "unavailable", nil
	}
	var out struct {
		Bots []struct {
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Specialty string          `json:"specialty"`
			Agent     string          `json:"agent"`
			Paused    bool            `json:"paused"`
			Server    json.RawMessage `json:"server"`
		} `json:"bots"`
	}
	if err := json.Unmarshal(res.env.Result, &out); err != nil {
		return "unavailable", nil
	}
	seen := make(map[string]bool, len(out.Bots))
	bots := make([]runnerOrcaBotInfo, 0, len(out.Bots))
	for _, entry := range out.Bots {
		// Security boundary: strictly expose only local bots (server == null).
		if serverRaw := strings.TrimSpace(string(entry.Server)); serverRaw != "" && serverRaw != "null" {
			continue
		}
		id := strings.TrimSpace(entry.ID)
		if !validOrcaBotID(id) || seen[id] {
			continue
		}
		seen[id] = true
		name := sanitizeOrcaBotText(entry.Name, runnerOrcaBotNameMax)
		if name == "" {
			name = id
		}
		agent := strings.TrimSpace(entry.Agent)
		if len(agent) > 32 || !orcaAgentIDPattern.MatchString(agent) {
			agent = ""
		}
		bots = append(bots, runnerOrcaBotInfo{
			ID:        id,
			Name:      name,
			Specialty: sanitizeOrcaBotText(entry.Specialty, runnerOrcaBotSpecMax),
			Agent:     agent,
			Paused:    entry.Paused,
		})
	}
	sort.Slice(bots, func(i, j int) bool {
		return bots[i].ID < bots[j].ID
	})
	if len(bots) == 0 {
		// Orca's `bots.roster` (`orca bot list`) returns ok:true with bots:[] even
		// when Settings › Bots is disabled. Probe `orca bot chats` (a standard
		// non-bot CLI RPC whose handler calls assertEnabled() first) to distinguish
		// `disabled` from `ready` with zero bots.
		probeCtx, probeCancel := context.WithTimeout(ctx, orcaBotDiscoverTimeout)
		probeRes := f.call(probeCtx, []string{"bot", "chats"})
		probeCancel()
		if probeRes.parsed && !probeRes.env.OK && probeRes.errorCode() == "bots_disabled" {
			return "disabled", nil
		}
	}
	return "ready", bots
}

func (f *orcaForwarder) discoverLocalBots(ctx context.Context) runnerOrcaBotsSnapshot {
	snap := runnerOrcaBotsSnapshot{
		Status:      "unavailable",
		UpdatedAtMS: runnerNow().UnixMilli(),
	}
	status, allBots := f.listAllLocalBots(ctx)
	snap.Status = status
	if status != "ready" {
		return snap
	}
	if validOrcaBotID(f.bot) {
		snap.DefaultBotID = strings.TrimSpace(f.bot)
	}
	snap.TotalCount = len(allBots)
	if len(allBots) > runnerMaxOrcaBotsCount {
		snap.Truncated = true
		snap.Bots = append([]runnerOrcaBotInfo(nil), allBots[:runnerMaxOrcaBotsCount]...)
	} else {
		snap.Bots = allBots
	}
	return snap
}

func marshalOrcaBotsSnapshot(snap runnerOrcaBotsSnapshot) string {
	if snap.TotalCount < len(snap.Bots) {
		snap.TotalCount = len(snap.Bots)
	}
	if snap.TotalCount > len(snap.Bots) {
		snap.Truncated = true
	}
	raw, _ := json.Marshal(snap)
	if len(raw) <= runnerMaxOrcaBotsBytes {
		return string(raw)
	}
	trimmed := snap
	trimmed.Bots = append([]runnerOrcaBotInfo(nil), snap.Bots...)
	for i := range trimmed.Bots {
		trimmed.Bots[i].Specialty = truncateRunes(trimmed.Bots[i].Specialty, 60)
	}
	if raw, _ = json.Marshal(trimmed); len(raw) <= runnerMaxOrcaBotsBytes {
		return string(raw)
	}
	for len(trimmed.Bots) > 0 {
		trimmed.Bots = trimmed.Bots[:len(trimmed.Bots)-1]
		trimmed.Truncated = true
		if raw, _ = json.Marshal(trimmed); len(raw) <= runnerMaxOrcaBotsBytes {
			return string(raw)
		}
	}
	raw, _ = json.Marshal(runnerOrcaBotsSnapshot{
		Status:       snap.Status,
		DefaultBotID: snap.DefaultBotID,
		UpdatedAtMS:  snap.UpdatedAtMS,
		TotalCount:   snap.TotalCount,
		Truncated:    snap.TotalCount > 0 || snap.Truncated,
	})
	return string(raw)
}

func botsSnapshotContentKey(snap runnerOrcaBotsSnapshot) string {
	snap.UpdatedAtMS = 0
	return marshalOrcaBotsSnapshot(snap)
}

func (f *orcaForwarder) lookupLocalBot(ctx context.Context, botID string) (runnerOrcaBotInfo, error) {
	status, allBots := f.listAllLocalBots(ctx)
	switch status {
	case "disabled":
		return runnerOrcaBotInfo{}, &orcaTurnError{Code: orcaCodeBotsDisabled, Detail: "本机 Orca 尚未开启 Bots（Settings › Bots › Enable bots），本轮未发送"}
	case "unavailable":
		return runnerOrcaBotInfo{}, &orcaTurnError{Code: orcaCodeUnavailable, Detail: "无法连接本机 Orca，本轮未发送"}
	}
	for _, b := range allBots {
		if b.ID == botID {
			if b.Paused {
				return runnerOrcaBotInfo{}, &orcaTurnError{Code: orcaCodeBotPaused, Detail: "目标 Orca Bot 当前已暂停，本轮未发送"}
			}
			return b, nil
		}
	}
	return runnerOrcaBotInfo{}, &orcaTurnError{Code: orcaCodeBotNotFound, Detail: "本机未找到目标 Orca Bot，本轮未发送"}
}

func resolveDefaultOrcaBot(ctx context.Context, opts connectAgentOptions) (runnerOrcaBotInfo, error) {
	argv, env, err := orcaResolveExecAgent("orca")
	if err != nil {
		return runnerOrcaBotInfo{}, err
	}
	probe := &orcaForwarder{
		localRunner: true,
		bin:         argv[0],
		env:         env,
		workDir:     opts.WorkDir,
	}
	return probe.selectDefaultLocalBot(ctx, opts.OrcaBot)
}

func (f *orcaForwarder) selectDefaultLocalBot(ctx context.Context, selector string) (runnerOrcaBotInfo, error) {
	status, allBots := f.listAllLocalBots(ctx)
	switch status {
	case "disabled":
		return runnerOrcaBotInfo{}, errors.New("请在 Orca 设置中启用 Bots（Settings › Bots › Enable bots）并创建第一个 Bot，或用 --orca-agent 连接普通 Chat")
	case "unavailable":
		return runnerOrcaBotInfo{}, errors.New("读取本机 Orca Bot 失败，请确认 Orca 已运行并检查 orca bot list")
	}
	return chooseDefaultOrcaBot(allBots, selector)
}

func chooseDefaultOrcaBot(bots []runnerOrcaBotInfo, selector string) (runnerOrcaBotInfo, error) {
	selector = strings.TrimSpace(selector)
	var matches []runnerOrcaBotInfo
	for _, b := range bots {
		if selector != "" {
			if b.ID != selector && !strings.EqualFold(b.Name, selector) {
				continue
			}
			matches = append(matches, b)
			continue
		}
		if !b.Paused {
			matches = append(matches, b)
		}
	}
	if len(matches) == 0 {
		if selector != "" {
			return runnerOrcaBotInfo{}, fmt.Errorf("未找到匹配的本机 Orca Bot %q，请用 orca bot list 核对，或改用 --orca-agent 连接普通 Chat", selector)
		}
		if len(bots) > 0 {
			return runnerOrcaBotInfo{}, errors.New("本机 Orca Bot 当前均已暂停，请先在 Orca 恢复，或改用 --orca-agent 连接普通 Chat")
		}
		return runnerOrcaBotInfo{}, errors.New("本机尚未创建 Orca Bot，请先在 Orca 创建第一个 Bot，或改用 --orca-agent 连接普通 Chat")
	}
	if len(matches) > 1 {
		names := make([]string, 0, min(len(matches), 6))
		for _, m := range matches[:min(len(matches), 6)] {
			names = append(names, fmt.Sprintf("%s(%s)", m.Name, m.ID))
		}
		return runnerOrcaBotInfo{}, fmt.Errorf("本机有多个可用的 Orca Bot（%s），请通过 --orca-bot 指定默认主 Bot（名称或 ID），或改用 --orca-agent 连接普通 Chat", strings.Join(names, "、"))
	}
	match := matches[0]
	if !validOrcaBotID(match.ID) || strings.TrimSpace(match.Name) == "" {
		return runnerOrcaBotInfo{}, errors.New("无法确认本机 Orca Bot 身份")
	}
	if match.Paused {
		return runnerOrcaBotInfo{}, fmt.Errorf("Orca Bot %q 已暂停，请先在 Orca 恢复", match.Name)
	}
	return match, nil
}

// resolveBotHomeChatID locates the sole open Home chat of a local Orca Bot so
// first-turn dispatches reuse the Bot's existing Home instead of creating a
// brand-new chat unless the user explicitly asked for a new session.
func (f *orcaForwarder) resolveBotHomeChatID(ctx context.Context, botID string) (string, error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", context.Canceled
	}
	callCtx, cancel := context.WithTimeout(ctx, orcaShortCallTimeout)
	defer cancel()
	res := f.call(callCtx, []string{"bot", "chats", "--bot", botID})
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", context.Canceled
	}
	if res.parsed && !res.env.OK {
		switch res.errorCode() {
		case "bots_disabled":
			return "", &orcaTurnError{Code: orcaCodeBotsDisabled, Detail: "本机 Orca 尚未开启 Bots（Settings › Bots › Enable bots），本轮未发送"}
		case "bot_not_found":
			return "", &orcaTurnError{Code: orcaCodeBotNotFound, Detail: "本机未找到目标 Orca Bot，本轮未发送"}
		case "bot_paused":
			return "", &orcaTurnError{Code: orcaCodeBotPaused, Detail: "目标 Orca Bot 当前已暂停，本轮未发送"}
		}
	}
	var out struct {
		Chats []struct {
			ID     string `json:"id"`
			Home   bool   `json:"home"`
			Closed bool   `json:"closed"`
		} `json:"chats"`
	}
	if res.runErr != nil || !res.parsed || !res.env.OK || json.Unmarshal(res.env.Result, &out) != nil {
		return "", &orcaTurnError{Code: orcaCodeBotRefused, Detail: "无法查询 Orca Bot Home 会话，请先在 Orca 打开该 Bot，或明确说“新开会话”"}
	}
	var home string
	for _, chat := range out.Chats {
		if !chat.Home || chat.Closed {
			continue
		}
		norm := normalizeOrcaBotChatID(chat.ID)
		if home != "" || norm == "" {
			return "", &orcaTurnError{Code: orcaCodeBotRefused, Detail: "无法唯一确定 Orca Bot Home 会话，请在 Orca 核对或明确说“新开会话”"}
		}
		home = norm
	}
	if home == "" {
		return "", &orcaTurnError{Code: orcaCodeBotRefused, Detail: "未找到可用的 Orca Bot Home，请先在 Orca 打开该 Bot，或明确说“新开会话”"}
	}
	return home, nil
}

func isRunnerExtraFieldUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	code := runnerErrorCode(err)
	if code != "" && code != runnerErrInvalidArgument {
		return false
	}
	// Some older gateways return plain schema errors without an RPC code.
	// A transient error such as "too many concurrent operations" must not
	// disable Bot support for the rest of the worker's lifetime.
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, runnerOpELOrcaBotV1) || strings.Contains(msg, runnerCapOrcaBots) {
		return code == runnerErrInvalidArgument || strings.Contains(msg, "unsupported") || strings.Contains(msg, "unknown")
	}
	return (strings.Contains(msg, "botsjson") || strings.Contains(msg, "operations")) &&
		(strings.Contains(msg, "unknown field") || strings.Contains(msg, "additional properties") ||
			strings.Contains(msg, "unexpected parameter") || strings.Contains(msg, "unsupported field"))
}

func isRunnerBotsJSONUnsupportedErr(err error) bool {
	return isRunnerExtraFieldUnsupportedErr(err)
}
