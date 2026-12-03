package codex

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Cloud methods (operation=method of the team coordination tool). What may leave
// this computer is checked by the Skills-OL helper; what this file owns is which
// local files a call may name at all, and the user's consent. Consent is a card
// the user answers in the conversation and reaches the helper in its environment
// only, so nothing the model writes can stand in for it.

const (
	methodConsentApproveID = "method_consent-send"
	methodConsentDeclineID = "method_consent-decline"
	methodConsentQuestion  = "method_consent"

	// One upload may take 120 s and one download 180 s in the helper; continue
	// may have to send earlier files again without naming any.
	methodUploadTime       = 120 * time.Second
	methodCallTimeLimit    = 5 * time.Minute
	methodDownloadTime     = 225 * time.Second
	methodDownloadMaxBytes = 100 << 20
)

// methodTimeout is how long one helper run may take.
func methodTimeout(action string, files int) time.Duration {
	switch action {
	case "download":
		return methodDownloadTime
	case "continue":
		return methodCallTimeLimit
	case "run":
		return min(teamCoordinationTimeout+time.Duration(files)*methodUploadTime, methodCallTimeLimit)
	}
	return teamCoordinationTimeout
}

type methodPlan struct {
	Files []struct {
		Path         string `json:"path"`
		Name         string `json:"name"`
		Size         int64  `json:"size"`
		SHA256       string `json:"sha256"`
		NeedsConsent bool   `json:"needsConsent"`
	} `json:"files"`
	Outbound struct {
		Total        int64 `json:"total"`
		Cap          int64 `json:"cap"`
		TotalFiles   int64 `json:"totalFiles"`
		FilesCap     int64 `json:"filesCap"`
		TotalBytes   int64 `json:"totalBytes"`
		BytesCap     int64 `json:"bytesCap"`
		NeedsConsent bool  `json:"needsConsent"`
	} `json:"outbound"`
	Refused []struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	} `json:"refused"`
}

type methodConsentFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type methodConsent struct {
	Files []methodConsentFile `json:"files"`
	Cap   bool                `json:"cap"`
}

func (p methodPlan) needsConsent() bool {
	if p.Outbound.NeedsConsent {
		return true
	}
	for _, file := range p.Files {
		if file.NeedsConsent {
			return true
		}
	}
	return false
}

// consent is exactly what the card showed.
func (p methodPlan) consent() methodConsent {
	consent := methodConsent{Files: []methodConsentFile{}, Cap: p.Outbound.NeedsConsent}
	for _, file := range p.Files {
		if file.NeedsConsent {
			consent.Files = append(consent.Files, methodConsentFile{Path: file.Path, SHA256: file.SHA256})
		}
	}
	return consent
}

// isMethodSend reports the actions that can send material off this computer.
func isMethodSend(arguments map[string]any) bool {
	action, _ := arguments["methodAction"].(string)
	return arguments["operation"] == "method" && (action == "run" || action == "continue")
}

// runTeamTool runs one tool call to its result.
func (s *appServerSession) runTeamTool(callID string, arguments map[string]any) (string, error) {
	switch {
	case isMethodSend(arguments):
		return s.sendToMethod(callID, arguments)
	case arguments["operation"] == "method" && arguments["methodAction"] == "download":
		return s.downloadFromMethod(arguments)
	}
	call, err := s.prepareTeamCoordination(arguments)
	if err != nil {
		return "", err
	}
	return call.run()
}

