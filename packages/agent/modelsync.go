package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bnema/zut/packages/agent/config"
	"github.com/bnema/zut/packages/provider"
)

var (
	discoverOpenCodeGoFn = provider.DiscoverOpenCodeGo
	discoverOllamaFn     = provider.DiscoverOllama
	discoverCopilotFn    = provider.DiscoverCopilotModels
	modelCatalogMu       sync.Mutex
	// copilotRestoreMu serializes the synchronous discoveries so concurrent
	// resolutions share one result. It guards copilotMisses, the time of the
	// last discovery that left a (credential, model) pair unresolved.
	copilotRestoreMu sync.Mutex
	copilotMisses    = map[string]time.Time{}
	// copilotDiscovered reports that a Copilot discovery succeeded in this
	// process, so a still-missing saved model is genuinely unavailable.
	copilotDiscovered atomic.Bool
	// copilotAccountMu orders snapshot writes between the startup restore and
	// the background refresh. copilotForegroundSnapshot, guarded by it, marks a
	// snapshot loaded with the credential resolution found (commands executed,
	// client env); the background refresh may see another or no credential and
	// must neither clear nor replace it.
	copilotAccountMu          sync.Mutex
	copilotForegroundSnapshot bool
)

// copilotDiscoveryRetry is how long a still-missing Copilot model is not
// looked up again.
const copilotDiscoveryRetry = 30 * time.Second

// catalogFileStamp identifies one version of a catalog file.
type catalogFileStamp struct {
	path    string
	exists  bool
	size    int64
	modTime int64
}

func stampCatalogFile(path string) catalogFileStamp {
	stamp := catalogFileStamp{path: path}
	if info, err := os.Stat(path); err == nil {
		stamp.exists, stamp.size, stamp.modTime = true, info.Size(), info.ModTime().UnixNano()
	}
	return stamp
}

// daemonCatalog records what syncDaemonCatalog last published, so unchanged
// files are not parsed again. It is guarded by modelCatalogMu.
var daemonCatalog struct {
	userFile   catalogFileStamp
	userModels []provider.Model
	cacheFile  catalogFileStamp
	scopes     map[string]string
}

// syncDaemonCatalog brings the process catalog up to date with models.json and
// models-cache.json before a daemon-side resolution: the daemon outlives both
// files, which clients rewrite. It never touches config.json or the network,
// and, like the model picker, runs no api-key command.
//
// The returned args carry the OpenCode Go catalog scoped to this session's
// credential, so another session cannot swap it before Resolve reads it.
func syncDaemonCatalog(args Args) Args {
	providerName := effectiveCatalogProvider(args.Provider)

	modelCatalogMu.Lock()
	defer modelCatalogMu.Unlock()
	if stamp := stampCatalogFile(UserModelsPath()); stamp != daemonCatalog.userFile {
		daemonCatalog.userModels = LoadUserModels()
		daemonCatalog.userFile = stamp
	}
	baseURL := effectiveCatalogBaseURL(providerName, args.Model, args.BaseURL, daemonCatalog.userModels)
	scopes := modelProviderScopesEnv(providerName, args.APIKey, baseURL, argsGetenv(args))
	if stamp := stampCatalogFile(ModelCachePath()); stamp != daemonCatalog.cacheFile || !maps.Equal(scopes, daemonCatalog.scopes) {
		loadCachedModels(scopes)
		daemonCatalog.cacheFile, daemonCatalog.scopes = stamp, scopes
	}
	args.modelCatalog = append([]provider.Model{}, provider.ModelsForProvider(provider.ProviderOpenCodeGo)...)
	args.modelCatalogAuthoritative = provider.IsProviderCatalogAuthoritative(provider.ProviderOpenCodeGo)
	return args
}

// ModelCachePath returns the on-disk location of the merged model cache.
func ModelCachePath() string {
	return filepath.Join(config.ZutHome(), "models-cache.json")
}

// UserModelsPath returns the path to the user's models.json override.
func UserModelsPath() string {
	return filepath.Join(config.ZutHome(), "models.json")
}

// LoadCachedModels loads the cache file and applies it to the provider
// package so FindModel / ModelsForProvider see live ids immediately.
// Safe to call before any credentials are known.
func LoadCachedModels() {
	loadCachedModels(currentModelProviderScopes())
}

