package session

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

type settingsState struct {
	// profiles caches the store's slots; activeProfile is per session (0 none).
	profiles      []QuickModelShortcut
	activeProfile int
	title         string
	titleStarted  bool
	// titleEpoch changes when the transcript is replaced (/cd), so a title
	// generated for the previous conversation is not saved on the new one.
	titleEpoch uint64
	replaceErr error
	// toolsDirty defers a RefreshToolsWhenIdle request until no turn or
	// compaction runs.
	toolsDirty bool
	// advisor caches the persisted advisor status for Info.
	advisor *AdvisorStatus
}

func (s *settingsState) snapshotInto(out *Snapshot) { out.Info.Title = s.title }

// settingsCall serializes settings changes; no runtime reconfiguration races a turn.
func (c *Controller) settingsCall(ctx context.Context, fn func() error) error {
	var result error
	err := c.call(ctx, func() {
		if c.turnSeam.isBusy() || c.compact.busy {
			result = ErrBusy
			return
		}
		result = fn()
		// Ops may fail after partially applying state (store writes, tool
		// refresh); Info always reflects what actually changed.
		c.updateInfo()
		c.publish(EvInfo, InfoEvent{Info: c.Info()})
	})
	if err != nil {
		return err
	}
	return result
}

// replaceAgent preserves the transcript and usage before handing ownership to TURN.
// The actor-only seam cannot return errors, so callers inspect replaceErr.
func (c *Controller) replaceAgent(ag *core.Agent) {
	c.settings.replaceErr = nil
	if ag == nil {
		c.settings.replaceErr = errors.New("agent builder returned nil")
		return
	}
	if old := c.turnSeam.currentAgent(); old != nil {
		ag.RestoreMessages(old.Messages())
		ag.SeedCost(old.Cost())
		ag.SeedLastTurnUsage(old.LastTurnUsage())
		// A session file seeds them too, but there may be none.
		ag.SetRetainedSkills(old.RetainedSkills())
	}
	c.settings.replaceErr = c.turnSeam.setAgent(ag)
	if c.settings.replaceErr == nil {
		// A model swap, credential reload, or rescue can change the account;
		// the next response reports the new allowance.
		c.turn.projection.Limits = provider.SubscriptionLimits{}
	}
}
func (c *Controller) swapModel(p, m string) error {
	if c.deps.AgentBuilder == nil {
		return errors.New("agent builder unavailable")
	}
	ag, actualP, actualM, err := c.deps.AgentBuilder.BuildAgentFor(p, m)
	if err != nil {
		return err
	}
	c.replaceAgent(ag)
	if c.settings.replaceErr != nil {
		return c.settings.replaceErr
	}
	c.deps.Provider, c.deps.Model = actualP, actualM
	if c.deps.SessionStore != nil {
		c.deps.SessionStore.PersistModel(actualP, actualM)
	}
	return nil
}

// SetModel builds a replacement without discarding the transcript.
func (c *Controller) SetModel(ctx context.Context, p, m string) error {
	return c.settingsCall(ctx, func() error {
		if err := c.swapModel(p, m); err != nil {
			return err
		}
		return c.autosaveModel()
	})
}

// SetReasoning persists and updates the idle agent's reasoning level; with an
// active profile it is saved into that profile instead of plain settings.
func (c *Controller) SetReasoning(ctx context.Context, level string) error {
	return c.settingsCall(ctx, func() error {
		if n := c.settings.activeProfile; n > 0 {
			level = clampReasoning(c.deps.Provider, c.deps.Model, level)
			p := c.liveProfile()
			p.Reasoning = level
			if err := c.saveProfile(n, p, false); err != nil {
				return err
			}
		} else if c.deps.SettingsStore != nil {
			if err := c.deps.SettingsStore.SetReasoning(level); err != nil {
				return err
			}
		}
		c.setLiveReasoning(level)
		return nil
	})
}