// sendToMethod plans a run or continue, asks the user when the plan needs it, and
// sends it with exactly the consent the user gave.
func (s *appServerSession) sendToMethod(callID string, arguments map[string]any) (string, error) {
	arguments, err := s.resolveMethodPaths(arguments)
	if err != nil {
		return "", err
	}
	s.runtimeMu.RLock()
	taskID := s.runtime.TaskID
	s.runtimeMu.RUnlock()
	turnID := s.SteeringTurnID()

	planning, err := s.prepareMethodPlan(arguments)
	if err != nil {
		return "", err
	}
	output, err := planning.run()
	if err != nil {
		return "", err
	}
	var plan methodPlan
	if err := json.Unmarshal([]byte(output), &plan); err != nil {
		return "", fmt.Errorf("the method helper returned no usable plan; nothing was sent")
	}
	if len(plan.Refused) > 0 {
		var reasons []string
		for _, refused := range plan.Refused {
			reasons = append(reasons, refused.Name+": "+refused.Reason)
		}
		return "", fmt.Errorf("METHOD_FILE_REFUSED: nothing was sent. %s", limitRunes(strings.Join(reasons, "; "), 1500))
	}
	var consent *methodConsent
	if plan.needsConsent() {
		answer, result := s.askMethodConsent(callID, arguments, plan)
		if answer != methodConsentGiven {
			return result, nil
		}
		given := plan.consent()
		consent = &given
	}

	// The card may have stayed open for hours. The answer is for this turn only,
	// and the call runs with the authority this turn holds now.
	s.runtimeMu.RLock()
	sameTask := s.runtime.TaskID == taskID
	s.runtimeMu.RUnlock()
	if !sameTask || s.SteeringTurnID() != turnID {
		return "", fmt.Errorf("the turn that asked has ended; nothing was sent")
	}
	call, err := s.prepareTeamCoordination(arguments)
	if err != nil {
		return "", err
	}
	if consent != nil {
		encoded, _ := json.Marshal(consent)
		call.cmd.Env = core.MergeEnv(call.cmd.Env, []string{"TOMAKO_METHOD_CONSENT=" + string(encoded)})
	}
	return call.run()
}

// prepareMethodPlan is the same call with the helper's plan action: it reads the
// named files, sends nothing and says what the user has to be asked.
func (s *appServerSession) prepareMethodPlan(arguments map[string]any) (*teamCoordinationCall, error) {
	call, err := s.prepareTeamCoordination(arguments)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(call.stdin, &body); err != nil {
		call.discard()
		return nil, err
	}
	if len(call.args) > 1 {
		body["runId"] = call.args[1]
	}
	stdin, err := json.Marshal(body)
	if err != nil {
		call.discard()
		return nil, err
	}
	call.setRequest([]string{"plan"}, stdin)
	return call, nil
}

// ── Consent card ──────────────────────────────────────────────

type methodConsentAnswer int

const (
	methodConsentRefused methodConsentAnswer = iota
	methodConsentGiven
)

// askMethodConsent shows the card and waits for the user. Without a consent the
// second value is the tool result.
func (s *appServerSession) askMethodConsent(callID string, arguments map[string]any, plan methodPlan) (methodConsentAnswer, string) {
	outcome := func(status, next string, extra map[string]any) string {
		payload := map[string]any{"status": status, "sent": false, "next": next}
		for key, value := range extra {
			payload[key] = value
		}
		encoded, _ := json.Marshal(payload)
		return string(encoded)
	}
	if !s.formToolAvailable() {
		return methodConsentRefused, outcome("consent_unavailable",
			"Nothing was sent: sending this needs the user's agreement, and nobody can give it in this turn. Send key points in your own words within the limit instead, or say what is missing.", nil)
	}
	question := methodConsentCard(methodLanguage(arguments), plan)
	requestID := "method-consent-" + strings.TrimSpace(callID)
	if requestID == "method-consent-" {
		requestID += randomToken()
	}
	ch := make(chan core.PermissionResult, 1)
	s.approvalsMu.Lock()
	if s.pendingApprovals == nil {
		s.pendingApprovals = make(map[string]chan core.PermissionResult)
	}
	s.pendingApprovals[requestID] = ch
	s.approvalsMu.Unlock()
	defer func() {
		s.approvalsMu.Lock()
		delete(s.pendingApprovals, requestID)
		s.approvalsMu.Unlock()
	}()

	questions := []core.UserQuestion{question}
	s.flushPendingAsThinking()
	s.emit(core.Event{
		Type:         core.EventPermissionRequest,
		RequestID:    requestID,
		ToolName:     "AskUserQuestion",
		ToolInput:    question.Question,
		ToolInputRaw: map[string]any{"questions": questions},
		Questions:    questions,
	})
	var result core.PermissionResult
	select {
	case result = <-ch:
	case <-s.ctx.Done():
		result = core.PermissionResult{Behavior: "deny"}
	}

	const keep = " Do not ask about the same material again unless the user brings it up."
	if text, _ := result.UpdatedInput["responseText"].(string); strings.TrimSpace(text) != "" {
		return methodConsentRefused, outcome("replied",
			"Nothing was sent: the user answered in their own words without choosing to send. Follow what they say; if they want it sent, call again and the app asks them again.",
			map[string]any{"reply": text})
	}
	if !strings.EqualFold(result.Behavior, "allow") {
		return methodConsentRefused, outcome("cancelled", "Nothing was sent: the request was closed without an answer."+keep, nil)
	}
	// Only the exact option on the card is consent: never free text, a skipped
	// card or a blanket approval.
	answers, _ := result.UpdatedInput["answers"].(map[string]any)
	values := appServerRequestUserInputAnswerValues(answers[question.ID])
	answer := ""
	if len(values) == 1 {
		answer = strings.TrimSpace(values[0])
	}
	switch answer {
	case methodConsentApproveID, question.Options[0].Label:
		return methodConsentGiven, ""
	case "", "__tomako_skipped__", methodConsentDeclineID, question.Options[1].Label:
		return methodConsentRefused, outcome("declined",
			"Nothing was sent: the user did not agree to send this. Continue without it: send key points within the limit instead when that is enough, or say what cannot be done."+keep, nil)
	}
	return methodConsentRefused, outcome("replied",
		"Nothing was sent: the user answered in their own words without choosing to send. Follow what they say; if they want it sent, call again and the app asks them again.",
		map[string]any{"reply": answer})
}

