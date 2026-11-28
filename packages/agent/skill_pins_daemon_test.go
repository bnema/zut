package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/daemonclient"
	"github.com/bnema/zut/packages/agent/session"
	"github.com/bnema/zut/packages/agent/skills"
	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
	"github.com/stretchr/testify/require"
)

// pinDaemon is a factory daemon whose provider records the last user message
// of every turn request (title requests are answered but not recorded), with a "review" skill pinned globally and project-wide
// plus an unavailable "missing" pin.
type pinDaemon struct {
	c        *daemonclient.Client
	ctx      context.Context
	cwd      string
	env      []string
	args     []string
	requests chan string
}

func newPinDaemon(t *testing.T) *pinDaemon {
	t.Helper()
	home := sessionAssemblyEnv(t)
	t.Setenv("ZUT_AGENT_SKILLS", "")
	t.Setenv("ZUT_AGENT_PROFILES", "")
	cwd := t.TempDir()
	dir := filepath.Join(cwd, ".zut", "skills", "review")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: review\ndescription: Review things.\ndisable-model-invocation: true\n---\nPINNED_INSTRUCTIONS\n"), 0o600))
	for _, pin := range []struct {
		name   string
		global bool
	}{{"review", true}, {"review", false}, {"missing", false}} {
		require.NoError(t, toggleSkillPin(cwd, pin.name, pin.global))
	}

	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// Interactive sessions title themselves from the raw first prompt.
		title := false
		for _, m := range request.Messages {
			title = title || (m.Role == "system" && strings.Contains(string(m.Content), "concise titles"))
		}
		for i := len(request.Messages) - 1; i >= 0 && !title; i-- {
			if request.Messages[i].Role == "user" {
				requests <- string(request.Messages[i].Content)
				break
			}
		}
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	td := startFactoryDaemon(t, home, daemonTestSocket(t))
	return &pinDaemon{
		c: dialTestDaemon(t, td.socket), ctx: factoryTestCtx(t), cwd: cwd,
		env:      []string{"PATH=" + os.Getenv("PATH")},
		args:     append(sessionAssemblyArgs(server), "--with-skills"),
		requests: requests,
	}
}

func (d *pinDaemon) create(t *testing.T, spec session.CreateSpec) session.Info {
	t.Helper()
	spec.CWD, spec.Env = d.cwd, d.env
	if spec.Args == nil {
		spec.Args = d.args
	}
	info, err := d.c.Create(d.ctx, spec)
	require.NoError(t, err)
	return info
}

// prompt runs one turn and returns the user message the provider received.
func (d *pinDaemon) prompt(t *testing.T, id string) string {
	t.Helper()
	require.Equal(t, "done", submitAndWait(t, d.ctx, d.c, session.ID(id)))
	select {
	case prompt := <-d.requests:
		return prompt
	default:
		t.Fatal("no provider request")
		return ""
	}
}

// requirePinnedOnce asserts the prompt carries the review body exactly once,
// followed by the user's request.
func requirePinnedOnce(t *testing.T, prompt string) {
	t.Helper()
	require.Equal(t, 1, strings.Count(prompt, "# Skill: review"), prompt)
	require.Equal(t, 1, strings.Count(prompt, "PINNED_INSTRUCTIONS"), prompt)
	require.Contains(t, prompt, `User request:\nhello`)
	require.NotContains(t, prompt, "missing")
}

// requireRawHello asserts the prompt is the raw request (after core's
// message-time annotation block).
func requireRawHello(t *testing.T, prompt string) {
	t.Helper()
	require.True(t, strings.HasSuffix(prompt, `{"type":"text","text":"hello"}]`), prompt)
	require.NotContains(t, prompt, "Pinned skills")
}

func persistedPinBodies(t *testing.T, path string) int {
	t.Helper()
	sess, messages, err := core.OpenSession(path)
	require.NoError(t, err)
	defer sess.Close()
	count := 0
	for _, m := range messages {
		if m.Role != provider.RoleUser {
			continue
		}
		for _, content := range m.Content {
			if text, ok := content.(provider.TextBlock); ok {
				count += strings.Count(text.Text, "PINNED_INSTRUCTIONS")
			}
		}
	}
	return count
}

