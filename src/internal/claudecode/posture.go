package claudecode

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
)

// Settings holds the bytes of the Claude Code settings files on one machine. A nil entry means the
// file isn't there.
type Settings struct {
	Managed              [][]byte // managed-settings.json, then managed-settings.d/*.json in name order
	User, Project, Local []byte   // ~/.claude/settings.json, .claude/settings.json, .claude/settings.local.json
}

// Posture is the answer for one agent: whether its hook is registered so that it enforces, and
// every reason it doesn't.
type Posture struct {
	Agent   string
	Pass    bool
	Reasons []string
}

// The two hook events ascc answers. PreToolUse sees Claude's tool calls; PreSkillShellCommand sees the
// shell commands a skill or custom command runs as it loads (`!` lines), which PreToolUse never does.
const (
	EventPreToolUse        = "PreToolUse"
	EventSkillShellCommand = "PreSkillShellCommand"
)

// CheckPosture reports whether the ascc hook for agent is registered where the agent's user can't
// remove it and in a form that can't fail open: in managed settings, on every tool, in exec form,
// with "onFailure": "block", with nothing switching hooks off. It needs that registration on
// PreToolUse, and again on PreSkillShellCommand unless managed settings switch skill shell commands
// off with "disableSkillShellExecution": true. resolves says whether a hook's command is an
// executable on this machine.
//
// Anything it can't read counts against the agent: a pass is a claim, and ascc doesn't claim coverage
// it can't show. The reasons never repeat a settings value other than a matcher, because a settings
// file can hold tokens.
//
// ponytail: it reads the managed settings files only. A server-managed or MDM policy replaces them
// and can't be seen from here, and neither can the permission mode or the Claude Code version
// (FR-RT-05; PreSkillShellCommand needs 2.1.332). Callers say so next to a pass.
func CheckPosture(s Settings, agent string, resolves func(command string) bool) Posture {
	p := Posture{Agent: agent}
	skillShellOff, skillShellOn := false, false
	for _, raw := range s.Managed {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil || doc == nil {
			p.Reasons = append(p.Reasons, "a managed settings file can't be read as a JSON object, so ascc can't tell what it switches off")
			continue
		}
		// Claude Code drops a value that isn't a boolean; ascc doesn't guess, and counts it as set.
		if v, set := doc["disableAllHooks"]; set && v != false {
			p.Reasons = append(p.Reasons, "disableAllHooks is set in managed settings, which switches every hook off")
		}
		// The other way round here: only a real true switches skill shell commands off, and only when no
		// managed file sets the key to anything else, since the drop-ins merge over one another.
		if v, set := doc["disableSkillShellExecution"]; set {
			skillShellOff, skillShellOn = skillShellOff || v == true, skillShellOn || v != true
		}
	}
	p.Reasons = append(p.Reasons, hookReasons(s, EventPreToolUse, agent, resolves)...)
	if !skillShellOff || skillShellOn {
		p.Reasons = append(p.Reasons, hookReasons(s, EventSkillShellCommand, agent, resolves)...)
	}
	p.Pass = len(p.Reasons) == 0
	return p
}

// hookReasons is why agent's hook on one event doesn't enforce: the defects of the managed
// registration that has the fewest, or where the registration is instead. None means it enforces.
func hookReasons(s Settings, event, agent string, resolves func(command string) bool) []string {
	var best []string
	found := false
	for _, raw := range s.Managed {
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil { // CheckPosture has said so already
			continue
		}
		for _, defects := range registrations(doc, event, agent, resolves) {
			if !found || len(defects) < len(best) {
				best, found = defects, true
			}
		}
	}
	if found {
		return best
	}
	var elsewhere []string
	for _, layer := range []struct {
		name string
		raw  []byte
	}{{"user", s.User}, {"project", s.Project}, {"local", s.Local}} {
		var doc map[string]any
		if json.Unmarshal(layer.raw, &doc) == nil && len(registrations(doc, event, agent, nil)) > 0 {
			elsewhere = append(elsewhere, layer.name)
		}
	}
	switch {
	case len(elsewhere) > 0:
		return []string{fmt.Sprintf("the %s for agent %q is registered only in %s settings, which the agent's user can edit or switch off; register it in managed settings",
			hookName(event), agent, strings.Join(elsewhere, " and "))}
	case event == EventSkillShellCommand:
		return []string{fmt.Sprintf(`no ascc hook for agent %q is registered on PreSkillShellCommand in managed settings, and they don't set "disableSkillShellExecution": true, so the shell commands a skill runs as it loads get no decision`, agent)}
	}
	return []string{fmt.Sprintf("no ascc hook for agent %q is registered in managed settings", agent)}
}