func synchronousOpenCodeGoAPIKey(ctx context.Context, explicitProvider, explicitAPIKey string) string {
	providerName := effectiveCatalogProvider(explicitProvider)
	if explicitAPIKey != "" || (providerName != "" && providerName != provider.ProviderOpenCodeGo) {
		return explicitAPIKey
	}
	key, method, _, err := resolveCredentialFull(ctx, provider.ProviderOpenCodeGo, "", apiKeyCommandExecute)
	if err != nil || method != "apikey" {
		return ""
	}
	return key
}

// ResolveSDK prepares the credential-scoped catalog and resolves an SDK
// runtime against a private model snapshot. Preparation and snapshot capture
// are coordinated with background publication, while credential resolution
// itself remains outside the process-wide catalog lock.
func ResolveSDK(ctx context.Context, args Args) (Resolved, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Resolved{}, err
	}
	if args.APIKey == "" && effectiveCatalogProvider(args.Provider) == provider.ProviderOpenCodeGo {
		args.APIKey = synchronousOpenCodeGoAPIKey(ctx, args.Provider, args.APIKey)
		if err := ctx.Err(); err != nil {
			return Resolved{}, err
		}
	}
	modelCatalogMu.Lock()
	userModels := LoadUserModels()
	_, _ = prepareRuntimeCatalog(args.Provider, args.APIKey, args.BaseURL, userModels, args.Model)
	// Keep an explicit empty snapshot as well: if Resolve later falls back
	// to OpenCode Go because only that provider has credentials, it must not
	// reread a concurrently changing global overlay.
	args.modelCatalog = append([]provider.Model{}, provider.ModelsForProvider(provider.ProviderOpenCodeGo)...)
	args.modelCatalogAuthoritative = provider.IsProviderCatalogAuthoritative(provider.ProviderOpenCodeGo)
	modelCatalogMu.Unlock()
	if err := ctx.Err(); err != nil {
		return Resolved{}, err
	}

	resolved, err := Resolve(args, true)
	if err == nil && resolved.Provider == provider.ProviderOpenCodeGo {
		refreshModelsAsyncForProvider(ctx, resolved.Provider, resolved.Credential, resolved.BaseURL, provider.ProviderOpenCodeGo)
	}
	return resolved, err
}

func loadCachedModels(scopes map[string]string) {
	// A process can construct SDK runtimes for different credentials in
	// sequence. Remove the previous OpenCode Go live overlay before applying
	// the newly scoped cache, including cache-miss and read-error paths.
	provider.ClearLiveModelsForProvider(provider.ProviderOpenCodeGo)
	c, err := provider.LoadCache(ModelCachePath())
	if err != nil || c.Version != provider.ModelCacheVersion {
		return
	}
	c = filterCacheByProviderScopes(c, scopes)
	if len(c.Models) > 0 || len(c.AuthoritativeProviders) > 0 {
		provider.SetLiveModelsForProviders(c.Models, c.AuthoritativeProviders)
	}
}

// currentModelProviderScopes returns identifiers that make a provider's
// discovered catalog account-specific. The cache remains provider-neutral:
// each provider supplies an opaque scope value when it needs one.
func currentModelProviderScopes() map[string]string {
	return currentModelProviderScopesForBaseURL("")
}

func currentModelProviderScopesForBaseURL(openCodeGoBaseURL string) map[string]string {
	return currentModelProviderScopesEnv(openCodeGoBaseURL, os.Getenv)
}

func currentModelProviderScopesEnv(openCodeGoBaseURL string, getenv func(string) string) map[string]string {
	scopes := make(map[string]string)
	if token := loadOAuthToken("openai"); token != nil && token.AccountID != "" {
		scopes["openai-codex"] = token.AccountID
	}
	if key, method, _, err := resolveCredentialFullEnv(context.Background(), provider.ProviderOpenCodeGo, "", apiKeyCommandSkip, getenv); err == nil && method == "apikey" && key != "" {
		scopes[provider.ProviderOpenCodeGo] = credentialScopeForEndpoint(key, openCodeGoBaseURL)
	}
	if key, method, _, err := resolveCredentialFullEnv(context.Background(), provider.ProviderOllama, "", apiKeyCommandSkip, getenv); err == nil && method == "apikey" && key != "" {
		scopes[provider.ProviderOllama] = credentialScopeForEndpoint(key, provider.OllamaCloudBaseURL)
	}
	return scopes
}

