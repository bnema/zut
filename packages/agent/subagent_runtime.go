package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/agent/extensions"
	"github.com/bnema/zut/packages/agent/mcp"
	"github.com/bnema/zut/packages/agent/subagents"
	"github.com/bnema/zut/packages/agent/tools"
	"github.com/bnema/zut/packages/core"
	"github.com/google/uuid"
)

const residentRuntimeScopePrefix = subagents.RuntimeScopePrefix

// subagentRuntime owns the manager-facing runtime assembled around a host
// session. Every injected manager tool shares the same resident manager,
// model/provider selection, profile root, policy, and shutdown lifecycle.
type subagentRuntime struct {
	resident *subagents.ResidentManager
	args     Args
	root     string

	provider string
	// credentialProvider is immutable: an explicit CLI key belongs to the
	// provider resolved when this runtime was assembled, not to later UI
	// provider selections.
	credentialProvider string
	model              string
	reasoning          string
	baseURL            string
	insecureTLS        bool
	fastMode           bool
	repoRoot           string
	contextWindow      int
	// codemode is the parent session's current codemode tool, if any.
	codemode core.Tool

	activeProvider  func() string
	activeModel     func() string
	activeReasoning func() string

	webSearchPolicy subagents.WebSearchPolicy
	policy          subagents.SubagentPolicy
	activeSession   string
	sessionScope    []string
	runtimeScopeID  string // immutable; used only when there is no active session
	webSearchGuard  *webSearchSessionGuard
	browsingStore   *tools.BrowsingStore

	settingsMu sync.RWMutex
	closeMu    sync.Mutex
	closed     bool
}

type subagentRuntimeConfiguration struct {
	provider        string
	model           string
	baseURL         string
	insecureTLS     bool
	fastMode        bool
	repoRoot        string
	contextWindow   int
	webSearchPolicy subagents.WebSearchPolicy
}

// subagentRuntimeConfig supplies the host-owned settings and seams needed to
// assemble a subagentRuntime. The active selection callbacks are optional;
// when omitted, the initial Provider/Model/Reasoning values are used.
type subagentRuntimeConfig struct {
	Args     Args
	Root     string
	RepoRoot string

	Provider string
	// KeyProvider owns the explicit key and base URL in Args; empty means
	// Provider.
	KeyProvider   string
	Model         string
	Reasoning     string
	BaseURL       string
	InsecureTLS   bool
	FastMode      bool
	ContextWindow int

	Policy             subagents.SubagentPolicy
	WebSearchPolicy    subagents.WebSearchPolicy
	WebSearchGuard     *webSearchSessionGuard
	ActiveProvider     func() string
	ActiveModel        func() string
	ActiveReasoning    func() string
	ResidentCompletion func(subagents.ResidentCompletion) bool
	OnResidentSpawned  func(subagents.ResidentChildSpec, string, string)
}

