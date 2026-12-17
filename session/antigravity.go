package session

// Antigravity's stream-json session protocol over the stdio of
// `agy -p= --input-format=stream-json --output-format=stream-json`. Every flag
// and frame shape here was checked against agy 0.2.2 / Antigravity 1.4.0:
//
//   - `-p=` is required with `=`, because commander parses `-p [prompt]` with
//     an optional argument and otherwise consumes the following flag as the
//     prompt text.
//   - On startup, before any stdin line is read, agy emits a single `init`
//     event on stdout carrying `conversation_id` and `init.model`, `init.cwd`,
//     `init.tools` and `init.permission_mode`.
//   - When `--conversation=<id>` names a conversation agy does not have, agy
//     warns on stderr and creates a fresh conversation with a new
//     `conversation_id`. A resumed session checks that `init.conversation_id`
//     matches the reference's ID and reports `errConversationGone` when it does
//     not.
//   - When `--model=<id>` is not honoured by the login or installation, agy
//     substitutes its default model in `init.model`; `initializeAntigravity`
//     checks `init.model` against `Options.Model` before any prompt is sent.
//   - Each user turn is sent as `{"event":"user","message":{"content":...}}`
//     and streams `step_update` events followed by a terminal `result` event.
//
// Rechecked against agy 1.5.32:
//
//   - `--conversation=<id>` naming a conversation agy does not have is now
//     refused, before agy looks for a login: no `init`, one `result` with
//     status ERROR whose `conversation_id` is the ID asked for, and exit
//     status 1. That echoed ID is what marks the conversation as gone. A
//     logged-out agy fails with an empty `conversation_id`, whether or not it
//     holds the conversation, so it is never mistaken for one.
//
// Rechecked against agy 1.4.2:
//
//   - `--mode` accepts accept-edits, auto and plan. Its default, which `init`
//     reports as `request-review`, is not a `--mode` value: agy warns and
//     carries on in its configured default. So request-review passes no flag,
//     and `init.permission_mode` must name the policy before any prompt.
//   - In request-review, a tool that needs approval is auto-denied, never
//     held for an answer; the result lists it in `denied_actions`.
//   - A result's usage covers every turn of the conversation so far. A turn's
//     settled usage is the sum of its own agent_response steps.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	harness "github.com/shhac/lib-agent-harness"
	"github.com/shhac/lib-agent-harness/internal/nativecli"
)

func antigravityArgs(o Options, nativeID string, resuming bool) []string {
	args := []string{"-p=", "--input-format=stream-json", "--output-format=stream-json"}
	if o.Policy.AntigravityPermission != AntigravityRequestReview {
		args = append(args, "--mode="+o.Policy.AntigravityPermission)
	}
	if resuming {
		args = append(args, "--conversation="+nativeID)
	}
	if o.Model != "" {
		args = append(args, "--model="+o.Model)
	}
	if o.Effort != "" {
		args = append(args, "--effort="+o.Effort)
	}
	return args
}

func normalizeAntigravityPolicy(o Options) (Options, error) {
	switch o.Policy.AntigravityPermission {
	case "":
		o.Policy.AntigravityPermission = AntigravityRequestReview
	case AntigravityRequestReview, AntigravityAcceptEdits, AntigravityAuto, AntigravityPlan:
	default:
		return o, refuse(o, "policy", RefusedPolicy, "invalid Antigravity permission policy")
	}
	return o, nil
}

// antigravityManaged is what an Antigravity session neither inherits nor
// accepts as an addition: provider credentials and endpoint/telemetry switches.
func antigravityManaged(key string) bool {
	upper := strings.ToUpper(key)
	return strings.HasPrefix(upper, "ANTIGRAVITY_") ||
		strings.HasPrefix(upper, "GEMINI_") ||
		strings.HasPrefix(upper, "GOOGLE_GENAI_") ||
		upper == "GOOGLE_API_KEY" ||
		strings.HasPrefix(upper, "AGY_") ||
		strings.HasPrefix(upper, "JETSKI_")
}

func antigravityOverrides(_ Options, env []string) []string {
	return nativecli.Override(env, nativecli.AntigravityReducedTelemetry...)
}

// antigravityDialect is Antigravity's stream-json wire: every incoming frame is
// an event (`init`, `step_update`, `error`, `result`), with no JSON-RPC request
// or reply correlation.
func antigravityDialect(Policy) dialect {
	return dialect{
		envelope: func(_ string, method string, params map[string]any) map[string]any {
			m := cloneMap(params)
			m["event"] = method
			return m
		},
		parseReply: func(map[string]json.RawMessage) (string, response, bool, error) {
			return "", response{}, false, nil
		},
		answer: func(map[string]json.RawMessage) (map[string]any, bool) {
			return nil, false
		},
	}
}