// methodLanguage is the language of the card: the one the call names, else the
// one its text is written in.
func methodLanguage(arguments map[string]any) core.Language {
	input, _ := arguments["methodInput"].(map[string]any)
	switch locale := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(stringArg(input["locale"])), "_", "-")); {
	case locale == "zh-tw", locale == "zh-hk", locale == "zh-mo", strings.HasPrefix(locale, "zh-hant"):
		return core.LangTraditionalChinese
	case locale == "zh", strings.HasPrefix(locale, "zh-"):
		return core.LangChinese
	case locale == "ja", strings.HasPrefix(locale, "ja-"):
		return core.LangJapanese
	case locale == "es", strings.HasPrefix(locale, "es-"):
		return core.LangSpanish
	case locale != "":
		return core.LangEnglish
	}
	return core.DetectLanguage(stringArg(input["request"]) + "\n" + stringArg(input["keyPoints"]))
}

func methodConsentCard(language core.Language, plan methodPlan) core.UserQuestion {
	i18n := core.NewI18n(language)
	var parts []string
	var files []string
	for _, file := range plan.Files {
		if file.NeedsConsent {
			name := limitRunes(strings.Join(strings.Fields(file.Name), " "), 120)
			files = append(files, "- "+name+" ("+methodSize(file.Size)+")")
		}
	}
	if len(files) > 0 {
		parts = append(parts, i18n.T(core.MsgMethodConsentFiles)+"\n"+strings.Join(files, "\n"))
	}
	if out := plan.Outbound; out.NeedsConsent {
		parts = append(parts, i18n.Tf(core.MsgMethodConsentCap,
			strconv.FormatInt(out.Total, 10), strconv.FormatInt(out.TotalFiles, 10), methodSize(out.TotalBytes),
			strconv.FormatInt(out.Cap, 10), strconv.FormatInt(out.FilesCap, 10), methodSize(out.BytesCap)))
	}
	parts = append(parts, i18n.T(core.MsgMethodConsentRetention))
	return core.UserQuestion{
		ID:       methodConsentQuestion,
		Header:   i18n.T(core.MsgMethodConsentHeader),
		Question: strings.Join(parts, "\n\n"),
		Options: []core.UserQuestionOption{
			{ID: methodConsentApproveID, Label: i18n.T(core.MsgMethodConsentApprove)},
			{ID: methodConsentDeclineID, Label: i18n.T(core.MsgMethodConsentDecline)},
		},
		Required: true,
	}
}

func methodSize(bytes int64) string {
	switch {
	case bytes >= 1<<20:
		return strconv.FormatFloat(float64(bytes)/(1<<20), 'f', 1, 64) + " MB"
	case bytes >= 1<<10:
		return strconv.FormatInt((bytes+1<<9)>>10, 10) + " KB"
	}
	return strconv.FormatInt(bytes, 10) + " B"
}