// TestDaemonSessionPreloadsSkillPinsOnce covers headless (print, stream,
// json) and interactive daemon sessions: a fresh session folds pinned skill
// bodies into its first prompt only, a resumed one never does, and the body
// persists once.
func TestDaemonSessionPreloadsSkillPinsOnce(t *testing.T) {
	for _, headless := range []bool{true, false} {
		name := "interactive"
		if headless {
			name = "headless"
		}
		t.Run(name, func(t *testing.T) {
			d := newPinDaemon(t)
			first := d.create(t, session.CreateSpec{Headless: headless})
			if !headless {
				require.Equal(t, &session.SkillPinsInfo{
					Pending:  []session.PinnedSkill{{Name: "review", Project: true, Global: true}},
					Warnings: []string{`pinned skill "missing" is unavailable`},
				}, first.SkillPins)
			}
			requirePinnedOnce(t, d.prompt(t, first.ID))
			require.NotContains(t, d.prompt(t, first.ID), "PINNED_INSTRUCTIONS", "second prompt reloaded pins")
			require.NotEmpty(t, first.SessionPath)
			require.NoError(t, d.c.Close(d.ctx, session.ID(first.ID), "test"))

			resumed := d.create(t, session.CreateSpec{Headless: headless, ResumePath: first.SessionPath})
			require.Nil(t, resumed.SkillPins)
			snap, err := d.c.Port(session.ID(resumed.ID), false).Snapshot(d.ctx)
			require.NoError(t, err)
			require.NotEmpty(t, snap.Messages)
			require.Condition(t, func() bool {
				for _, m := range snap.Messages {
					if m.Meta[session.SkillPinsRawMetaKey] == "hello" {
						return true
					}
				}
				return false
			}, "resumed transcript preserves raw prompt")
			require.NotContains(t, d.prompt(t, resumed.ID), "PINNED_INSTRUCTIONS", "resumed prompt reloaded pins")
			require.NoError(t, d.c.Close(d.ctx, session.ID(resumed.ID), "test"))

			require.Equal(t, 1, persistedPinBodies(t, first.SessionPath), "persisted pinned bodies")
			exported, err := core.ExportSession(first.SessionPath, t.TempDir())
			require.NoError(t, err)
			saved, err := core.ReadSessionSnapshot(exported)
			require.NoError(t, err)
			require.NotEmpty(t, saved.Messages)
			require.Condition(t, func() bool {
				for _, m := range saved.Messages {
					if m.Meta[session.SkillPinsRawMetaKey] == "hello" {
						return true
					}
				}
				return false
			}, "export preserves raw prompt")
		})
	}
}

func TestDaemonSessionNoSkillDisablesPins(t *testing.T) {
	d := newPinDaemon(t)
	for _, headless := range []bool{true, false} {
		info := d.create(t, session.CreateSpec{Headless: headless, Args: append(append([]string{}, d.args...), "--no-skill")})
		require.Nil(t, info.SkillPins)
		requireRawHello(t, d.prompt(t, info.ID))
		require.NoError(t, d.c.Close(d.ctx, session.ID(info.ID), "test"))
	}
}

// /clear creates a fresh successor, which prepares pins again.
func TestDaemonClearRearmsSkillPins(t *testing.T) {
	d := newPinDaemon(t)
	first := d.create(t, session.CreateSpec{})
	requirePinnedOnce(t, d.prompt(t, first.ID))
	next, err := d.c.Clear(d.ctx, session.ID(first.ID))
	require.NoError(t, err)
	require.NotEqual(t, first.ID, next.ID)
	require.NotNil(t, next.SkillPins)
	requirePinnedOnce(t, d.prompt(t, next.ID))
}

// A malformed preferences file leaves the prompt raw (the warning is
// reported as a note and in the daemon log).
func TestDaemonSkillPinsMalformedFileKeepsPrompt(t *testing.T) {
	d := newPinDaemon(t)
	require.NoError(t, os.WriteFile(filepath.Join(config.ZutHome(), skillPinsFileName), []byte("{"), 0o600))
	info := d.create(t, session.CreateSpec{Headless: true})
	requireRawHello(t, d.prompt(t, info.ID))
}

// Pins resolve against extension-bundled skills too (sessionSkillStore).
func TestSkillPinsResolveExtensionSkills(t *testing.T) {
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("ZUT_AGENT_SKILLS", "")
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	require.NoError(t, toggleSkillPin(cwd, "ext-skill", true))
	pins, err := loadSkillPins(cwd)
	require.NoError(t, err)
	bundled := []*skills.Skill{{Name: "ext-skill", Body: "from extension", Source: "extension x"}}
	selected, warnings := pins.Resolve(userSkillSnapshot(Args{CWD: cwd, WithSkills: true}, cwd, bundled))
	require.Empty(t, warnings)
	require.Contains(t, skills.PreloadPrompt(selected, "q"), "from extension")
}