// SetFastMode validates the provider before changing runtime state.
func (c *Controller) SetFastMode(ctx context.Context, enabled bool) error {
	return c.ApplySettings(ctx, SettingsPatch{FastMode: &enabled})
}

// setSetting retains assembly's shared setting pointers, allocating only when absent.
func setSetting[T any](dst **T, src *T) {
	if src == nil {
		return
	}
	if *dst == nil {
		*dst = new(T)
	}
	**dst = *src
}

// ApplySettings changes only domain settings; orchestration remains launch-only.
func (c *Controller) ApplySettings(ctx context.Context, p SettingsPatch) error {
	return c.settingsCall(ctx, func() error {
		if p.AutoCompactThreshold != nil && !validCompactThreshold(*p.AutoCompactThreshold) {
			return fmt.Errorf("auto compact threshold %d: must be one of 0 (off), 70, 80, 85, 90, 95", *p.AutoCompactThreshold)
		}
		if p.FastMode != nil {
			if err := provider.ValidateFastMode(c.deps.Provider, *p.FastMode); err != nil {
				return err
			}
		}
		// Each persisted field updates memory right after its own write, so a
		// later failure leaves memory matching the store.
		if p.FastMode != nil {
			if n := c.settings.activeProfile; n > 0 {
				prof := c.liveProfile()
				prof.FastMode = *p.FastMode
				if err := c.saveProfile(n, prof, false); err != nil {
					return err
				}
			} else if c.deps.SettingsStore != nil {
				if err := c.deps.SettingsStore.SetFastMode(*p.FastMode); err != nil {
					return err
				}
			}
		}
		if p.AutoSubagentsEnabled != nil && c.deps.SettingsStore != nil {
			if err := c.deps.SettingsStore.SetAutoSubagents(*p.AutoSubagentsEnabled); err != nil {
				return err
			}
		}
		setSetting(&c.deps.AutoSubagentsEnabled, p.AutoSubagentsEnabled)
		if p.JailByDefault != nil && c.deps.SettingsStore != nil {
			if err := c.deps.SettingsStore.SetJailByDefault(*p.JailByDefault); err != nil {
				return err
			}
		}
		setSetting(&c.deps.JailByDefault, p.JailByDefault)
		// The default also applies to the current session immediately.
		if p.JailByDefault != nil && c.deps.Sandbox != nil {
			if *p.JailByDefault {
				c.deps.Sandbox.Lock()
			} else {
				c.deps.Sandbox.Unlock()
			}
		}
		if p.WebSearchEnabled != nil && c.deps.SettingsStore != nil {
			if err := c.deps.SettingsStore.SetWebSearchEnabled(*p.WebSearchEnabled); err != nil {
				return err
			}
		}
		setSetting(&c.deps.WebSearchEnabled, p.WebSearchEnabled)
		setSetting(&c.deps.LSPEnabled, p.LSPEnabled)
		setSetting(&c.deps.SubagentLSPEnabled, p.SubagentLSPEnabled)
		setSetting(&c.deps.AutoCompactThreshold, p.AutoCompactThreshold)
		setSetting(&c.deps.FastMode, p.FastMode)
		setSetting(&c.deps.GoalMaxTokenBudget, p.GoalMaxTokenBudget)
		if p.FastMode != nil {
			if ag := c.turnSeam.currentAgent(); ag != nil {
				ag.SetFastMode(*p.FastMode)
			}
		}
		if c.deps.ToolRefresher != nil {
			if p.WebSearchEnabled != nil {
				c.deps.ToolRefresher.SetWebSearchAvailable(*p.WebSearchEnabled)
			}
			return refreshApplied(c.deps.ToolRefresher.RefreshTools())
		}
		return nil
	})
}

