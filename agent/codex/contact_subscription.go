package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Both official desktop programs can return a schema-constrained result without
// running an interactive Tomako session. The desktop reports available models
// separately; a subscription is checked again for its owner at dispatch.
func (a *Agent) SupportsContactSubscription() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.localMachine
	return m != nil && a.permissionsProfile == "" && filepath.IsAbs(m.PermissionFile) &&
		(filepath.IsAbs(m.SubscriptionCodex) || filepath.IsAbs(m.SubscriptionClaude))
}

func (a *Agent) StartContactSubscription(ctx context.Context, r core.SessionRuntime) (core.AgentSession, error) {
	if !r.UsesSubscription() || r.IsolationKey == "" || core.ValidateIsolationKey(r.IsolationKey) != nil ||
		r.SealKey != "" || r.Sealed || r.SealResume || r.WorkingDir != "" ||
		len(r.OutputSchema) == 0 || core.ValidateOutputSchema(r.OutputSchema) != nil ||
		strings.TrimSpace(r.DeveloperInstructions) == "" || core.ValidateDeveloperInstructions(r.DeveloperInstructions) != nil {
		return nil, errors.New("codex: invalid contact draft runtime")
	}
	a.mu.Lock()
	m, profile := a.localMachine, a.permissionsProfile
	a.mu.Unlock()
	sub, err := m.subscriptionFor(r, profile)
	if err != nil {
		return nil, core.ErrContactPlanUnavailable
	}
	ctx, cancel := context.WithCancel(ctx)
	return &contactDraft{ctx: ctx, cancel: cancel, plan: sub, owner: r.UserID, scope: r.IsolationKey,
		instructions: r.DeveloperInstructions, schema: bytes.Clone(r.OutputSchema), events: make(chan core.Event, 2)}, nil
}

// No brand history, credentials, computer tools or interactive commands are
// inherited. Only the vendor's CLI sees its own normal sign-in location.
type contactDraft struct {
	ctx                        context.Context
	cancel                     context.CancelFunc
	plan                       *subscriptionSession
	owner, scope, instructions string
	schema                     json.RawMessage
	events                     chan core.Event
	started                    atomic.Bool
}

func (s *contactDraft) SetSessionRuntime(r core.SessionRuntime) error {
	if !r.UsesSubscription() || r.IsolationKey != s.scope || r.UserID != s.owner ||
		r.SubscriptionHarness != s.plan.harness || r.ExecutionModel() != s.plan.model ||
		r.WorkingDir != "" || r.Sealed || r.SealKey != "" || r.SealResume ||
		r.DeveloperInstructions != s.instructions || !bytes.Equal(r.OutputSchema, s.schema) {
		return errors.New("codex: contact draft scope changed")
	}
	return nil
}

func (s *contactDraft) SupportsDeveloperInstructions() bool { return true }
func (s *contactDraft) SupportsOutputSchema() bool          { return true }

// Keep the engine from prepending capability tokens to the model's prompt.
func (s *contactDraft) SupportsToolAuthority() bool { return true }
func (s *contactDraft) CurrentSessionID() string    { return "" }
func (s *contactDraft) Alive() bool                 { return s.ctx.Err() == nil }
func (s *contactDraft) Close() error                { s.cancel(); return nil }
func (s *contactDraft) Events() <-chan core.Event   { return s.events }
func (s *contactDraft) RespondPermission(string, core.PermissionResult) error {
	return errors.New("codex: contact drafts have no interactive tools")
}

func (s *contactDraft) Send(prompt string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if len(images)+len(files) != 0 || !s.Alive() || !s.started.CompareAndSwap(false, true) {
		return errors.New("codex: expected a single contact text request")
	}
	go func() {
		defer close(s.events)
		body, err := s.run(prompt)
		if err != nil {
			s.events <- core.Event{Type: core.EventError, Error: err, Done: true}
			return
		}
		s.events <- core.Event{Type: core.EventText, Content: string(body), ResponseSource: "native_final"}
		s.events <- core.Event{Type: core.EventResult, Done: true}
	}()
	return nil
}

func (s *contactDraft) run(prompt string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "tomako-draft-")
	if err != nil {
		return nil, core.ErrContactPlanUnavailable
	}
	defer os.RemoveAll(dir)
	var args []string
	var output bytes.Buffer
	env := []string{"TMPDIR=" + dir}
	for _, k := range []string{"HOME", "PATH", "LANG", "USER", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "SSL_CERT_FILE"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if s.plan.claude() {
		if !s.plan.own {
			env = append(env, "CLAUDE_CONFIG_DIR="+s.plan.home)
		}
		env = append(env, "DISABLE_AUTOUPDATER=1")
		args = []string{"--print", "--restricted", "--tools", "", "--strict-mcp-config", "--disable-slash-commands",
			"--no-session-persistence", "--model", s.plan.model, "--system-prompt", s.instructions,
			"--output-format", "json", "--json-schema", string(s.schema)}
	} else {
		schema := filepath.Join(dir, "schema.json")
		if err := os.WriteFile(schema, s.schema, 0600); err != nil {
			return nil, core.ErrContactPlanUnavailable
		}
		env = append(env, "CODEX_HOME="+s.plan.home)
		args = []string{"exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check",
			"--sandbox", "read-only", "--model", s.plan.model, "--output-schema", schema,
			"-c", "developer_instructions=" + strconv.Quote(s.instructions), "-c", "project_doc_max_bytes=0",
			"-c", "web_search=\"disabled\""}
		for _, feature := range []string{"shell_tool", "unified_exec", "hooks", "apps", "plugins", "memories", "view_image", "image_generation", "multi_agent"} {
			args = append(args, "--disable", feature)
		}
		args = append(args, "-")
	}
	cmd := exec.CommandContext(s.ctx, s.plan.binary, args...)
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout = dir, env, strings.NewReader(prompt), &output
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	if s.ctx.Err() != nil {
		return nil, s.ctx.Err()
	}
	// Never expose CLI output as an error or decide who pays from customer text.
	if err != nil {
		return nil, core.ErrContactPlanUnavailable
	}
	result := bytes.TrimSpace(output.Bytes())
	if s.plan.claude() {
		var envelope struct {
			CouldNotRun bool            `json:"is_error"`
			Result      json.RawMessage `json:"structured_output"`
		}
		if err := json.Unmarshal(result, &envelope); err != nil || envelope.CouldNotRun {
			return nil, core.ErrContactPlanUnavailable
		}
		result = envelope.Result
	}
	if len(result) == 0 || result[0] != '{' || !json.Valid(result) {
		return nil, errors.New("codex: invalid contact draft output")
	}
	return result, nil
}