// hookName is how a reason names the registration on one event. PreToolUse's keeps the plain name it
// had before there were two.
func hookName(event string) string {
	if event == EventPreToolUse {
		return "hook"
	}
	return event + " hook"
}

// registrations finds every handler on one event in one settings file that runs
// `ascc hook claude-code --agent <agent>`, and returns each one's defects (none when it enforces).
// Keys are matched exactly, as Claude Code matches them: "onfailure" is not "onFailure".
func registrations(doc map[string]any, event, agent string, resolves func(command string) bool) [][]string {
	var out [][]string
	asccHooks(doc, func(on, hookFor string, group, handler map[string]any, command string, exec bool) {
		if on != event || hookFor != agent {
			return
		}
		out = append(out, defects(on, agent, group, handler, command, exec, resolves))
	})
	return out
}

// asccHooks calls fn for every PreToolUse and PreSkillShellCommand handler in one settings file that
// runs `ascc hook claude-code`, with its event and the agent it speaks for ("" when the hook would
// refuse its arguments).
func asccHooks(doc map[string]any, fn func(event, agent string, group, handler map[string]any, command string, exec bool)) {
	hooks, _ := doc["hooks"].(map[string]any)
	for _, event := range []string{EventPreToolUse, EventSkillShellCommand} {
		groups, _ := hooks[event].([]any)
		eachAsccHook(groups, func(agent string, group, handler map[string]any, command string, exec bool) {
			fn(event, agent, group, handler, command, exec)
		})
	}
}

func eachAsccHook(groups []any, fn func(agent string, group, handler map[string]any, command string, exec bool)) {
	for _, g := range groups {
		group, _ := g.(map[string]any)
		handlers, _ := group["hooks"].([]any)
		for _, h := range handlers {
			handler, _ := h.(map[string]any)
			command, _ := handler["command"].(string)
			args, exec := handler["args"].([]any)
			argv := []string{command}
			for _, a := range args {
				s, _ := a.(string)
				argv = append(argv, s)
			}
			if !exec { // shell form: the shell splits the string, and the command ends at its first operator
				argv = nil
				for _, tok := range strings.Fields(command) {
					if strings.ContainsAny(tok, "|&;<>") {
						break
					}
					argv = append(argv, strings.Trim(tok, `"'`))
				}
			}
			if len(argv) >= 3 && program(strings.ReplaceAll(argv[0], `\`, "/")) == "ascc" && argv[1] == "hook" && argv[2] == "claude-code" {
				fn(hookAgent(argv[3:]), group, handler, command, exec)
			}
		}
	}
}

// defects lists what stops one registration enforcing; none means it does.
func defects(event, agent string, group, handler map[string]any, command string, exec bool, resolves func(command string) bool) []string {
	out := []string{}
	add := func(format string, a ...any) {
		out = append(out, "the managed "+hookName(event)+" for agent \""+agent+"\": "+fmt.Sprintf(format, a...))
	}
	// "*", "" and no matcher at all fire on every tool; anything else is a list or a regex.
	if m, set := group["matcher"]; set && m != "*" && m != "" {
		if s, ok := m.(string); ok {
			add(`its matcher is %q, not "*", so some tools never reach it`, s)
		} else {
			add(`its matcher isn't "*", so some tools never reach it`)
		}
	}
	if handler["type"] != "command" {
		add(`its type isn't "command"`)
	}
	if !exec {
		add(`it is in shell form (no "args"), where the shell can swallow its exit code; register it with "args"`)
	}
	if handler["onFailure"] != "block" {
		add(`"onFailure" isn't "block", so a crash, a timeout or a missing binary lets the call through`)
	}
	for _, key := range []string{"async", "asyncRewake"} {
		if v, set := handler[key]; set && v != false {
			add(`"%s" runs it in the background, where it can't block a call`, key)
		}
	}
	if _, set := handler["if"]; set {
		add(`it has an "if" filter, so it doesn't run on every call`)
	}
	if exec && resolves != nil && !resolves(command) {
		add("its command doesn't resolve to an executable on this machine, so the hook can't start")
	}
	return out
}

// hookAgent reads --agent from a hook's arguments with the same parser and the same flags as
// `ascc hook claude-code` in src/cmd/ascc/main.go, so the check and the hook can't disagree about
// whom a registration speaks for. Arguments the hook would refuse speak for nobody.
func hookAgent(args []string) string {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agent := fs.String("agent", "", "")
	for _, name := range []string{"repo", "registry", "policies", "audit"} {
		fs.String(name, "", "")
	}
	if fs.Parse(args) != nil || fs.NArg() > 0 {
		return ""
	}
	return *agent
}