// RequestToolRefresh asks the session to rebuild its tool registry and
// system prompt, e.g. after a background MCP server became ready or changed
// its tools. It never blocks: the request is handed to the actor from a
// goroutine bound to the session lifetime. Requests made while one is still
// queued coalesce into it; a request made after the queued one reached the
// actor (even mid-rebuild) queues another, so no update is lost. The rebuild
// runs when the session is idle, otherwise right after the running turn or
// compaction ends, so a turn never sees its tools change mid-flight.
func (c *Controller) RequestToolRefresh() {
	if !c.refreshQueued.CompareAndSwap(false, true) {
		return
	}
	go func() {
		err := c.post(c.actorBase, func() {
			c.refreshQueued.Store(false)
			c.settings.toolsDirty = true
			c.flushToolRefresh()
		})
		if err != nil {
			c.refreshQueued.Store(false)
			if !errors.Is(err, ErrClosed) {
				c.logger().Debug("tool refresh request dropped", "err", err)
			}
		}
	}()
}

// flushToolRefresh runs a deferred tool refresh when idle and reports the
// resulting state (actor only).
func (c *Controller) flushToolRefresh() {
	if c.applyToolRefresh() {
		c.updateInfo()
		c.publish(EvInfo, InfoEvent{Info: c.Info()})
	}
}

// applyToolRefresh is flushToolRefresh without the info, for a caller that
// publishes its own. It reports whether a refresh ran.
func (c *Controller) applyToolRefresh() bool {
	if c.isBusy() || c.compact.busy {
		return false
	}
	c.syncAdvisorStatus()
	if !c.settings.toolsDirty {
		return false
	}
	c.settings.toolsDirty = false
	if c.deps.ToolRefresher == nil {
		return false
	}
	if err := c.deps.ToolRefresher.RefreshTools(); err != nil {
		c.logger().Warn("deferred tool refresh failed", "err", err)
		// After /reload-ext the tools and prompt may be stale; say so.
		c.publish(EvNote, NoteEvent{Note: Note{Level: "error", Text: "refresh tools: " + err.Error()}})
	}
	return true
}

// validCompactThreshold matches the levels maybeAutoCompact honours.
func validCompactThreshold(v int) bool {
	switch v {
	case 0, 70, 80, 85, 90, 95:
		return true
	}
	return false
}

// refreshApplied reports a refresh failure after the setting already changed.
func refreshApplied(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("setting applied, but refresh tools: %w", err)
}

// ChangeCWD resolves relative paths against the session, never the process cwd.
func (c *Controller) ChangeCWD(ctx context.Context, path string) error {
	return c.settingsCall(ctx, func() error {
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.deps.CWD, path)
		}
		path = filepath.Clean(path)
		if !filepath.IsAbs(path) {
			return errors.New("session cwd must be absolute")
		}
		if c.deps.SessionStore == nil {
			return errors.New("session store unavailable")
		}
		if err := c.deps.SessionStore.ChangeCWD(path); err != nil {
			return err
		}
		c.deps.CWD = path
		// The store has staged a fresh agent. Do not carry the old transcript over.
		if err := c.setAgent(nil); err != nil {
			return err
		}
		// A held retry finds an empty transcript, so it sends its prompt again.
		for i := range c.turn.queue {
			c.turn.queue[i].Input.delivered = false
			c.turn.queue[i].Input.overflowCause = nil
			c.turn.queue[i].Input.overflows, c.turn.queue[i].Input.stepsUsed = 0, 0
		}
		// Reports of the old directory's work do not follow it, waiting or later.
		c.discardReports()
		c.res.newConversation()
		c.goal.waitingResidents = false
		c.turn.projection.Usage = provider.Usage{}
		c.turn.projection.ContextUsed, c.turn.projection.ContextMax = 0, 0
		c.turn.projection.Limits = provider.SubscriptionLimits{}
		// The fresh transcript gets its own title and checklist.
		c.settings.title, c.settings.titleStarted = "", false
		c.settings.titleEpoch++
		c.goal.plan = nil
		c.clearCurrentWork()
		buildErr := c.ensureAgent()
		c.refreshCurrentWork()
		c.publish(EvTitle, TitleEvent{})
		c.publish(EvPlan, PlanEvent{Plan: map[string]core.PlanUpdate{}})
		c.publish(EvMessagesReplaced, MessagesReplacedEvent{})
		// Like /clear, a new directory prepares its own pins again.
		if !c.deps.Headless {
			c.armSkillPins()
		}
		if buildErr != nil {
			return fmt.Errorf("directory changed, but adopt rebuilt agent: %w", buildErr)
		}
		if c.deps.ToolRefresher != nil {
			return refreshApplied(c.deps.ToolRefresher.RefreshTools())
		}
		return nil
	})
}