// ── Local files ───────────────────────────────────────────────

// methodReadRoots are the folders a call may take files from: the session's own
// workspace and, on a person's computer, the folders they granted. Attachments
// and the conversation's scratch lie in hidden folders of the workspace and are
// named themselves, because everything else hidden stays out.
func (s *appServerSession) methodReadRoots() []string {
	roots := []string{s.workDir,
		filepath.Join(s.workDir, ".cc-connect", "attachments"),
		filepath.Join(s.workDir, ".cc-connect", "images"),
	}
	if s.sandboxScratchDir != "" {
		roots = append(roots, s.sandboxScratchDir)
	}
	if s.localMachine != nil {
		roots = append(roots, s.localProjectDirs...)
		roots = append(roots, s.turnCwd())
	}
	var real []string
	seen := make(map[string]bool)
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil || seen[resolved] || resolved == filepath.Dir(resolved) {
			continue
		}
		seen[resolved] = true
		real = append(real, resolved)
	}
	return real
}

// methodLocalFile resolves a path the model named to one real regular file this
// session may read. The helper checks again, with its own rules on top.
func (s *appServerSession) methodLocalFile(path string, roots []string) (string, error) {
	name := limitRunes(filepath.Base(filepath.Clean(path)), 120)
	if strings.ContainsRune(path, 0) || len(path) > 4096 {
		return "", fmt.Errorf("a file path is not usable")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.turnCwd(), path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s: the file is not there", name)
	}
	info, err := os.Lstat(real)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: only a single regular file can be named", name)
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, real)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		hidden := false
		for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
			hidden = hidden || strings.HasPrefix(part, ".")
		}
		if !hidden {
			return real, nil
		}
	}
	return "", fmt.Errorf("%s: the file is outside the folders this conversation may read", name)
}

// resolveMethodPaths returns the arguments with every local path made real.
// Everything else in methodInput passes to the helper as it is.
func (s *appServerSession) resolveMethodPaths(arguments map[string]any) (map[string]any, error) {
	input, ok := arguments["methodInput"].(map[string]any)
	if !ok {
		return arguments, nil // reported with the other argument errors
	}
	roots := s.methodReadRoots()
	resolvedInput := make(map[string]any, len(input))
	for key, value := range input {
		resolvedInput[key] = value
	}
	for _, field := range []string{"sources", "files"} {
		items, ok := input[field].([]any)
		if !ok {
			continue
		}
		resolved := make([]any, 0, len(items))
		for _, raw := range items {
			item, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("each entry of methodInput.%s is an object", field)
			}
			path, _ := item["path"].(string)
			if strings.TrimSpace(path) == "" {
				if field == "files" {
					return nil, fmt.Errorf("each entry of methodInput.files needs the path of one file")
				}
				resolved = append(resolved, item)
				continue
			}
			real, err := s.methodLocalFile(strings.TrimSpace(path), roots)
			if err != nil {
				return nil, fmt.Errorf("METHOD_FILE_REFUSED: nothing was sent. %w", err)
			}
			entry := make(map[string]any, len(item))
			for key, value := range item {
				entry[key] = value
			}
			entry["path"] = real
			resolved = append(resolved, entry)
		}
		resolvedInput[field] = resolved
	}
	out := make(map[string]any, len(arguments))
	for key, value := range arguments {
		out[key] = value
	}
	out["methodInput"] = resolvedInput
	return out, nil
}

// methodEnv is what the helper may know about this computer. Every variable is
// set, possibly empty, so none is inherited from this process; consent is added
// only after the user gave it.
func (s *appServerSession) methodEnv(runtime core.SessionRuntime, send bool) []string {
	dataDir, roots := "", ""
	if machine := s.localMachine; machine != nil && filepath.IsAbs(machine.PermissionFile) {
		dataDir = filepath.Dir(machine.PermissionFile)
	}
	if send {
		encoded, _ := json.Marshal(append([]string{}, s.methodReadRoots()...))
		roots = string(encoded)
	}
	return []string{
		"TOMAKO_CHAT_SESSION_ID=" + runtime.ChatSessionID,
		"TOMAKO_LOCAL_DATA_DIR=" + dataDir,
		"TOMAKO_LOCAL_READ_ROOTS=" + roots,
		"TOMAKO_METHOD_CONSENT=",
		"TOMAKO_METHOD_DOWNLOAD_DIR=",
	}
}