// credentialScope lets a cache follow a credential without storing the
// credential itself. API keys are high-entropy values, and the cache is also
// protected with restrictive file permissions.
func credentialScope(credential string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(credential)))
}

func credentialScopeForEndpoint(credential, baseURL string) string {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if endpoint == "" {
		endpoint = provider.OpenCodeGoDefaultBaseURL
	}
	return credentialScope(credential + "\x00" + endpoint)
}

func modelProviderScopes(explicitProvider, explicitAPIKey, explicitBaseURL string) map[string]string {
	return modelProviderScopesEnv(explicitProvider, explicitAPIKey, explicitBaseURL, os.Getenv)
}

func modelProviderScopesEnv(explicitProvider, explicitAPIKey, explicitBaseURL string, getenv func(string) string) map[string]string {
	openCodeGoBaseURL := ""
	if explicitProvider == provider.ProviderOpenCodeGo {
		openCodeGoBaseURL = explicitBaseURL
	}
	scopes := currentModelProviderScopesEnv(openCodeGoBaseURL, getenv)
	if explicitProvider == provider.ProviderOpenCodeGo && explicitAPIKey != "" {
		scopes[provider.ProviderOpenCodeGo] = credentialScopeForEndpoint(explicitAPIKey, firstNonEmpty(explicitBaseURL, provider.OpenCodeGoDefaultBaseURL))
	}
	if explicitProvider == provider.ProviderOllama && explicitAPIKey != "" {
		scopes[provider.ProviderOllama] = credentialScopeForEndpoint(explicitAPIKey, firstNonEmpty(explicitBaseURL, provider.OllamaCloudBaseURL))
	}
	return scopes
}

// filterCacheByProviderScopes removes cached entries whose provider scope no
// longer matches the active credential. It also removes the authoritative
// marker so that a failed refresh falls back to the baked-in catalog instead
// of treating another account's empty catalog as authoritative.
func filterCacheByProviderScopes(c provider.ModelCache, scopes map[string]string) provider.ModelCache {
	return filterCacheByProviderScopesExcept(c, scopes, "")
}

func filterCacheByProviderScopesExcept(c provider.ModelCache, scopes map[string]string, keepProvider string) provider.ModelCache {
	out := provider.ModelCache{
		Version:                c.Version,
		FetchedAt:              c.FetchedAt,
		Models:                 append([]provider.Model(nil), c.Models...),
		AuthoritativeProviders: append([]string(nil), c.AuthoritativeProviders...),
		ProviderScopes:         make(map[string]string, len(c.ProviderScopes)),
	}
	for name, scope := range c.ProviderScopes {
		out.ProviderScopes[name] = scope
	}

	scopedProviders := map[string]struct{}{
		provider.ProviderOpenAICodex: {},
		provider.ProviderOpenCodeGo:  {},
	}
	for name := range c.ProviderScopes {
		scopedProviders[name] = struct{}{}
	}
	for name := range scopes {
		scopedProviders[name] = struct{}{}
	}
	for name := range scopedProviders {
		if name == keepProvider {
			continue
		}
		if cachedScope := c.ProviderScopes[name]; cachedScope != "" && cachedScope == scopes[name] {
			continue
		}
		out.Models = filterModelsByProvider(out.Models, name)
		out.AuthoritativeProviders = filterProviderNames(out.AuthoritativeProviders, name)
		delete(out.ProviderScopes, name)
	}
	return out
}

func filterModelsByProvider(models []provider.Model, name string) []provider.Model {
	out := make([]provider.Model, 0, len(models))
	for _, model := range models {
		if model.Provider != name {
			out = append(out, model)
		}
	}
	return out
}

func filterProviderNames(names []string, target string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name != target {
			out = append(out, name)
		}
	}
	return out
}

func providerScopesEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for name, scope := range a {
		if b[name] != scope {
			return false
		}
	}
	return true
}

