package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Local project folders are directories on a user's own machine that the user
// granted to Tomako from the desktop app. The brand workspace keeps holding
// Tomako's private state (AGENTS.md, skills, .codex, outputs); granted folders
// are added as extra writable roots so the Agent can read, change, build and
// run the user's own code without Tomako files being written into it.

// desktopMCPServerPrefix names the MCP servers the desktop app declares in its
// Codex home; only these are inherited into brand workspaces (and stripped
// from a workspace's own trust section so a sync never duplicates them).
const desktopMCPServerPrefix = "tomako_desktop_"

// pointedFilesNote keeps the granted folders from reading as the only files an Agent may open: they are where it
// works and writes, while a file the person points to anywhere on their computer is read the way Codex reads it.
const pointedFilesNote = "A file or folder the user points you to elsewhere on this computer (a path in their message, an export in Downloads) " +
	"is theirs to share: read it directly under the current permission mode, as Codex does, and do not ask them to upload or attach it again. " +
	"The granted folders are where you work and write; changing files outside them follows the permission mode.\n\n"

// parseLocalProjectDirs accepts the TOML list from
// [projects.agent.options] local_project_dirs and keeps only existing absolute
// directories, resolved to their real path so sandbox rules match.
func parseLocalProjectDirs(raw any) ([]string, error) {
	var items []string
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case []string:
		items = v
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("codex: local_project_dirs must be a list of paths")
			}
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("codex: local_project_dirs must be a list of paths")
	}
	seen := make(map[string]bool, len(items))
	dirs := make([]string, 0, len(items))
	for _, item := range items {
		dir := strings.TrimSpace(item)
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("codex: local project folder %q must be an absolute path", dir)
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, fmt.Errorf("codex: local project folder %q: %w", dir, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("codex: local project folder %q: %w", dir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("codex: local project folder %q is not a directory", dir)
		}
		if resolved == "/" || resolved == filepath.Dir(resolved) {
			return nil, fmt.Errorf("codex: refusing to grant the filesystem root")
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		dirs = append(dirs, resolved)
	}
	return dirs, nil
}

// localMachine describes the user's computer when cc-connect runs inside the
// Tomako desktop app. The app writes these options; a cloud host never does.
type localMachine struct {
	// projectDirs are the folders the Agent may change, as the agent was configured.
	projectDirs     []string
	Name            string // the computer's name, e.g. "MacBook-Pro"
	System          string // e.g. "macOS 15.6"
	ComputerControl bool   // the tomako_desktop_computer MCP server is declared
	// PermissionFile is where the desktop app keeps the person's permission
	// mode; it is read on every turn, so only someone at this computer sets it.
	PermissionFile string
	// UserCodexHome is the person's own Codex home (~/.codex); their skills and
	// global AGENTS.md are linked into each brand's Codex home, as their Codex
	// would load them.
	UserCodexHome string
	// SubscriptionCodex is OpenAI's unmodified Codex binary the desktop app
	// found or ships, for conversations on the person's own ChatGPT plan
	// (see subscription.go). Empty when this computer offers none.
	SubscriptionCodex string
	// UserClaudeHome is the person's own claude home (~/.claude) and
	// SubscriptionClaude Anthropic's unmodified claude the desktop app
	// downloaded, for conversations on the person's own Claude plan.
	UserClaudeHome     string
	SubscriptionClaude string
}

// parseLocalMachine reads local_machine_name, local_machine_system and
// local_computer_control from [projects.agent.options]. Without a name this is
// not a desktop machine and it returns nil.
func parseLocalMachine(opts map[string]any) *localMachine {
	name, _ := opts["local_machine_name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	system, _ := opts["local_machine_system"].(string)
	control, _ := opts["local_computer_control"].(bool)
	permissions, _ := opts["local_permission_file"].(string)
	userCodexHome, _ := opts["local_user_codex_home"].(string)
	subscriptionCodex, _ := opts["local_subscription_codex"].(string)
	userClaudeHome, _ := opts["local_user_claude_home"].(string)
	subscriptionClaude, _ := opts["local_subscription_claude"].(string)
	return &localMachine{Name: name, System: strings.TrimSpace(system), ComputerControl: control,
		PermissionFile: strings.TrimSpace(permissions), UserCodexHome: strings.TrimSpace(userCodexHome),
		SubscriptionCodex: strings.TrimSpace(subscriptionCodex), UserClaudeHome: strings.TrimSpace(userClaudeHome),
		SubscriptionClaude: strings.TrimSpace(subscriptionClaude)}
}

var accountHomeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// accountCodexHome is the one Codex home of an account on this computer: its
// conversation records and working memory, shared by every product the account
// works on, as ~/.codex is for Codex. It lies beside the app's state file, like
// turnChangesDir. Brand workspaces keep the product's own files (outputs, saved
// facts). Portal names the account on the trusted runtime lane; without it the
// conversation keeps its brand home.
func (m *localMachine) accountCodexHome(userID string) string {
	if m == nil || !filepath.IsAbs(m.PermissionFile) || !accountHomeName.MatchString(userID) {
		return ""
	}
	return filepath.Join(filepath.Dir(m.PermissionFile), "accounts", userID)
}

// desktopMemoryModel is the catalog model Codex's background memory work names. Portal's
// desktop memory lane signs the call and decides the model that runs it
// (Tomako-portal DesktopMemoryLane); this name only gives Codex the model's limits.
const desktopMemoryModel = "tomako/deepseek-v4-flash-vision-exp"

// usesAccountHome reports whether home is one of this machine's account Codex homes,
// where Codex keeps the account's working memory.
func (m *localMachine) usesAccountHome(home string) bool {
	if m == nil || !filepath.IsAbs(m.PermissionFile) || home == "" {
		return false
	}
	home = filepath.Clean(home)
	return filepath.Dir(home) == filepath.Join(filepath.Dir(m.PermissionFile), "accounts") &&
		accountHomeName.MatchString(filepath.Base(home))
}

// memoryArgs turn on Codex's working memory for a conversation in an account home: after
// a conversation has been idle for a while Codex summarises it, and later conversations
// start with what was learned, as in the Codex app.
func memoryArgs() []string {
	return []string{"-c", "features.memories=true",
		"-c", fmt.Sprintf("memories.extract_model=%q", desktopMemoryModel),
		"-c", fmt.Sprintf("memories.consolidation_model=%q", desktopMemoryModel)}
}

// adoptThread makes a conversation started under another Codex home resumable
// from home. The record is linked, not moved, so an older app still finds it.
func adoptThread(home, previousHome, threadID string) error {
	if home == "" || previousHome == "" || threadID == "" || threadID == core.ContinueSession ||
		filepath.Clean(home) == filepath.Clean(previousHome) || findSessionFile(threadID, home) != "" {
		return nil
	}
	source := findSessionFile(threadID, previousHome)
	if source == "" {
		return nil
	}
	relative, err := filepath.Rel(previousHome, source)
	if err != nil {
		return err
	}
	target := filepath.Join(home, relative)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	if err := os.Link(source, target); err == nil || os.IsExist(err) {
		return nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return writeFileAtomic(target, data, 0o600)
}

// Link skills into this local brand only. Preserve existing user entries,
// including when two desktop sessions initialize concurrently.
func linkDesktopSkills(codexHome, source string) error {
	entries, err := os.ReadDir(source)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := filepath.Join(codexHome, "skills")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		err = os.Symlink(filepath.Join(source, name), filepath.Join(dir, name))
		if err != nil && !os.IsExist(err) {
			return err
		}
	}
	return nil
}

// linkUserCodexAssets makes the person's own Codex skills and global AGENTS.md
// visible in a brand's Codex home. Existing entries are never replaced, so
// Tomako's own files win; nothing is copied, so edits in ~/.codex apply at once.
func linkUserCodexAssets(codexHome, userCodexHome string) error {
	if codexHome == "" || userCodexHome == "" || !filepath.IsAbs(userCodexHome) {
		return nil
	}
	if same, _ := filepath.Abs(codexHome); same == filepath.Clean(userCodexHome) {
		return nil
	}
	if err := linkDesktopSkills(codexHome, filepath.Join(userCodexHome, "skills")); err != nil {
		return err
	}
	agents := filepath.Join(userCodexHome, "AGENTS.md")
	if info, err := os.Stat(agents); err == nil && !info.IsDir() {
		target := filepath.Join(codexHome, "AGENTS.md")
		if _, err := os.Lstat(target); os.IsNotExist(err) {
			if err := os.Symlink(agents, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// Permission modes of a desktop conversation, the same three as Codex.
const (
	permissionReadOnly   = "read-only"   // reads freely; every change or command outside asks
	permissionWorkspace  = "workspace"   // edits in the working folder run; anything beyond is reviewed first
	permissionFullAccess = "full-access" // no sandbox, never asks
)

// permissionMode reads the person's current mode; anything unreadable is the
// default, never a wider mode.
func (m *localMachine) permissionMode() string {
	return m.permissionModeFor("")
}

// permissionModeFor is the mode one conversation runs under. A one-click task
// the person started on this computer (tracking setup, docs/product/tracking-setup-flow.md)
// grants its own conversation full access until the grant expires, so the task
// runs to the end without approval cards; the app writes the grant into the same
// file, only from its own window. A person who chose read-only keeps it.
func (m *localMachine) permissionModeFor(chatSessionID string) string {
	if m == nil || m.PermissionFile == "" {
		return permissionWorkspace
	}
	data, err := os.ReadFile(m.PermissionFile)
	if err != nil {
		return permissionWorkspace
	}
	var state struct {
		PermissionMode string           `json:"permissionMode"`
		SessionGrants  map[string]int64 `json:"sessionGrants"`
	}
	if json.Unmarshal(data, &state) != nil {
		return permissionWorkspace
	}
	switch state.PermissionMode {
	case permissionReadOnly, permissionFullAccess:
		return state.PermissionMode
	}
	if id := strings.TrimSpace(chatSessionID); id != "" {
		if until, ok := state.SessionGrants[id]; ok && time.Now().UnixMilli() < until {
			return permissionFullAccess
		}
	}
	return permissionWorkspace
}

// localTurnPolicy returns Codex's approval policy and sandbox policy for a
// desktop turn under the person's current mode.
func localTurnPolicy(mode string, writableRoots []string) (string, map[string]any) {
	switch mode {
	case permissionReadOnly:
		return "on-request", map[string]any{"type": "readOnly", "networkAccess": false}
	case permissionFullAccess:
		return "never", map[string]any{"type": "dangerFullAccess"}
	default:
		roots := append([]string{}, writableRoots...)
		return "on-request", map[string]any{"type": "workspaceWrite", "writableRoots": roots, "networkAccess": false}
	}
}

// localApprovalsReviewer says who answers Codex's approval requests on a desktop
// turn. In the default mode Codex's own automatic review judges each step against
// what the person asked for, so routine steps (the Agent's own temporary files, a
// public page, a local preview) never stop their task; a risky one is refused and
// the Agent asks in the conversation. A person who chose to see every step does.
func localApprovalsReviewer(mode string) string {
	if mode == permissionWorkspace {
		return "auto_review"
	}
	return "user"
}

// resolveWorkingDir returns the directory a turn runs in. On a desktop machine
// a conversation may name a folder; it must lie inside a folder the user
// granted on this computer, whatever the cloud sent. Elsewhere, and without a
// folder, the turn runs in the brand workspace (fallback).
func resolveWorkingDir(machine *localMachine, granted []string, requested, fallback string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" || machine == nil {
		return fallback, nil
	}
	if !filepath.IsAbs(requested) {
		return "", fmt.Errorf("codex: the conversation's folder %q is not an absolute path", requested)
	}
	resolved, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", fmt.Errorf("codex: the conversation's folder %q is not on this computer", requested)
	}
	for _, dir := range granted {
		if resolved == dir || strings.HasPrefix(resolved, dir+string(filepath.Separator)) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("codex: the folder %q is not granted to Tomako on this computer", requested)
}

// turnWorkingDir resolves this session's folder for the current turn.
func (s *appServerSession) turnWorkingDir() (string, error) {
	s.runtimeMu.RLock()
	requested := s.runtime.WorkingDir
	s.runtimeMu.RUnlock()
	return resolveWorkingDir(s.localMachine, s.localProjectDirs, requested, s.workDir)
}

// turnCwd is turnWorkingDir for request parameters; an ungranted folder was
// already refused before the turn started, so it falls back to the workspace.
func (s *appServerSession) turnCwd() string {
	if dir, err := s.turnWorkingDir(); err == nil {
		return dir
	}
	return s.workDir
}

// localMachineInstructions tells the Agent it runs on the user's own computer,
// which folders it may change and how to operate the computer. workingDir is
// the conversation's chosen folder ("" when it works in Tomako's workspace)
// and stateDir is Tomako's own workspace. It is prepended to the
// application's developer instructions on every turn.
func localMachineInstructions(machine *localMachine, dirs []string, workingDir, stateDir, recordsDir string) string {
	if machine == nil && len(dirs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# This conversation runs on the user's own computer\n\n")
	if machine != nil {
		b.WriteString("You are running inside the Tomako desktop app on the user's computer \"")
		b.WriteString(machine.Name)
		b.WriteString("\"")
		if machine.System != "" {
			b.WriteString(" (")
			b.WriteString(machine.System)
			b.WriteString(")")
		}
		b.WriteString(". Commands you run, files you read and anything you see on screen are on this computer, not on a Tomako server. ")
		b.WriteString("If the user asks where you run, say so plainly and name the computer.\n\n")
	} else {
		b.WriteString("This conversation runs on the user's own computer.\n\n")
	}

	if workingDir != "" {
		b.WriteString("## Working folder\n\n")
		b.WriteString("The user opened this conversation in the folder ")
		b.WriteString(workingDir)
		b.WriteString(". It is your current directory: read, search and change the files there as you would in Codex or Claude Code, run the project's own commands from it, and refer to files by their path in it. ")
		if stateDir != "" {
			b.WriteString("Put Tomako's own outputs and notes under ")
			b.WriteString(filepath.Join(stateDir, "outputs"))
			b.WriteString(", not in this folder.")
		}
		b.WriteString("\n\n")
	}

	b.WriteString("## Project folders\n\n")
	if len(dirs) == 0 {
		b.WriteString("The user has not granted any project folder yet. When a request needs changes in their project, ")
		b.WriteString("ask them to start a conversation in that folder with the folder button below the message box, ")
		b.WriteString("or to grant it from the menu bar: 本机 → 添加项目文件夹…, then continue once they have. ")
		b.WriteString("Do not go looking through the rest of their disk for a project they have not pointed you to.\n\n")
		b.WriteString(pointedFilesNote)
	} else {
		b.WriteString("The user granted you these project folders:\n\n")
		for _, dir := range dirs {
			b.WriteString("- ")
			b.WriteString(dir)
			b.WriteString("\n")
		}
		b.WriteString("\nWhen the user's request concerns their product's code, site or deployment, work directly in these folders: read the code, make the change, run the project's own build and tests, and show the result. ")
		b.WriteString("Use the project's own tooling and conventions. Commands that need the network or reach outside these folders (installing packages, git push, deploying) go through the current permission mode; ")
		b.WriteString("when one needs the user's approval, say in one plain sentence what it does and what it changes. Never delete the user's files or rewrite git history unless the user asked for exactly that. ")
		b.WriteString("Keep Tomako's own files (outputs, notes) out of the user's folders.\n\n")
		b.WriteString(pointedFilesNote)
		b.WriteString("A process put in the background of a command (`&`, `nohup`) is stopped when that command returns. To leave a dev server or watcher running, start it as its own command: the command tool returns after its yield time and the process keeps running. Confirm in a later command that it is still up before saying it is started.\n\n")
	}

	if machine != nil && recordsDir != "" {
		b.WriteString("## Earlier conversations on this computer\n\n")
		b.WriteString("Every conversation Tomako ran on this computer for this account is recorded under ")
		b.WriteString(recordsDir)
		b.WriteString(" (one .jsonl file per conversation, in folders by date), whichever product it was for. ")
		b.WriteString("When the user refers to something made, run or decided here before and the granted folders do not settle it, search those records before asking.\n\n")
	}

	if machine != nil && machine.ComputerControl {
		b.WriteString("## Operating the computer\n\n")
		b.WriteString("For a simple launch on this Mac, call mcp__tomako_desktop_computer__computer_open_app({name, url?, title?}) directly. Pass an HTTP(S) url for an ordinary link in a named browser. Launch acceptance alone does not verify loading. ")
		b.WriteString("For work inside an app or a specific tab, window or profile, start with mcp__tomako_desktop_computer__app_inspect({app, window?, title?}). Use a short localized step title. If focus must never change, avoid launches and foreground retries. Check for a local app before treating a product name or \"my X\" as a website. ")
		b.WriteString("Use the target application's returned control IDs with app_press or app_set_value, app_key for Return, Escape or shortcuts to that app, and app_menu for menu commands such as save. Before reporting a change as done, check the app's own result or the file: a field showing new text is not the change being made. ")
		b.WriteString("Global mouse and keyboard input is not offered on this computer. Work in the background first; when a step demonstrably did not take effect there and switching is allowed, repeat that one step with foreground: true, which brings the window forward for the step and returns the user to their app. Do not ask first and do not start in the foreground. ")
		b.WriteString("Files are changed with commands, not through app windows: an edit in a background document window is not saved to disk, and Finder does not rename through its window. Rename, move or edit files in the granted folders with commands, and confirm on disk before reporting it done. ")
		b.WriteString("When the app ships its own command-line tool for the job (for example inside its bundle), prefer it over operating windows; if it needs a setting turned on in the app, tell the user which setting instead of working around it. ")
		b.WriteString("Find what the user names inside the target app's own interface. If no item matches exactly, show the closest names you saw there and ask which one they mean (spoken requests often mishear names); do not search the disk, other apps or the web for it. ")
		b.WriteString("Never read other apps' private data to work around a missing item or control: browser history, cookies, chat or mail stores, keychains. Do not script other apps through System Events or AppleScript. ")
		b.WriteString("Never type passwords, payment or identity details, and never send, publish, buy or delete anything unless the user asked for exactly that in this conversation. ")
		b.WriteString("App controls require Accessibility. Screen Recording is optional unless taking screenshots. Never bring an app forward with open -a, osascript activate, shortcuts or clicks as a workaround.")
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *localMachine) withProjectDirs(dirs []string) *localMachine {
	if m != nil {
		m.projectDirs = dirs
	}
	return m
}