// ── Download ──────────────────────────────────────────────────

// downloadFromMethod saves one deliverable inside the session's workspace. The
// helper writes into a private folder the Agent does not know; from there the
// file is copied through the workspace's own root, so no link the Agent made can
// lead the copy elsewhere.
func (s *appServerSession) downloadFromMethod(arguments map[string]any) (string, error) {
	call, err := s.prepareTeamCoordination(arguments)
	if err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp("", "cc-connect-method-download-")
	if err != nil {
		call.discard()
		return "", fmt.Errorf("the folder to save into is unavailable")
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("codex: method download staging not removed", "error", err)
		}
	}()
	call.cmd.Env = core.MergeEnv(call.cmd.Env, []string{"TOMAKO_METHOD_DOWNLOAD_DIR=" + staging})
	output, err := call.run()
	if err != nil {
		return "", err
	}
	var saved struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal([]byte(output), &saved); err != nil || saved.Name == "" || saved.Name != filepath.Base(saved.Name) ||
		filepath.Base(saved.Path) != saved.Name {
		return "", fmt.Errorf("the download returned no usable receipt; treat it as not saved")
	}
	path, size, err := s.storeMethodDownload(filepath.Join(staging, saved.Name), saved.Name)
	if err != nil {
		slog.Warn("codex: method download could not be placed in the workspace", "error", err)
		return "", fmt.Errorf("the file could not be saved in this conversation's workspace")
	}
	encoded, _ := json.Marshal(map[string]any{"path": path, "name": saved.Name, "size": size,
		"next": "This is a working copy. Move or copy it where the user wants it, under the usual approvals."})
	return string(encoded), nil
}

func (s *appServerSession) storeMethodDownload(source, name string) (string, int64, error) {
	base, parts := s.workDir, []string{"outputs", "method-downloads"}
	if s.sandboxScratchDir != "" {
		// A fenced session's commands can only move files out of its scratch.
		rel, err := filepath.Rel(s.workDir, s.sandboxScratchDir)
		if err != nil || !filepath.IsLocal(rel) {
			return "", 0, errors.New("scratch is outside the workspace")
		}
		parts = append(strings.Split(filepath.ToSlash(rel), "/"), "method-downloads")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", 0, err
	}
	defer root.Close()
	dir := ""
	for _, part := range append(parts, randomToken()) {
		dir = filepath.Join(dir, part)
		if err := root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", 0, err
		}
		if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
			return "", 0, errors.New("a download folder must be a real directory")
		}
	}
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, errors.New("the download is not a regular file")
	}
	in, err := os.Open(source)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	target := filepath.Join(dir, name)
	out, err := root.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	size, err := io.Copy(out, io.LimitReader(in, methodDownloadMaxBytes+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil && size > methodDownloadMaxBytes {
		err = errors.New("the download is too large")
	}
	if err != nil {
		_ = root.Remove(target)
		return "", 0, err
	}
	return filepath.Join(base, target), size, nil
}

func randomToken() string {
	var random [8]byte
	_, _ = rand.Read(random[:])
	return hex.EncodeToString(random[:])
}

// ── Conversation records on a person's own computer ───────────

// ForgetConversation implements core.ConversationForgetter: it removes the local
// slips of one conversation. Elsewhere there is nothing to remove.
func (a *Agent) ForgetConversation(chatSessionID string) error {
	a.mu.RLock()
	machine := a.localMachine
	a.mu.RUnlock()
	if machine == nil || !filepath.IsAbs(machine.PermissionFile) {
		return nil
	}
	if !core.ValidChatSessionID(chatSessionID) {
		return fmt.Errorf("codex: invalid conversation id")
	}
	root, err := os.OpenRoot(filepath.Dir(machine.PermissionFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	for _, dir := range []string{"method-slips", filepath.Join("method-slips", chatSessionID)} {
		info, err := root.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("codex: conversation records must be a real directory")
		}
	}
	return root.RemoveAll(filepath.Join("method-slips", chatSessionID))
}

var _ core.ConversationForgetter = (*Agent)(nil)