func newSubagentRuntime(cfg subagentRuntimeConfig) *subagentRuntime {
	rt := &subagentRuntime{
		runtimeScopeID:     residentRuntimeScopePrefix + uuid.NewString(),
		args:               cfg.Args,
		root:               cfg.Root,
		provider:           strings.TrimSpace(cfg.Provider),
		credentialProvider: strings.TrimSpace(firstNonEmpty(cfg.KeyProvider, cfg.Provider)),
		model:              strings.TrimSpace(cfg.Model),
		reasoning:          strings.TrimSpace(cfg.Reasoning),
		baseURL:            strings.TrimSpace(cfg.BaseURL),
		insecureTLS:        cfg.InsecureTLS,
		fastMode:           cfg.FastMode,
		repoRoot:           cfg.RepoRoot,
		contextWindow:      cfg.ContextWindow,
		activeProvider:     cfg.ActiveProvider,
		activeModel:        cfg.ActiveModel,
		activeReasoning:    cfg.ActiveReasoning,
		webSearchPolicy:    cfg.WebSearchPolicy,
		policy:             cfg.Policy,
		webSearchGuard:     cfg.WebSearchGuard,
	}
	if rt.activeProvider == nil {
		rt.activeProvider = func() string {
			rt.settingsMu.RLock()
			defer rt.settingsMu.RUnlock()
			return rt.provider
		}
	}
	if rt.activeModel == nil {
		rt.activeModel = func() string {
			rt.settingsMu.RLock()
			defer rt.settingsMu.RUnlock()
			return rt.model
		}
	}
	if rt.activeReasoning == nil {
		rt.activeReasoning = func() string {
			rt.settingsMu.RLock()
			defer rt.settingsMu.RUnlock()
			return rt.reasoning
		}
	}
	// Packaged agents have an explicit capability ceiling and cannot delegate.
	if cfg.Args.PermissionSet == nil {
		root := rt.root
		if strings.TrimSpace(root) == "" {
			root = filepath.Join(config.ZutHome(), "subagents")
			rt.root = root
		}
		rt.resident = subagents.NewResidentManagerWithPolicy(root, cfg.Policy, func(spec subagents.ResidentChildSpec, journal *subagents.ResidentJournal) (subagents.ResidentRuntime, error) {
			args := residentChildArgs(rt.args, rt.credentialProvider, spec)
			// Also checked here because a stored child can resume after the
			// parent was jailed.
			args.residentCodemode = args.residentCodemode && rt.codemodeAdmitted()
			return newResidentChildRunner(args, spec, journal)
		})
		rt.resident.SetCompletionObserver(cfg.ResidentCompletion)
		rt.resident.SetAcceptedObserver(cfg.OnResidentSpawned)
	}
	return rt
}

// ResidentManager returns the in-process runtime.
func (rt *subagentRuntime) ResidentManager() *subagents.ResidentManager {
	if rt == nil {
		return nil
	}
	return rt.resident
}

func (rt *subagentRuntime) residentManagerForTools() *subagents.ResidentManager {
	if rt == nil {
		return nil
	}
	return rt.resident
}

func (rt *subagentRuntime) currentProvider() string {
	if rt == nil || rt.activeProvider == nil {
		return ""
	}
	return strings.TrimSpace(rt.activeProvider())
}

func (rt *subagentRuntime) currentModel() string {
	if rt == nil || rt.activeModel == nil {
		return ""
	}
	return strings.TrimSpace(rt.activeModel())
}

func (rt *subagentRuntime) SetModel(model string) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	rt.model = strings.TrimSpace(model)
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) SetContextWindow(contextWindow int) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	rt.contextWindow = contextWindow
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) SetReasoning(reasoning string) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	rt.reasoning = strings.TrimSpace(reasoning)
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) currentReasoning() string {
	if rt == nil || rt.activeReasoning == nil {
		return ""
	}
	return strings.TrimSpace(rt.activeReasoning())
}

func (rt *subagentRuntime) SetProvider(providerID string) {
	if rt == nil {
		return
	}
	providerID = strings.TrimSpace(providerID)
	rt.settingsMu.Lock()
	rt.provider = providerID
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) SetProviderSettings(baseURL string, insecureTLS bool) {
	if rt == nil {
		return
	}
	baseURL = strings.TrimSpace(baseURL)
	rt.settingsMu.Lock()
	rt.baseURL = baseURL
	rt.insecureTLS = insecureTLS
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) SetFastMode(fastMode bool) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	rt.fastMode = fastMode
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) SetRepoRoot(repoRoot string) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	rt.repoRoot = repoRoot
	rt.settingsMu.Unlock()
}

// snapshotConfiguration captures the runtime settings changed while an agent
// candidate is being built. Transition callers restore it when candidate
// preparation fails before the new agent is committed.
func (rt *subagentRuntime) snapshotConfiguration() subagentRuntimeConfiguration {
	if rt == nil {
		return subagentRuntimeConfiguration{}
	}
	rt.settingsMu.RLock()
	defer rt.settingsMu.RUnlock()
	return subagentRuntimeConfiguration{
		provider:        rt.provider,
		model:           rt.model,
		baseURL:         rt.baseURL,
		insecureTLS:     rt.insecureTLS,
		fastMode:        rt.fastMode,
		repoRoot:        rt.repoRoot,
		contextWindow:   rt.contextWindow,
		webSearchPolicy: rt.webSearchPolicy,
	}
}