type antigravityInitState struct {
	conversationID string
	model          string
	permissionMode string
	// refused is the conversation agy named in a result that ended startup
	// before any init.
	refused string
	err     error
}

func parseAntigravityInit(m map[string]json.RawMessage) antigravityInitState {
	var r struct {
		ConversationID string `json:"conversation_id"`
		Init           *struct {
			Model          string `json:"model"`
			PermissionMode string `json:"permission_mode"`
		} `json:"init"`
	}
	if json.Unmarshal(mustMarshal(m), &r) != nil || r.ConversationID == "" || r.Init == nil {
		return antigravityInitState{err: ErrProtocol}
	}
	return antigravityInitState{
		conversationID: r.ConversationID,
		model:          r.Init.Model,
		permissionMode: r.Init.PermissionMode,
	}
}

// antigravityStartupRefusal reads the conversation a failed result names. The
// result's error is agy's prose and is never read.
func antigravityStartupRefusal(m map[string]json.RawMessage) (string, bool) {
	var r struct {
		Result *struct {
			ConversationID string `json:"conversation_id"`
			Status         string `json:"status"`
		} `json:"result"`
	}
	if json.Unmarshal(mustMarshal(m), &r) != nil || r.Result == nil || r.Result.Status != "ERROR" || r.Result.ConversationID == "" {
		return "", false
	}
	return r.Result.ConversationID, true
}

func (s *Session) antigravityInitChan() chan antigravityInitState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.antigravityInit == nil {
		s.antigravityInit = make(chan antigravityInitState, 1)
	}
	return s.antigravityInit
}

// observeAntigravityInit takes agy's init, and a failed result that arrives
// in its place. A result after init belongs to a turn and is left to it.
func (s *Session) observeAntigravityInit(m map[string]json.RawMessage) bool {
	state, startup := antigravityInitState{}, false
	switch str(m, "event") {
	case "init":
		state, startup = parseAntigravityInit(m), true
	case "result":
		s.mu.Lock()
		started := s.antigravityStarted
		s.mu.Unlock()
		if started {
			return false
		}
		state.refused, startup = antigravityStartupRefusal(m)
	}
	if !startup {
		return false
	}
	s.mu.Lock()
	s.antigravityStarted = true
	s.mu.Unlock()
	select {
	case s.antigravityInitChan() <- state:
	default:
	}
	return true
}

func (s *Session) initializeAntigravity(ctx context.Context, resume bool) error {
	var state antigravityInitState
	select {
	case state = <-s.antigravityInitChan():
	case <-s.done:
		return s.transportFailure()
	case <-ctx.Done():
		return ctx.Err()
	}
	if state.err != nil {
		return state.err
	}
	s.mu.Lock()
	expectedID := s.ref.ID
	s.mu.Unlock()
	if state.refused != "" {
		if resume && state.refused == expectedID {
			return fmt.Errorf("%w: %w", errConversationGone, ErrRejected)
		}
		// Any other startup refusal is explained by how the harness exits.
		select {
		case <-s.done:
			return s.transportFailure()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if resume && state.conversationID != expectedID {
		return fmt.Errorf("%w: %w", errConversationGone, ErrRejected)
	}
	if s.options.Model != "" && state.model != s.options.Model {
		return &CapabilityError{Engine: harness.Antigravity, Code: CapabilityChangedModel, Phase: BeforeFirstPrompt}
	}
	if state.permissionMode != s.options.Policy.AntigravityPermission {
		return &CapabilityError{Engine: harness.Antigravity, Code: CapabilityChangedPermissionMode, Phase: BeforeFirstPrompt}
	}
	s.mu.Lock()
	s.ref.ID = state.conversationID
	s.mu.Unlock()
	return nil
}

func (s *Session) startAntigravityTurn(request, _ context.Context, _ *Turn, _ Ref, in Input) error {
	return s.transport.send(request, map[string]any{
		"event":   "user",
		"message": map[string]any{"content": in.Text},
	})
}

func (s *Session) interruptAntigravity(context.Context, string) error {
	return s.notOffered("interrupt", func(c Capabilities) harness.Capability { return c.Interrupt })
}

func (s *Session) steerAntigravity(context.Context, *Turn, string, Input) (SteerResult, error) {
	return SteerResult{}, s.notOffered("steer", func(c Capabilities) harness.Capability { return c.Steer })
}