// SetJail updates session confinement without changing process state.
func (c *Controller) SetJail(ctx context.Context, b bool) error {
	return c.settingsCall(ctx, func() error {
		if c.deps.Sandbox == nil {
			return errors.New("session sandbox unavailable")
		}
		if b {
			c.deps.Sandbox.Lock()
		} else {
			c.deps.Sandbox.Unlock()
		}
		if c.deps.ToolRefresher != nil {
			return refreshApplied(c.deps.ToolRefresher.RefreshTools())
		}
		return nil
	})
}

// SetTitle persists a normalized title before publishing it.
func (c *Controller) SetTitle(ctx context.Context, title string) error {
	return c.settingsCall(ctx, func() error { return c.persistTitle(title) })
}
func (c *Controller) persistTitle(title string) error {
	title = core.NormalizeSessionTitle(strings.TrimSpace(title))
	if c.deps.SessionStore != nil {
		if err := c.deps.SessionStore.PersistTitle(title); err != nil {
			return err
		}
	}
	c.settings.title = title
	c.updateInfo()
	c.publish(EvTitle, TitleEvent{Title: title})
	return nil
}

// ToggleSkillPin uses the session cwd captured by assembly. It only edits
// preferences, so it is allowed while a turn or compaction runs; armed pins
// refresh their pending view, which consumption re-reads anyway.
func (c *Controller) ToggleSkillPin(ctx context.Context, name string, global bool) error {
	var result error
	err := c.call(ctx, func() {
		if c.deps.SkillStore == nil {
			result = errors.New("skill store unavailable")
			return
		}
		if result = c.deps.SkillStore.ToggleSkillPin(c.deps.CWD, name, global); result != nil {
			return
		}
		if c.pins.armed {
			c.refreshSkillPinsView()
			c.updateInfo()
			c.publish(EvInfo, InfoEvent{Info: c.Info()})
		}
	})
	if err != nil {
		return err
	}
	return result
}

// ReloadCredentials rebuilds through assembly, which owns credential
// resolution. The swap detaches the active profile instead of autosaving.
// When the credential is gone, the session keeps its state but sends nothing
// more with the old one.
func (c *Controller) ReloadCredentials(ctx context.Context) error {
	info := c.Info()
	return c.settingsCall(ctx, func() error {
		if err := c.swapModel(info.Provider, info.Model); err != nil {
			if errors.Is(err, provider.ErrNoCredential) && c.deps.Provider == info.Provider {
				c.signOut(err)
			}
			return err
		}
		c.settings.activeProfile = 0
		return nil
	})
}

// signOut makes every further request of the live agent fail with cause. It
// builds no agent: one built now would resolve current credentials.
func (c *Controller) signOut(cause error) {
	ag := c.turn.agent
	if ag == nil {
		return
	}
	c.cancelPrediction()
	ag.SetClient(signedOutClient{name: ag.Client.Name(), err: cause})
	c.turn.projection.Limits = provider.SubscriptionLimits{}
}

// signedOutClient is the client of a provider whose credential was removed.
type signedOutClient struct {
	name string
	err  error
}

func (c signedOutClient) Name() string { return c.name }

func (c signedOutClient) Stream(context.Context, provider.Request) (<-chan provider.Event, error) {
	return nil, c.err
}

// SupportsSidePrediction skips the best-effort requests, which could only fail.
func (signedOutClient) SupportsSidePrediction() bool { return false }