// LoadUserModels reads $ZUT_HOME/models.json and merges any user-defined
// models into the active catalog. User models take highest precedence.
// Any validation issues (bad provider id, empty model id, malformed
// JSON, negative widths) are surfaced as one warning per line on stderr;
// the well-formed entries from the rest of the file are still loaded.
func LoadUserModels() []provider.Model {
	models, warnings := provider.LoadUserModelsWithWarnings(UserModelsPath())
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "zut:", w)
	}
	provider.SetUserModels(models)
	return models
}

// isGatewayProvider returns true for providers whose OpenAI-compatible
// endpoint can accept routed model IDs that are not present in zut's local
// catalog. Vercel AI Gateway is intentionally not listed here: zut currently
// talks to it through the Anthropic-compatible client, which still requires
// catalog metadata for request shaping.
func isGatewayProvider(prov string) bool {
	switch prov {
	case "openrouter", "cloudflare-ai-gateway":
		return true
	default:
		return false
	}
}

// isGatewayRoutedModelID reports whether a model looks like the routed IDs
// used by gateway providers, for example "deepseek/deepseek-v4-flash".
// Non-routed typos like "deepseek-v4-flashh" should still be repaired to a
// known default instead of being silently accepted.
func isGatewayRoutedModelID(model string) bool {
	return strings.Contains(strings.TrimSpace(model), "/")
}

// ValidateAndRepairConfig checks the persisted config.json's
// (Provider, Model) pair against the active catalog and repairs any
// mismatch in-place (and on disk) before any UI renders. Three failure
// modes are handled:
//
//   - cfg.Provider is empty or unknown -> reset to "anthropic".
//   - cfg.Model is empty -> set to the provider's default.
//   - cfg.Model belongs to a different provider than cfg.Provider
//     (e.g. provider=anthropic + model=kimi-for-coding from a stale
//     half-applied switch) -> reset model to the provider's default.
//
// Gateway providers are exempt from the cross-provider model check for routed
// model IDs because those IDs can be valid even when absent from zut's catalog.
// OpenCode Go is also exempt from the unknown-model repair because its
// provider catalog is authoritative but live-only.
//
// Silent on success; one stderr line per repair. Errors loading or
// saving the file are non-fatal — the caller continues with defaults.
func ValidateAndRepairConfig() {
	err := config.Update(func(c *config.Config) error {
		if !repairConfigModel(c) {
			return config.ErrUnchanged
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "zut: config.json: %v\n", err)
	}
}

// repairConfigModel fixes an unknown provider or model in cfg and reports
// whether anything changed.
func repairConfigModel(cfg *config.Config) bool {
	changed := false

	if cfg.Provider != "" && !isKnownProvider(cfg.Provider) {
		fmt.Fprintf(os.Stderr, "zut: config.json: unknown provider %q reset to \"anthropic\"\n", cfg.Provider)
		cfg.Provider = "anthropic"
		cfg.Model = ""
		changed = true
	}

	modelID := strings.TrimSpace(cfg.Model)
	if cfg.Provider != "" && modelID != "" {
		if _, err := provider.FindModel(cfg.Provider, modelID); err != nil {
			// OpenCode Go is authoritative at runtime and intentionally has no
			// baked-in entries, so an uncached id must survive startup repair.
			if provider.AcceptsUnlistedModels(cfg.Provider) {
				// The live refresh will validate the id when it is available.
			} else if cfg.Provider == provider.ProviderGitHubCopilot {
				// Account discovery adds Copilot models at runtime; resolution
				// retries discovery before falling back to the default.
			} else if isDiscoverableCustomProvider(cfg.Provider) {
				// Discovery is transient and has not run yet at repair time; keep
				// the selection even if another provider has the same model id.
			} else if isGatewayProvider(cfg.Provider) && isGatewayRoutedModelID(modelID) {
				// Provider is a router and the id is route-qualified; preserve it.
			} else if m, err := provider.FindModel("", modelID); err == nil {
				fix := defaultModelForProvider(cfg.Provider)
				fmt.Fprintf(os.Stderr,
					"zut: config.json: model %q belongs to provider %q (config has provider=%q); switched model to %q\n",
					modelID, m.Provider, cfg.Provider, fix)
				cfg.Model = fix
				changed = true
			} else if cfg.Provider != "ollama" && cfg.Provider != provider.LlamaCPPProviderID && !provider.AcceptsUnlistedModels(cfg.Provider) {
				// Model id not in any catalog. Reset to provider's default.
				fix := defaultModelForProvider(cfg.Provider)
				fmt.Fprintf(os.Stderr,
					"zut: config.json: model %q not found in the active catalog; switched to %q\n",
					modelID, fix)
				cfg.Model = fix
				changed = true
			}
		}
	}

	return changed
}

// RefreshModelsAsync kicks a background discovery for every provider
// we have credentials for. Refreshed results are merged into the
// active catalog and persisted to the on-disk cache.
//
// Silent on error: discovery is a nice-to-have. Callers can still use
// the baked-in catalog if this fails.
func RefreshModelsAsync(explicitProvider, explicitAPIKey string, explicitBaseURL ...string) {
	baseURL := ""
	if len(explicitBaseURL) > 0 {
		baseURL = explicitBaseURL[0]
	}
	go refreshModels(explicitProvider, explicitAPIKey, baseURL, "")
	go refreshCopilotModelAvailability()
	go refreshCustomProvidersBackground()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = refreshLlamaCPPModels(ctx, apiKeyCommandSkip)
	}()
}