func (rt *subagentRuntime) restoreConfiguration(snapshot subagentRuntimeConfiguration) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	rt.provider = snapshot.provider
	rt.model = snapshot.model
	rt.baseURL = snapshot.baseURL
	rt.insecureTLS = snapshot.insecureTLS
	rt.fastMode = snapshot.fastMode
	rt.repoRoot = snapshot.repoRoot
	rt.contextWindow = snapshot.contextWindow
	rt.webSearchPolicy = snapshot.webSearchPolicy
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) SetActiveSession(ctx context.Context, sess *core.Session) {
	if rt == nil {
		return
	}
	rt.setActiveSessionScope(residentSessionScope(ctx, config.ZutHome(), sess))
}

func (rt *subagentRuntime) setActiveSessionScope(scope []string) {
	if rt == nil {
		return
	}
	var sessionID string
	if len(scope) != 0 {
		sessionID = scope[0]
	}
	rt.settingsMu.Lock()
	if rt.activeSession != "" && rt.activeSession != sessionID && rt.browsingStore != nil {
		rt.browsingStore.Clear()
		rt.browsingStore = nil
	}
	rt.activeSession = sessionID
	rt.sessionScope = scope
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) activeSessionScope() []string {
	rt.settingsMu.RLock()
	defer rt.settingsMu.RUnlock()
	if len(rt.sessionScope) == 0 && rt.runtimeScopeID != "" {
		return []string{rt.runtimeScopeID}
	}
	return slices.Clone(rt.sessionScope)
}

// residentSessionScope follows parent IDs, not descendants or siblings. Keep
// an explicitly recorded parent even if its file is gone, but stop there if
// the store cannot resolve it to continue the walk. When the header index
// fails, only the current session's recorded parent stays in scope: links
// beyond it are unverified, and ambiguity is only known for the headers read
// before the failure.
func residentSessionScope(ctx context.Context, root string, sess *core.Session) []string {
	if sess == nil || strings.TrimSpace(sess.ID) == "" {
		return nil
	}
	scope := []string{strings.TrimSpace(sess.ID)}
	if sess.Meta.Parent == "" {
		return scope
	}
	parents, ambiguous, err := core.ManagedSessionParents(ctx, root)
	if err != nil {
		parents = nil
	}
	visited := map[string]bool{scope[0]: true}
	for parent := sess.Meta.Parent; parent != ""; parent = parents[parent] {
		if visited[parent] || ambiguous[parent] || ctx.Err() != nil {
			break
		}
		visited[parent] = true
		scope = append(scope, parent)
	}
	return scope
}

// residentProbeResolve resolves the catalogue probe of a resident child spec.
// It is a variable so tests can observe the discarded registry.
var residentProbeResolve = Resolve