// refreshCopilotModelAvailability filters the Copilot catalog to the models the
// authenticated account can select and adds advertised models missing from the
// static catalog. Both are account-specific, so they live only in memory and
// never in the shared disk cache. It never runs an api-key command. Without a
// credential the restriction and additions are cleared; a failed refresh keeps
// the previous snapshot (or the static catalog on first load).
func refreshCopilotModelAvailability() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cred, _, err := resolveCredentialForBackground(ctx, provider.ProviderGitHubCopilot)
	if err != nil || cred == "" {
		applyCopilotSnapshot(false, nil, nil)
		return
	}
	found, err := discoverCopilotFn(ctx, cred)
	if err != nil {
		return
	}
	applyCopilotSnapshot(false, found.Available, found.Models)
}

// restoreCopilotModel makes an account-discovered Copilot model, saved or
// requested, resolvable before any background refresh. It uses the credential
// that resolution already found. A model that stays missing is not looked up
// again for copilotDiscoveryRetry. A failed discovery keeps the previous
// snapshot.
func restoreCopilotModel(model, cred string) {
	if strings.TrimSpace(model) == "" || cred == "" {
		return
	}
	missing := func() bool {
		_, err := provider.FindModel(provider.ProviderGitHubCopilot, model)
		return err != nil
	}
	if !missing() {
		return
	}
	copilotRestoreMu.Lock()
	defer copilotRestoreMu.Unlock()
	key := credentialScope(cred) + "\x00" + model
	if !missing() || time.Since(copilotMisses[key]) < copilotDiscoveryRetry {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := discoverCopilotFn(ctx, cred)
	if err == nil {
		applyCopilotSnapshot(true, found.Available, found.Models)
	}
	if missing() {
		copilotMisses[key] = time.Now()
	}
}

// applyCopilotSnapshot publishes a Copilot account snapshot. A nil ids slice
// clears it. Background writes are dropped once a foreground snapshot exists.
func applyCopilotSnapshot(foreground bool, ids []string, models []provider.Model) {
	copilotAccountMu.Lock()
	defer copilotAccountMu.Unlock()
	if !foreground && copilotForegroundSnapshot {
		return
	}
	provider.SetAccountModels(provider.ProviderGitHubCopilot, ids, models)
	if ids != nil {
		copilotDiscovered.Store(true)
	}
	if foreground {
		copilotForegroundSnapshot = true
	}
}

// copilotSavedModelMayReturn reports whether a missing saved Copilot model
// could still be account-discovered, so startup must not rewrite config.json.
func copilotSavedModelMayReturn(providerName string) bool {
	return providerName == provider.ProviderGitHubCopilot && !copilotDiscovered.Load()
}

func refreshModelsAsyncForProvider(ctx context.Context, explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	go refreshModelsWithContext(ctx, explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider, apiKeyCommandSkip)
}

// RefreshLlamaCPPModels adds the router's currently loaded models to the
// active catalog. Unloaded models remain in the management UI and cannot be
// selected for inference until they are loaded.
func RefreshLlamaCPPModels(ctx context.Context) error {
	return refreshLlamaCPPModels(ctx, apiKeyCommandExecute)
}

func refreshLlamaCPPModels(ctx context.Context, commandMode apiKeyCommandMode) error {
	baseURL, apiKey, err := resolveLlamaCPPConfig(ctx, commandMode)
	if err != nil || baseURL == "" {
		return err
	}
	client, err := provider.NewLlamaCPPClient(baseURL, apiKey)
	if err != nil {
		return err
	}
	models, err := client.List(ctx, false)
	if err != nil {
		return err
	}
	provider.SetManagedModelsForProvider(provider.LlamaCPPProviderID, provider.LlamaCPPModels(models, client.ServerURL))
	return nil
}

// needsOpenCodeGoRefresh handles a credential added after a fresh cache was
// written. Without this check, a cache created before the first OpenCode Go
// login would hide the provider until the 24-hour TTL expired.
func needsOpenCodeGoRefresh(c provider.ModelCache) bool {
	if !CredentialAvailable(provider.ProviderOpenCodeGo) {
		return false
	}
	for _, model := range c.Models {
		if model.Provider == provider.ProviderOpenCodeGo {
			return false
		}
	}
	for _, name := range c.AuthoritativeProviders {
		if name == provider.ProviderOpenCodeGo {
			return false
		}
	}
	return true
}

func cacheSnapshotsEqual(a provider.ModelCache, aErr error, b provider.ModelCache, bErr error) bool {
	if (aErr != nil) != (bErr != nil) {
		return false
	}
	if aErr != nil {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func eligibleProviderDiscoveryIncomplete(eligible map[string]struct{}, discovered map[string][]provider.Model) bool {
	for name := range eligible {
		if _, ok := discovered[name]; !ok {
			return true
		}
	}
	return false
}

func refreshModels(explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider string) {
	refreshModelsWithMode(explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider, apiKeyCommandSkip)
}

func refreshModelsWithMode(explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider string, commandMode apiKeyCommandMode) {
	refreshModelsWithContext(context.Background(), explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider, commandMode)
}

func resolveCredentialForCatalog(ctx context.Context, providerName string, mode apiKeyCommandMode) (cred, method string, err error) {
	cred, method, _, err = resolveCredentialFull(ctx, providerName, "", mode)
	return cred, method, err
}

func refreshModelsWithContext(parent context.Context, explicitProvider, explicitAPIKey, explicitBaseURL, onlyProvider string, commandMode apiKeyCommandMode) {
	if parent == nil {
		parent = context.Background()
	}
	explicitProvider = effectiveCatalogProvider(explicitProvider)
	cached, cachedErr := provider.LoadCache(ModelCachePath())
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()

	openCodeGoCred, openCodeGoMethod := "", ""
	if explicitProvider == provider.ProviderOpenCodeGo && explicitAPIKey != "" {
		openCodeGoCred, openCodeGoMethod = explicitAPIKey, "apikey"
	} else {
		openCodeGoCred, openCodeGoMethod, _, _ = resolveCredentialFull(ctx, provider.ProviderOpenCodeGo, "", commandMode)
	}
	currentScopes := modelProviderScopes(explicitProvider, explicitAPIKey, explicitBaseURL)
	openCodeGoBaseURL := ""
	if explicitProvider == provider.ProviderOpenCodeGo {
		openCodeGoBaseURL = explicitBaseURL
	}
	if openCodeGoMethod == "apikey" && openCodeGoCred != "" {
		currentScopes[provider.ProviderOpenCodeGo] = credentialScopeForEndpoint(openCodeGoCred, openCodeGoBaseURL)
	}
	if cached.IsFresh() &&
		cached.Version == provider.ModelCacheVersion &&
		providerScopesEqual(cached.ProviderScopes, currentScopes) &&
		((onlyProvider != "" && onlyProvider != provider.ProviderOpenCodeGo) || !needsOpenCodeGoRefresh(cached)) {
		return
	}

	discovered := make(map[string][]provider.Model)
	authoritativeDiscovered := make(map[string]bool)
	discoveredScopes := make(map[string]string)
	eligibleProviders := make(map[string]struct{}, len(currentScopes))
	for name := range currentScopes {
		eligibleProviders[name] = struct{}{}
	}
	markEligible := func(name string) {
		eligibleProviders[name] = struct{}{}
	}
	recordDiscovery := func(name string, models []provider.Model, authoritative bool, scope string) {
		discovered[name] = append([]provider.Model(nil), models...)
		if authoritative {
			authoritativeDiscovered[name] = true
		}
		if scope != "" {
			discoveredScopes[name] = scope
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderAnthropic {
		if cred, method, err := resolveCredentialForCatalog(ctx, provider.ProviderAnthropic, commandMode); err == nil && method == "apikey" {
			markEligible(provider.ProviderAnthropic)
			// /v1/models on Anthropic is API-key only; OAuth tokens can
			// also list models via the bearer header, but we skip OAuth
			// here to avoid surprise rate-limit hits on subscription keys.
			if live, err := provider.DiscoverAnthropic(ctx, cred, ""); err == nil {
				recordDiscovery(provider.ProviderAnthropic, live, false, "")
			}
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderOpenAI {
		if cred, method, err := resolveCredentialForCatalog(ctx, provider.ProviderOpenAI, commandMode); err == nil && method == "apikey" {
			markEligible(provider.ProviderOpenAI)
			if live, err := provider.DiscoverOpenAI(ctx, cred, ""); err == nil {
				recordDiscovery(provider.ProviderOpenAI, live, false, "")
			}
		}
	}
	if onlyProvider == "" {
		var ollamaKey string
		if explicitProvider == provider.ProviderOllama && explicitAPIKey != "" {
			ollamaKey = explicitAPIKey
		} else if cred, method, err := resolveCredentialForCatalog(ctx, provider.ProviderOllama, commandMode); err == nil && method == "apikey" {
			ollamaKey = cred
		}
		if ollamaKey != "" {
			markEligible(provider.ProviderOllama)
			baseURL := provider.OllamaCloudBaseURL
			if explicitProvider == provider.ProviderOllama && explicitBaseURL != "" {
				baseURL = explicitBaseURL
			}
			if live, err := discoverOllamaFn(ctx, ollamaKey, baseURL); err == nil {
				scope := credentialScopeForEndpoint(ollamaKey, baseURL)
				recordDiscovery(provider.ProviderOllama, live, false, scope)
			}
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderOpenAICodex {
		if cred, method, accountID, err := resolveCredentialFull(ctx, provider.ProviderOpenAICodex, "", commandMode); err == nil && method == "oauth" {
			markEligible(provider.ProviderOpenAICodex)
			if live, err := provider.DiscoverOpenAICodex(ctx, cred, accountID, ""); err == nil {
				recordDiscovery(provider.ProviderOpenAICodex, live, accountID != "", accountID)
			}
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderOpenCodeGo {
		if openCodeGoMethod == "apikey" {
			markEligible(provider.ProviderOpenCodeGo)
			if live, err := discoverOpenCodeGoFn(ctx, openCodeGoCred, openCodeGoBaseURL); err == nil {
				recordDiscovery(provider.ProviderOpenCodeGo, live, true, credentialScopeForEndpoint(openCodeGoCred, openCodeGoBaseURL))
			}
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderKimi {
		if cred, method, err := resolveCredentialForCatalog(ctx, provider.ProviderKimi, commandMode); err == nil && method == "apikey" {
			markEligible(provider.ProviderKimi)
			if live, err := provider.DiscoverOpenAI(ctx, cred, "https://api.kimi.com/coding/v1"); err == nil {
				for i := range live {
					live[i].Provider = provider.ProviderKimi
					live[i].Source = "live"
				}
				recordDiscovery(provider.ProviderKimi, live, false, "")
			}
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderGoogle {
		if cred, method, err := resolveCredentialForCatalog(ctx, provider.ProviderGoogle, commandMode); err == nil && method == "apikey" {
			markEligible(provider.ProviderGoogle)
			if live, err := provider.DiscoverGoogle(ctx, cred, ""); err == nil {
				recordDiscovery(provider.ProviderGoogle, live, false, "")
			}
		}
	}
	if onlyProvider == "" || onlyProvider == provider.ProviderOpenRouter {
		if _, _, err := resolveCredentialForCatalog(ctx, provider.ProviderOpenRouter, commandMode); err == nil {
			markEligible(provider.ProviderOpenRouter)
			// /models is public; gate on a credential so the picker only
			// fills with OpenRouter's hundreds of routes for users who use it.
			if live, err := provider.DiscoverOpenRouter(ctx, ""); err == nil {
				recordDiscovery(provider.ProviderOpenRouter, live, false, "")
			}
		}
	}

	if len(discovered) == 0 || ctx.Err() != nil {
		return
	}

	modelCatalogMu.Lock()
	defer modelCatalogMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	latestSnapshot, latestErr := provider.LoadCache(ModelCachePath())
	latest := latestSnapshot
	if latest.Version != provider.ModelCacheVersion {
		// Routing metadata from an older cache format is not safe to merge
		// into a newly discovered catalog. Treat it as empty, but compare the
		// raw snapshot below so a concurrent refresh is still detected.
		latest = provider.ModelCache{}
	}
	preserveFullRefreshFreshness := onlyProvider == "" && eligibleProviderDiscoveryIncomplete(eligibleProviders, discovered)
	var all []provider.Model
	var authoritativeProviders []string
	var providerScopes map[string]string
	_, latestHasOpenCodeGo := latestSnapshot.ProviderScopes[provider.ProviderOpenCodeGo]
	keepOpenCodeGo := !cacheSnapshotsEqual(cached, cachedErr, latestSnapshot, latestErr) && latestHasOpenCodeGo
	if keepOpenCodeGo {
		// Another runtime replaced the cache while this discovery was in
		// flight and owns newer OpenCode Go scope data. Keep its scope and
		// still publish any unrelated providers that this refresh
		// discovered. When the newer snapshot carries no OpenCode Go scope,
		// this refresh's own discovery is the only such data and is
		// published below instead of being discarded.
		delete(discovered, provider.ProviderOpenCodeGo)
		delete(authoritativeDiscovered, provider.ProviderOpenCodeGo)
		delete(discoveredScopes, provider.ProviderOpenCodeGo)
	}
	if len(discovered) == 0 {
		return
	}
	if keepOpenCodeGo {
		latest = filterCacheByProviderScopesExcept(latest, currentScopes, provider.ProviderOpenCodeGo)
	} else {
		latest = filterCacheByProviderScopes(latest, currentScopes)
	}
	all = append([]provider.Model(nil), latest.Models...)
	authoritativeProviders = append([]string(nil), latest.AuthoritativeProviders...)
	providerScopes = make(map[string]string, len(latest.ProviderScopes))
	for name, scope := range latest.ProviderScopes {
		providerScopes[name] = scope
	}
	for name, live := range discovered {
		all = filterModelsByProvider(all, name)
		authoritativeProviders = filterProviderNames(authoritativeProviders, name)
		delete(providerScopes, name)
		all = append(all, live...)
		if authoritativeDiscovered[name] {
			authoritativeProviders = append(authoritativeProviders, name)
		}
		if scope := discoveredScopes[name]; scope != "" {
			providerScopes[name] = scope
		}
	}
	if len(all) == 0 && len(authoritativeProviders) == 0 {
		return
	}
	if ctx.Err() != nil {
		return
	}
	provider.SetLiveModelsForProviders(all, authoritativeProviders)
	fetchedAt := time.Now().UTC()
	if onlyProvider != "" {
		if latest.Version == provider.ModelCacheVersion {
			// A partial refresh must not make an otherwise stale full
			// catalog look fresh to the next CLI refresh.
			fetchedAt = latest.FetchedAt
		} else {
			fetchedAt = time.Time{}
		}
	} else if preserveFullRefreshFreshness {
		// A failed eligible discovery must not make stale metadata appear
		// fresh merely because another provider refreshed successfully.
		fetchedAt = latest.FetchedAt
	}
	if ctx.Err() != nil {
		return
	}
	_ = provider.SaveCache(ModelCachePath(), provider.ModelCache{
		Version:                provider.ModelCacheVersion,
		FetchedAt:              fetchedAt,
		Models:                 all,
		AuthoritativeProviders: authoritativeProviders,
		ProviderScopes:         providerScopes,
	})
}