func (rt *subagentRuntime) buildResidentChildSpec(_ context.Context, request tools.ResidentSpawnRequest, catalogue core.Registry) (subagents.ResidentChildSpec, error) {
	if rt == nil {
		return subagents.ResidentChildSpec{}, errors.New("resident runtime is unavailable")
	}
	rt.settingsMu.RLock()
	activeProvider := strings.TrimSpace(rt.provider)
	providerID, model, reasoning := activeProvider, rt.model, rt.reasoning
	activeModel := strings.TrimSpace(rt.model)
	baseURL, insecureTLS := rt.baseURL, rt.insecureTLS
	workspace, rootCacheID := rt.repoRoot, rt.activeSession
	parentSession := rootCacheID
	if parentSession == "" {
		parentSession = rt.runtimeScopeID
	}
	fastMode, policy := rt.fastMode, rt.policy
	rt.settingsMu.RUnlock()
	if strings.TrimSpace(request.Provider) != "" {
		providerID = strings.TrimSpace(request.Provider)
	}
	if strings.TrimSpace(request.Model) != "" {
		model = request.Model
	}
	if strings.TrimSpace(request.Reasoning) != "" {
		reasoning = request.Reasoning
	}
	if request.FastMode != nil {
		fastMode = *request.FastMode
	}
	if strings.TrimSpace(providerID) == "" || strings.TrimSpace(model) == "" {
		return subagents.ResidentChildSpec{}, errors.New("resident child needs a provider and model")
	}
	if providerID != activeProvider {
		// A custom endpoint and TLS exception belong to the provider that
		// declared them. Never carry a parent route into an explicitly
		// selected provider: Resolve must use that provider's own settings.
		baseURL, insecureTLS = "", false
		// The launch key never travels without the endpoint given with it.
		if rt.args.BaseURL != "" && canonicalProvider(providerID) == canonicalProvider(rt.credentialProvider) {
			baseURL, insecureTLS = rt.args.BaseURL, rt.args.InsecureTLS
		}
	}
	workspaceMode := request.WorkspaceMode
	if workspaceMode == "" {
		workspaceMode = subagents.WorkspaceShared
	}
	spec := subagents.ResidentChildSpec{
		ID: uuid.NewString(), SessionID: uuid.NewString(), RootCacheID: rootCacheID, ParentSessionID: parentSession,
		Provider: strings.TrimSpace(providerID), BaseURL: strings.TrimSpace(baseURL), InsecureTLS: insecureTLS, Model: strings.TrimSpace(model),
		Reasoning: strings.TrimSpace(reasoning), FastMode: fastMode,
		RepositoryRoot: workspace, Workspace: workspace, WorkspaceMode: workspaceMode, Required: request.Required,
		Title: request.Title,
	}
	// The spawn tool fills in the parent's pair when none is requested.
	spec.InheritedModel = spec.Provider == activeProvider && spec.Model == activeModel
	if request.Profile != nil {
		spec.Profile = request.Profile.Name
		spec.SystemPrompt = request.Profile.SystemPrompt
		spec.SystemPromptMode = request.Profile.SystemPromptMode
		spec.InheritProjectContext = request.Profile.InheritProjectContext
		spec.InheritSkills = request.Profile.InheritSkills
	}
	probeArgs := residentChildArgs(rt.args, rt.credentialProvider, spec)
	probeArgs.residentCodemode = true
	resolved, err := residentProbeResolve(syncDaemonCatalog(probeArgs), false)
	if err != nil {
		return subagents.ResidentChildSpec{}, fmt.Errorf("resolve resident child model: %w", err)
	}
	// The probe only reads tool names; the child resolves its own runtime.
	defer func() { _ = tools.CloseLSPManagers(resolved.ToolRegistry) }()
	// The child-safe catalogue is the intersection of parent-offered tools
	// and tools available in the resolved child runtime. Parent-only
	// scheduling/extension tools are never inherited.
	allTools := make([]string, 0, len(catalogue))
	for name := range catalogue {
		if extensions.IsInteractiveTool(catalogue[name]) {
			continue
		}
		switch name {
		case tools.SubagentToolName, "update_goal", tools.PlanToolName, tools.RulesToolName, tools.AdvisorToolName, "codemode":
			continue
		}
		if _, ok := resolved.ToolRegistry[name]; !ok {
			continue
		}
		allTools = append(allTools, name)
	}
	// A strict orchestrator holds only read-only MCP tools; its workers own
	// MCP actions, so they receive every MCP tool of the shared manager.
	if rt.args.Orchestrate {
		for _, name := range childMCPTools(resolved.ToolRegistry) {
			if _, inParent := catalogue[name]; !inParent {
				allTools = append(allTools, name)
			}
		}
	}
	sort.Strings(allTools)
	permitted := func(name string) bool {
		if tools.IsWebCapabilityName(name) {
			return policy.AllowsTool("web_search")
		}
		if mcp.IsMCPToolName(name) && policy.AllowsTool(mcpToolSelector) {
			return true
		}
		return policy.AllowsTool(name)
	}
	var childTools []string
	if request.Profile == nil || !request.Profile.ToolsDeclared {
		for _, name := range allTools {
			if permitted(name) {
				childTools = append(childTools, name)
			}
		}
	} else {
		childTools, err = subagents.ResolveProfileTools(request.Profile, allTools, permitted)
		if err != nil {
			return subagents.ResidentChildSpec{}, err
		}
		// A profile may name "mcp" to receive every permitted MCP tool.
		if toolListContains(request.Profile.Tools, mcpToolSelector) {
			for _, name := range allTools {
				if mcp.IsMCPToolName(name) && permitted(name) && !toolListContains(childTools, name) {
					childTools = append(childTools, name)
				}
			}
		}
	}
	childTools = expandWebCapabilityTools(childTools, allTools, permitted)
	offered := codemodeAdmittedBy(catalogue["codemode"])
	_, available := resolved.ToolRegistry["codemode"]
	// Codemode composes the child's own tools and gives Python the same host
	// access as bash, so it follows bash, edit, and write instead of being
	// declared by each profile.
	if offered && available && permitted("codemode") && codemodeChildTools(childTools) {
		childTools = append(childTools, "codemode")
	}
	spec.Tools = childTools
	return spec, nil
}

func expandWebCapabilityTools(selected, catalogue []string, permitted func(string) bool) []string {
	hasWebTool := false
	for _, name := range selected {
		if tools.IsWebCapabilityName(name) {
			hasWebTool = true
			break
		}
	}
	if !hasWebTool {
		return selected
	}
	available := make(map[string]struct{}, len(catalogue))
	selectedSet := make(map[string]struct{}, len(selected))
	for _, name := range catalogue {
		available[name] = struct{}{}
	}
	for _, name := range selected {
		if permitted == nil || permitted(name) {
			selectedSet[name] = struct{}{}
		}
	}
	for _, name := range tools.WebCapabilityNames {
		if _, ok := available[name]; ok && (permitted == nil || permitted(name)) {
			selectedSet[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(selectedSet))
	for name := range selectedSet {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (rt *subagentRuntime) SetWebSearchPolicy(policy subagents.WebSearchPolicy) {
	if rt == nil {
		return
	}
	rt.settingsMu.Lock()
	if policy != subagents.WebSearchAllow && rt.webSearchPolicy == subagents.WebSearchAllow && rt.browsingStore != nil {
		rt.browsingStore.Clear()
	}
	rt.webSearchPolicy = policy
	rt.settingsMu.Unlock()
}

func (rt *subagentRuntime) resolveSubagent(name string) (*subagents.Profile, error) {
	if rt == nil {
		return nil, nil
	}
	rt.settingsMu.RLock()
	repoRoot := rt.repoRoot
	rt.settingsMu.RUnlock()
	return findSubagentProfile(repoRoot, name)
}

// InjectTools adds the canonical manager tools allowed by the host launch
// policy. It deliberately mutates the supplied registry, matching the normal
// interactive registry assembly path.
func (rt *subagentRuntime) InjectTools(reg core.Registry) core.Registry {
	if reg == nil || rt == nil || rt.resident == nil || !autoSubagentsAnyToolAllowed(rt.args) {
		return reg
	}
	facade := &tools.SubagentTool{}
	if autoSubagentsToolAllowed(rt.args) {
		facade.Spawn = &tools.SubagentSpawnTool{
			ResidentManager: rt.residentManagerForTools(),
			Enabled:         func() bool { return true },
			DefaultModel: func() string {
				return rt.currentModel()
			},
			DefaultProvider: func() string {
				return rt.currentProvider()
			},
			DefaultReasoning: func() string {
				return rt.currentReasoning()
			},
			ResolveSubagent: rt.resolveSubagent,
			BuildResidentSpec: func(ctx context.Context, request tools.ResidentSpawnRequest) (subagents.ResidentChildSpec, error) {
				return rt.buildResidentChildSpec(ctx, request, reg)
			},
		}
	}
	if autoSubagentsStatusToolAllowed(rt.args) {
		facade.Status = &tools.SubagentStatusTool{
			ResidentManager: rt.residentManagerForTools(),
			Enabled:         func() bool { return true },
			SessionScope:    rt.activeSessionScope,
		}
	}
	if autoSubagentsStopToolAllowed(rt.args) {
		facade.Stop = &tools.SubagentStopTool{
			ResidentManager: rt.residentManagerForTools(),
			Enabled:         func() bool { return true },
			SessionScope:    rt.activeSessionScope,
		}
	}
	if autoSubagentsResumeToolAllowed(rt.args) {
		facade.Resume = &tools.SubagentResumeTool{
			ResidentManager: rt.residentManagerForTools(),
			Enabled:         func() bool { return true },
			SessionScope:    rt.activeSessionScope,
		}
	}
	if autoSubagentsInterruptToolAllowed(rt.args) {
		facade.Interrupt = &tools.SubagentInterruptTool{
			ResidentManager: rt.residentManagerForTools(),
			Enabled:         func() bool { return true },
			SessionScope:    rt.activeSessionScope,
		}
	}
	reg[facade.Name()] = facade
	return reg
}

// codemodeAdmitted reports whether the parent session itself may run codemode
// now. A parent without the tool, or jailed, cannot hand it to a child.
func (rt *subagentRuntime) codemodeAdmitted() bool {
	rt.settingsMu.RLock()
	defer rt.settingsMu.RUnlock()
	return codemodeAdmittedBy(rt.codemode)
}

func codemodeAdmittedBy(tool core.Tool) bool {
	codemode, ok := tool.(*tools.CodemodeTool)
	return ok && codemode != nil && tools.CodemodeAdmission(codemode.Sandbox) == nil
}

func (rt *subagentRuntime) PrepareRegistry(reg core.Registry) core.Registry {
	reg = rt.InjectTools(reg)
	if rt != nil {
		rt.settingsMu.Lock()
		rt.codemode = reg["codemode"]
		rt.browsingStore = tools.ReuseBrowsingStore(reg, rt.browsingStore)
		rt.settingsMu.Unlock()
	}
	if rt != nil && rt.webSearchGuard != nil {
		return rt.webSearchGuard.wrapRegistry(reg)
	}
	return reg
}

func (rt *subagentRuntime) PrepareResolvedRegistry(reg core.Registry, policy subagents.WebSearchPolicy) core.Registry {
	effectivePolicy := webSearchPolicyForRegistry(policy, reg)
	if rt != nil {
		rt.SetWebSearchPolicy(effectivePolicy)
	}
	if effectivePolicy != subagents.WebSearchAllow {
		tools.RemoveWebCapabilities(reg)
	}
	return rt.PrepareRegistry(reg)
}

func (rt *subagentRuntime) Close(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	rt.closeMu.Lock()
	defer rt.closeMu.Unlock()
	if rt.closed {
		return nil
	}
	var err error
	if rt.resident != nil {
		err = errors.Join(err, rt.resident.Close(ctx))
	}
	rt.closed = true
	return err
}

func subagentPolicyFromConfig(cfg config.SubagentsConfig) subagents.SubagentPolicy {
	parseDuration := func(value string) time.Duration {
		if strings.TrimSpace(value) == "" {
			return 0
		}
		parsed, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil || parsed <= 0 {
			return 0
		}
		return parsed
	}
	return subagents.SubagentPolicy{
		MaxConcurrent: cfg.MaxConcurrent,
		QueueTimeout:  parseDuration(cfg.QueueTimeout),
		AllowedTools:  append([]string(nil), cfg.AllowedTools...),
		AllowedRoots:  append([]string(nil), cfg.AllowedRoots...),
	}
}
