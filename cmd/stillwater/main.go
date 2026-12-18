package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sydlexius/stillwater/internal/api"
	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/auth"
	"github.com/sydlexius/stillwater/internal/backup"
	"github.com/sydlexius/stillwater/internal/cli"
	"github.com/sydlexius/stillwater/internal/collision"
	"github.com/sydlexius/stillwater/internal/config"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/database"
	"github.com/sydlexius/stillwater/internal/dupimages"
	"github.com/sydlexius/stillwater/internal/encryption"
	"github.com/sydlexius/stillwater/internal/event"
	"github.com/sydlexius/stillwater/internal/filesystem"
	"github.com/sydlexius/stillwater/internal/i18n"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/imagebridge"
	"github.com/sydlexius/stillwater/internal/langpref"
	"github.com/sydlexius/stillwater/internal/library"
	"github.com/sydlexius/stillwater/internal/logging"
	"github.com/sydlexius/stillwater/internal/maintenance"
	"github.com/sydlexius/stillwater/internal/mbidcheck"
	"github.com/sydlexius/stillwater/internal/nfo"
	"github.com/sydlexius/stillwater/internal/platform"
	"github.com/sydlexius/stillwater/internal/provider"
	"github.com/sydlexius/stillwater/internal/provider/aiblock"
	"github.com/sydlexius/stillwater/internal/provider/audiodb"
	"github.com/sydlexius/stillwater/internal/provider/deezer"
	"github.com/sydlexius/stillwater/internal/provider/discogs"
	"github.com/sydlexius/stillwater/internal/provider/duckduckgo"
	"github.com/sydlexius/stillwater/internal/provider/fanarttv"
	"github.com/sydlexius/stillwater/internal/provider/genius"
	"github.com/sydlexius/stillwater/internal/provider/lastfm"
	"github.com/sydlexius/stillwater/internal/provider/musicbrainz"
	"github.com/sydlexius/stillwater/internal/provider/spotify"
	"github.com/sydlexius/stillwater/internal/provider/wikidata"
	"github.com/sydlexius/stillwater/internal/provider/wikipedia"
	"github.com/sydlexius/stillwater/internal/publish"
	"github.com/sydlexius/stillwater/internal/pushledger"
	"github.com/sydlexius/stillwater/internal/rule"
	"github.com/sydlexius/stillwater/internal/scanner"
	"github.com/sydlexius/stillwater/internal/scraper"
	"github.com/sydlexius/stillwater/internal/server"
	"github.com/sydlexius/stillwater/internal/settingsio"
	"github.com/sydlexius/stillwater/internal/settingsvalidate"
	"github.com/sydlexius/stillwater/internal/updater"
	"github.com/sydlexius/stillwater/internal/version"
	"github.com/sydlexius/stillwater/internal/watcher"
	"github.com/sydlexius/stillwater/internal/webhook"
	"github.com/sydlexius/stillwater/web/static"
	"github.com/sydlexius/stillwater/web/templates"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
	"golang.org/x/time/rate"
)

func main() {
	// Handle subcommands before starting the server.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			printVersion(os.Stdout)
			return
		case "reset-credentials":
			if err := resetCredentials(); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	// Parse global flags. cli.Flags is the source of truth for flag metadata;
	// cmd/gen-cli-reference reads the same struct to generate the CLI reference
	// page in docs/. Any new flag must be added there first so that the
	// generated docs stay in sync (the generator fails loudly if a flag: field
	// lacks a desc: tag).
	var cliFlags cli.Flags
	if err := cli.RegisterFlags(flag.CommandLine, &cliFlags); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}
	flag.Parse()

	handled, err := dispatchFlagCommand(cliFlags, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if handled {
		return
	}

	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// dispatchFlagCommand runs the one-shot flag command selected by flags, if
// any. It returns handled=true when a flag command ran (successfully or not):
// THE CALLER MUST NOT FALL THROUGH TO run() ON A HANDLED COMMAND. That
// non-fall-through is the second half of every flag's contract -- for
// -lock-damage-dry-run especially, falling through would boot a live server
// against the operator's database copy and run the REAL write pass the dry
// run exists to preview. Extracted from main() so a test can pin exactly
// that: main() itself is untestable (os.Exit, coverage-ignored), which is how
// the fall-through went unasserted.
func dispatchFlagCommand(cliFlags cli.Flags, stderr io.Writer) (handled bool, err error) {
	if cliFlags.ResetPassword {
		if cliFlags.NewPassword != "" {
			_, _ = fmt.Fprintln(stderr, "warning: --new-password exposes the password in process arguments; consider using the interactive prompt instead")
		}
		return true, resetPassword(cliFlags.Username, cliFlags.NewPassword)
	}

	if cliFlags.LockDamageDryRun {
		return true, runLockDamageDryRun(false)
	}

	if cliFlags.LockDamagePreGuardDryRun {
		return true, runLockDamageDryRun(true)
	}

	if cliFlags.LockDamagePreGuardRepair {
		// The one flag command here that WRITES. It logs to stderr like the
		// dry runs print to stdout: this path never reaches setupLogging, so
		// without an explicit logger the pass would restore rows and say
		// nothing at all.
		return true, runLockDamagePreGuardRepair(
			slog.New(slog.NewTextHandler(stderr, nil)),
			cliFlags.LockDamagePreGuardApprove)
	}

	return false, nil
}

// Application holds all initialized state for a Stillwater server instance.
// Fields are populated in sequence by the staged init phases and consumed by
// the listener and background-worker phases.
type Application struct {
	// Phase: loadConfig
	cfg         *config.Config
	configPath  string
	scaffolded  bool
	scaffoldErr error

	// Phase: setupLogging
	logManager *logging.Manager
	logger     *slog.Logger

	// Phase: openStorage
	db            *sql.DB
	imageCacheDir string

	// Phase: wireSecurity
	encryptor *encryption.Encryptor

	// Phase: buildServices
	authService         *auth.Service
	authRegistry        *auth.Registry
	artistService       *artist.Service
	historyService      *artist.HistoryService
	libraryService      *library.Service
	defaultLibID        string
	platformService     *platform.Service
	connectionService   *connection.Service
	ruleService         *rule.Service
	ruleEngine          *rule.Engine
	ruleScheduler       *rule.Scheduler
	ruleScheduleMinutes int
	imageBridge         *imagebridge.Bridge
	scannerService      *scanner.Service
	rateLimiters        *provider.RateLimiterMap
	providerSettings    *provider.SettingsService
	providerRegistry    *provider.Registry
	webSearchRegistry   *provider.WebSearchRegistry
	orchestrator        *provider.Orchestrator
	scraperService      *scraper.Service
	nfoSnapshotService  *nfo.SnapshotService
	nfoSettingsService  *nfo.NFOSettingsService
	fsCheck             *rule.SharedFSCheck
	expectedWrites      *watcher.ExpectedWrites
	publisher           *publish.Publisher
	collisionNotifier   *collision.Notifier
	pipeline            *rule.Pipeline
	imageDupFixer       *rule.ImageDuplicateFixer
	extraneousFixer     *rule.ExtraneousImagesFixer
	// fanartRemovals is the ONE shared recorder for local fanart deletions
	// (#3175 S2c); the router, built later, reuses it.
	fanartRemovals      *img.FanartRemovalRecorder
	platformDupSweep    *publish.PlatformDupSweep
	bulkService         *rule.BulkService
	bulkExecutor        *rule.BulkExecutor
	eventBus            *event.Bus
	webhookService      *webhook.Service
	webhookDispatcher   *webhook.Dispatcher
	backupService       *backup.Service
	maintenanceService  *maintenance.Service
	registryRepairCache *maintenance.RegistryRepairCache
	lockSyncService     *connection.LockSync
	settingsIOService   *settingsio.Service
	updaterService      *updater.Service
	probeCache          *watcher.ProbeCache
	healthSub           *rule.HealthSubscriber
	dirtySub            *rule.DirtySubscriber
	i18nBundle          *i18n.Bundle
	router              *api.Router

	// lockDamageRepairDone is closed by startLockDamageRepair's goroutine
	// when the one-shot pass returns, tracking the ONLY background worker
	// (#3088) that startListeners launches with no other way to observe
	// completion. nil until startLockDamageRepair runs; a shutdown that
	// races the very first line of startListeners (nothing started yet)
	// finds it nil and skips the drain rather than blocking on a channel
	// that will never close. See drainLockDamageRepair.
	lockDamageRepairDone chan struct{}

	// registryRepairCheckDone is closed when the registry-repair detector
	// loop (#2678) returns; nil until startRegistryRepairCheck runs. See
	// drainRegistryRepairCheck.
	registryRepairCheckDone chan struct{}
	// existsFlagScannerDone is closed when the exists_flag scanner loop exits;
	// its pass now writes and runs a detector scan, so shutdown drains it too.
	existsFlagScannerDone chan struct{}

	// aiBlocklist is the runtime-fetched AI-image blocklist (#2310), built in
	// wireProviders; aiBlocklistDone closes when its refresh loop exits and
	// stays nil when the loop never started. See newAIBlocklist and
	// startAIBlocklist.
	aiBlocklist     *aiblock.Store
	aiBlocklistDone <-chan struct{}

	// Testing seams: override these via functional options before calling run phases.
	encKeyResolver func(cfg *config.Config, logger *slog.Logger) (string, error)
	dbOpener       func(path string) (*sql.DB, error)
}

// Option is a functional option for Application.
type Option func(*Application)

// WithEncKeyResolver overrides the encryption key resolver (used in tests).
func WithEncKeyResolver(fn func(cfg *config.Config, logger *slog.Logger) (string, error)) Option {
	return func(a *Application) { a.encKeyResolver = fn }
}

// WithDBOpener overrides the database opener (used in tests).
func WithDBOpener(fn func(path string) (*sql.DB, error)) Option {
	return func(a *Application) { a.dbOpener = fn }
}

// newApplication creates an Application with production defaults.
func newApplication(opts ...Option) *Application {
	a := &Application{
		encKeyResolver: resolveEncryptionKey,
		// The seam produces the long-lived RUNTIME pool, which must enforce
		// foreign keys on every connection (#2272), so it defaults to
		// OpenRuntime. Migrations open a separate FK-off handle via
		// database.Open directly (not through this seam). Tests override this
		// to inject a substitute pool.
		dbOpener: database.OpenRuntime,
	}
	for _, o := range opts {
		o(a)
	}
	return a
}

// run is the top-level server lifecycle. It initializes all phases in order
// and blocks until the server exits.
//
// Each defer is registered immediately after the phase that acquires the
// resource, so cleanup fires even when a later phase fails. LIFO order:
// scanner shutdown -> webhook drains -> listener stop -> eventBus.Stop ->
// logManager.Close -> db.Close.
func run() error {
	a := newApplication()

	// Safety: SW_FORCE_PROVIDER_ERROR must never be set in a production binary.
	// A release build with this env var active would silently break every
	// provider-dependent surface for real users. Refuse to start so the
	// operator immediately sees what to unset.
	//
	// IsReleaseBuild keys off version.BuildType (set to "release" only by the
	// goreleaser configs), so `make build`, IDE builds, and the provider-failure
	// smoke harness all report false here and the guard does not fire on them.
	if os.Getenv("SW_FORCE_PROVIDER_ERROR") != "" && version.IsReleaseBuild() {
		return fmt.Errorf(
			"SW_FORCE_PROVIDER_ERROR is set but this is a release build -- " +
				"this env var is reserved for smoke testing only; unset it before starting",
		)
	}

	if err := refuseRegistryRepairSeam(os.Getenv(registryRepairCheckEveryEnv), version.IsReleaseBuild()); err != nil {
		return err
	}

	if err := a.loadConfig(); err != nil {
		return err
	}
	if err := a.setupLogging(); err != nil {
		return err
	}
	defer a.logManager.Close() //nolint:errcheck // Close error not actionable on cleanup

	if err := a.openStorage(); err != nil {
		return err
	}
	defer func() {
		if err := a.db.Close(); err != nil {
			a.logger.Error("closing database", "error", err)
		}
	}()

	if err := a.wireSecurity(); err != nil {
		return err
	}
	if err := a.buildServices(); err != nil {
		return err
	}
	// eventBus.Start() is launched inside buildServices; register Stop here so
	// cleanup fires if startListeners fails or returns early.
	defer a.eventBus.Stop()

	if err := a.startListeners(); err != nil {
		return err
	}
	return nil
}

// loadConfig reads configuration from the environment and config file.
// It also performs first-run scaffolding when SW_CONFIG_PATH is set.
func (a *Application) loadConfig() error {
	rawConfigPath, configPathSet := os.LookupEnv("SW_CONFIG_PATH")
	configPath := rawConfigPath
	if configPath == "" {
		configPath = "/config/config.toml"
	}

	// First-run scaffolding: create a commented config.toml at configPath when
	// the file is missing so admins have a documented starting point. A failure
	// here is non-fatal; in-code defaults plus env vars are sufficient to boot.
	//
	// Only scaffold when the operator has explicitly opted in via a non-empty
	// SW_CONFIG_PATH. Native binary installs that boot with only SW_DB_PATH
	// and SW_MUSIC_PATH would otherwise log a "could not write scaffold"
	// warning every startup just because the container default /config is
	// unwritable on a host filesystem. An explicit SW_CONFIG_PATH="" must be
	// treated the same as "not set" so the empty-string escape hatch is not
	// surprising. The container image sets SW_CONFIG_PATH to a real path, so
	// the Docker first-run experience is preserved.
	if configPathSet && rawConfigPath != "" {
		a.scaffolded, a.scaffoldErr = config.EnsureScaffold(configPath)
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	a.cfg = cfg
	a.configPath = configPath
	return nil
}

// setupLogging initializes the structured logging manager from the loaded
// configuration. After this phase, a.logger and a.logManager are available.
func (a *Application) setupLogging() error {
	if a.cfg == nil {
		return errors.New("setupLogging: loadConfig must run first")
	}
	logCfg := logging.Config{
		Level:  a.cfg.Logging.Level,
		Format: a.cfg.Logging.Format,
	}
	logManager, logger := logging.NewManager(logCfg)
	a.logManager = logManager
	a.logger = logger
	slog.SetDefault(logger)

	// Warn (but do not abort) if the version ldflags injection is malformed.
	if err := version.Validate(); err != nil {
		logger.Warn("version validation failed; auto-updater will be unable to compare versions. "+
			"Run a release build via goreleaser, or check the -ldflags injection in the build pipeline",
			"error", err)
	}

	if a.scaffoldErr != nil {
		logger.Warn("could not write first-run config scaffold",
			"path", a.configPath, "error", a.scaffoldErr)
	} else if a.scaffolded {
		logger.Info("wrote first-run config scaffold", "path", a.configPath)
	}

	// Warn (but do not abort) when the config file was loaded from the
	// deprecated YAML format. YAML still parses today; TOML is the supported
	// format going forward (issue #1274). The config package is logger-free,
	// so it records the format on the loaded Config and we emit the WARN here,
	// once logging is up.
	if a.cfg.DeprecatedYAMLFormat {
		logger.Warn("YAML config format is deprecated; convert to TOML. "+
			"See https://sydlexius.github.io/stillwater/how-to/convert-yaml-to-toml/",
			"path", a.configPath)
	}
	return nil
}

// migrateSchema runs all pending goose migrations against a short-lived handle
// opened via database.Open (whose DSN does not set foreign_keys) and closes it.
//
// Issue #2272: the migration handle deliberately does NOT force FK enforcement
// the way the runtime pool (OpenRuntime) does. Individual migrations toggle
// PRAGMA foreign_keys themselves as needed (e.g. 015 rebuilds the artists table
// with FK off; 009/019 sweep orphaned child rows), so forcing it on for the
// whole run would obstruct them. This handle opens the real path directly (not
// through any seam) and is closed before the caller opens the long-lived runtime
// pool, so the two never contend for SQLite's single writer connection.
func migrateSchema(dbPath string) error {
	// #2272 review: the two-pool bootstrap opens the migration handle and the
	// runtime pool on SEPARATE sequential connections, so an in-memory database
	// (:memory:) would lose its schema between them. Reject it with a clear
	// error rather than silently serving an empty schema -- the runtime DB must
	// be file-backed. (DB-layer unit tests that want an in-memory database call
	// database.Open directly, not this bootstrap path.)
	if isInMemoryPath(dbPath) {
		return fmt.Errorf("in-memory database path %q is not supported: the FK-off migration handle and the FK-on runtime pool are separate connections and cannot share an in-memory schema; configure a file-backed database path", dbPath)
	}
	migDB, err := database.Open(dbPath)
	if err != nil {
		return fmt.Errorf("opening database for migrations: %w", err)
	}
	if err := database.Migrate(migDB); err != nil {
		_ = migDB.Close()
		return fmt.Errorf("running migrations: %w", err)
	}
	if err := migDB.Close(); err != nil {
		return fmt.Errorf("closing migration database handle: %w", err)
	}
	return nil
}

// isInMemoryPath reports whether dbPath refers to a SQLite in-memory database,
// which cannot be shared across the separate migration and runtime connections
// the #2272 two-pool bootstrap opens.
func isInMemoryPath(dbPath string) bool {
	p := strings.ToLower(strings.TrimSpace(dbPath))
	// Covers ":memory:", the "file::memory:?cache=shared" URI form, and the
	// "file:name?mode=memory" DSN form. A real on-disk path never contains
	// ":memory:" or "mode=memory".
	return strings.Contains(p, ":memory:") || strings.Contains(p, "mode=memory")
}

// openMigratedRuntimeDB migrates the schema FK-off, then opens and returns the
// long-lived FK-ON runtime pool (database.OpenRuntime, whose DSN sets
// foreign_keys(1) so ON DELETE CASCADE fires on every connection). It runs the
// non-mutating VerifyForeignKeys self-check before returning. This is the
// bootstrap used by the offline CLI recovery commands (resetCredentials /
// resetPassword); the server's openStorage inlines the equivalent steps so it
// can route the runtime pool through the a.dbOpener test seam.
func openMigratedRuntimeDB(dbPath string) (*sql.DB, error) {
	if err := migrateSchema(dbPath); err != nil {
		return nil, err
	}
	db, err := database.OpenRuntime(dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	if err := database.VerifyForeignKeys(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("verifying foreign keys: %w", err)
	}
	return db, nil
}

// openStorage runs pending migrations on a short-lived foreign-keys-OFF handle,
// then opens the long-lived runtime pool and VERIFIES that foreign-key
// enforcement is active on it (the OpenRuntime DSN pragma is the mechanism; the
// verification is non-mutating -- see #2272). It then reloads logging settings
// from the DB and derives the image cache directory.
func (a *Application) openStorage() error {
	if a.logger == nil {
		return errors.New("openStorage: setupLogging must run first")
	}
	// Issue #2272: run migrations FK-OFF on a short-lived handle, then serve
	// from a long-lived FK-ON runtime pool. The runtime pool comes from
	// a.dbOpener (default database.OpenRuntime) so tests can inject a
	// substitute; migrations always use the real FK-off database.Open path.
	if err := migrateSchema(a.cfg.Database.Path); err != nil {
		return err
	}

	db, err := a.dbOpener(a.cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("opening database: %w", err)
	}

	// Verification self-check: confirm FK enforcement is genuinely active on a
	// FRESH connection from the runtime pool (the OpenRuntime DSN pragma is the
	// actual mechanism; this non-mutating check fails loudly if a driver/DSN
	// regression left it off). Assign a.db only after it passes so a failed
	// verify leaves a.db nil and does not leak the handle.
	if err := database.VerifyForeignKeys(db); err != nil {
		_ = db.Close()
		return fmt.Errorf("verifying foreign keys on runtime pool: %w", err)
	}
	a.db = db
	a.logger.Info("database ready", slog.String("path", a.cfg.Database.Path))

	// Reload logging settings from DB (overrides config file values if present).
	loadDBLoggingConfig(context.Background(), db, a.logManager, a.logger)

	// Derive the image cache directory once so the publisher, API router, and
	// maintenance service all agree on where cached artist images live.
	a.imageCacheDir = filepath.Join(filepath.Dir(a.cfg.Database.Path), "cache", "images")
	return nil
}

// wireSecurity resolves the encryption key, constructs the encryptor, and
// resolves (or auto-generates) the CSRF signing secret.
func (a *Application) wireSecurity() error {
	if a.db == nil {
		return errors.New("wireSecurity: openStorage must run first")
	}
	encKey, err := a.encKeyResolver(a.cfg, a.logger)
	if err != nil {
		return fmt.Errorf("resolving encryption key: %w", err)
	}
	encryptor, _, err := encryption.NewEncryptor(encKey)
	if err != nil {
		return fmt.Errorf("creating encryptor: %w", err)
	}
	a.encryptor = encryptor

	// Resolve (or auto-generate + persist) the CSRF signing secret so that
	// cfg.Auth.SessionSecret is non-empty before the router is constructed.
	// This guarantees NewCSRF never receives an empty or too-short secret
	// in a default deploy with no SW_SESSION_SECRET configured.
	sessionSecret, err := resolveSessionSecret(a.cfg, a.logger)
	if err != nil {
		return fmt.Errorf("resolving session secret: %w", err)
	}
	a.cfg.Auth.SessionSecret = sessionSecret

	return nil
}

// buildServices constructs all domain services and wires their dependencies.
// This phase delegates to three cohesive sub-phases (wireAuth, wireProviders,
// wireRuleEngine) before wiring event subscriptions and building the HTTP router.
func (a *Application) buildServices() error {
	if a.encryptor == nil {
		return errors.New("buildServices: wireSecurity must run first")
	}
	db := a.db
	cfg := a.cfg
	logger := a.logger
	ctx := context.Background()

	a.wireAuth(ctx)
	if err := a.wireProviders(ctx); err != nil {
		return err
	}
	// wireEventBus must run before wireRuleEngine: publish.New stores the
	// Notifier adapter that wraps a.eventBus, so the bus pointer has to
	// exist at construction time. A nil bus there silently no-ops every
	// connection.push_failed event (busNotifier.NotifyConnectionPushFailed
	// returns early on n.bus == nil), so the operator never sees the toast.
	wireEventBus(a, logger)
	// Track the goroutine so we can stop it if any phase below fails.
	// run() registers its own Stop only after buildServices returns
	// successfully; without this guard a wireRuleEngine error would
	// orphan the event-bus goroutine until process exit.
	busOwned := true
	defer func() {
		if busOwned {
			a.eventBus.Stop()
		}
	}()
	if err := a.wireRuleEngine(ctx, logger); err != nil {
		return err
	}

	wireInfraServices(ctx, a, db, cfg, logger)
	// The locked-field damage repair (#3075) needs the artist service and
	// history repository, both built by wireAuth above; wireInfraServices
	// cannot pass them to NewService because it runs with only db and cfg in
	// its contract.
	a.maintenanceService.SetLockDamageDeps(a.historyService.Repo(), a.artistService)
	applyPersistedBasePath(ctx, db, cfg, logger)
	wireEventSubscriptions(a)

	logger.Info("starting stillwater",
		slog.String("version", version.Version),
		slog.String("commit", version.Commit),
	)

	// Probe filesystem notification support for each library path.
	a.probeCache = watcher.NewProbeCache()
	if probLibs, probErr := a.libraryService.List(ctx); probErr != nil {
		logger.Error("listing libraries for probe", "error", probErr)
	} else {
		a.probeCache.ProbeAll(ctx, probLibs, logger)
	}

	resolveRuleSchedule(a, db, logger)

	// --- i18n ---
	i18nBundle, err := i18n.LoadEmbedded()
	if err != nil {
		return fmt.Errorf("loading i18n bundle: %w", err)
	}
	a.i18nBundle = i18nBundle

	// --- HTTP router ---
	a.registryRepairCache = &maintenance.RegistryRepairCache{}
	a.router = api.NewRouter(api.RouterDeps{
		// The maintenance scheduler refreshes dupimages.Shared(), so the router
		// must own that same instance.
		DupImageCache:      dupimages.Shared(),
		RepairCache:        a.registryRepairCache,
		AuthService:        a.authService,
		AuthRegistry:       a.authRegistry,
		ArtistService:      a.artistService,
		HistoryService:     a.historyService,
		ScannerService:     a.scannerService,
		PlatformService:    a.platformService,
		ProviderSettings:   a.providerSettings,
		ProviderRegistry:   a.providerRegistry,
		WebSearchRegistry:  a.webSearchRegistry,
		RateLimiters:       a.rateLimiters,
		Orchestrator:       a.orchestrator,
		RuleService:        a.ruleService,
		RuleEngine:         a.ruleEngine,
		Pipeline:           a.pipeline,
		BulkService:        a.bulkService,
		BulkExecutor:       a.bulkExecutor,
		NFOSnapshotService: a.nfoSnapshotService,
		NFOSettingsService: a.nfoSettingsService,
		ConnectionService:  a.connectionService,
		ScraperService:     a.scraperService,
		LibraryService:     a.libraryService,
		WebhookService:     a.webhookService,
		WebhookDispatcher:  a.webhookDispatcher,
		BackupService:      a.backupService,
		LogManager:         a.logManager,
		MaintenanceService: a.maintenanceService,
		SettingsIOService:  a.settingsIOService,
		UpdaterService:     a.updaterService,
		ProbeCache:         a.probeCache,
		ExpectedWrites:     a.expectedWrites,
		EventBus:           a.eventBus,
		CollisionNotifier:  a.collisionNotifier,
		DB:                 db,
		Logger:             logger,
		BasePath:           cfg.Server.BasePath,
		BasePathFromEnv:    cfg.Server.BasePathFromEnv,
		UX:                 cfg.Server.UX,
		TLSStatus:          buildTLSStatus(cfg),
		HTTP3Port:          server.EffectiveHTTP3Port(cfg),
		StaticFS:           static.FS,
		ImageCacheDir:      a.imageCacheDir,
		Publisher:          a.publisher,
		RuleScheduler:      a.ruleScheduler,
		I18nBundle:         a.i18nBundle,
		Encryptor:          a.encryptor,
		SessionSecret:      cfg.Auth.SessionSecret,
		TrustedProxies:     cfg.Server.TrustedProxies,
		MusicLibraryPath:   cfg.Music.LibraryPath,
	})

	// Wire the conflict gate into the publisher so the background artwork
	// reconciler respects the same conflict ledger as the HTTP handlers.
	// NewRouter creates the gate from the same ConnectionService as the
	// publisher; doing this after NewRouter avoids a two-phase construction.
	a.publisher.SetImageWriteGate(a.router.ConflictGate())
	// #3175 S2c: record the local fanart deletions the API handlers perform,
	// so the later stale-tail slice can tell them apart from files that
	// vanished by hand. The recorder was built and wired into the rule
	// pipeline in wireRuleEngine (which runs before this block); the router
	// reuses the same instance.
	a.router.SetFanartRemovalRecorder(a.fanartRemovals)
	// #3138: the duplicate-images rule's opt-in platform phase. Wired here, not
	// at construction, because its post-delete cache invalidation lives on the
	// Router; until this line the phase refuses rather than delete uninvalidated.
	a.imageDupFixer.SetPlatformPruner(a.publisher, a.router.InvalidatePlatformBackdropCaches)
	// #3138 S3a: the detection-only sweep that caches per-artist platform
	// near-duplicates for the rule's checker. Built here so its cache observes
	// backdrop writes before any request can make one; started in startListeners.
	// It does no platform I/O unless the rule's prune_platform_copies option is on.
	a.platformDupSweep = publish.NewPlatformDupSweep(a.publisher, a.ruleService.PlatformDupSweepPolicy,
		publish.PlatformDupSweepConfig{}, logger)
	// #3138 S3b: the rule's checker reads that cache (never the platform). A
	// finding that appears or goes away changes the rule result with no artist
	// write, so it marks the artist dirty for the incremental Run Rules.
	dupCache := a.platformDupSweep.Cache()
	dupCache.SetFindingObserver(func(artistID string) {
		// One second ahead: stamps hold whole seconds and dirty is a strict
		// dirty_since > rules_evaluated_at. A fix drops the finding inside the run
		// that then stamps its evaluation, so a same-second mark would be lost.
		if err := a.artistService.MarkDirty(context.Background(), artistID, time.Now().UTC().Add(time.Second)); err != nil {
			logger.Warn("marking artist dirty after a platform duplicate finding changed",
				slog.String("artist_id", artistID), slog.String("error", err.Error()))
		}
	})
	a.ruleEngine.SetPlatformDupCache(dupCache)
	a.imageDupFixer.SetPlatformDupCache(dupCache)

	// Hand ownership to run(): the caller's deferred Stop now owns the
	// bus lifecycle. Clearing the flag prevents the deferred Stop above
	// from firing on the success path. Must be the LAST thing before
	// `return nil` so every fallible step in buildServices (i18n bundle
	// load, router construction, etc.) is still guarded by the deferred
	// Stop if it errors.
	busOwned = false
	return nil
}

// wireEventBus initializes the event bus and starts it. The corresponding
// Stop is deferred in run() immediately after buildServices returns.
func wireEventBus(a *Application, logger *slog.Logger) {
	a.eventBus = event.NewBus(logger, 256)
	go a.eventBus.Start()
	a.webhookService = webhook.NewService(a.db)
	a.webhookDispatcher = webhook.NewDispatcher(a.webhookService, logger)
}

// wireInfraServices wires backup, maintenance, settingsIO, and updater
// services that depend only on db and cfg.
func wireInfraServices(ctx context.Context, a *Application, db *sql.DB, cfg *config.Config, logger *slog.Logger) {
	backupDir := cfg.Backup.Path
	if backupDir == "" {
		backupDir = filepath.Join(filepath.Dir(cfg.Database.Path), "backups")
	}
	a.backupService = backup.NewService(db, backupDir, cfg.Backup.RetentionCount, logger)
	if dbRetention := getDBIntSetting(ctx, db, "backup_retention_count", 0); dbRetention > 0 {
		a.backupService.SetRetention(dbRetention)
	}
	if dbMaxAge := getDBIntSetting(ctx, db, "backup_max_age_days", -1); dbMaxAge >= 0 {
		a.backupService.SetMaxAgeDays(dbMaxAge)
	}
	a.maintenanceService = maintenance.NewService(db, cfg.Database.Path, a.imageCacheDir, logger)
	a.settingsIOService = settingsio.NewService(db, a.providerSettings, a.connectionService, a.platformService, a.webhookService).
		WithRuleService(a.ruleService).
		WithScraperService(a.scraperService)
	a.updaterService = updater.NewService(db, logger)
}

// wireEventSubscriptions connects the event bus to the webhook dispatcher,
// scanner, bulk executor, FSCache invalidator, health subscriber, and dirty
// subscriber. All services wired here must be initialized before this call.
func wireEventSubscriptions(a *Application) {
	// event.WebhookEventTypes is the single source of truth for the
	// webhook-eligible event set; the API validates subscriptions and openapi
	// documents the enum against the same list (#2009 #6).
	for _, eventType := range event.WebhookEventTypes() {
		a.eventBus.Subscribe(eventType, a.webhookDispatcher.HandleEvent)
	}
	a.scannerService.SetEventBus(a.eventBus)
	a.bulkExecutor.SetEventBus(a.eventBus)
	if fsCache := a.ruleEngine.FSCache(); fsCache != nil {
		for _, eventType := range []event.Type{event.FSDirCreated, event.FSDirRemoved, event.FSUnexpectedWrite} {
			a.eventBus.Subscribe(eventType, func(ev event.Event) {
				if p, ok := ev.Data["path"].(string); ok && p != "" {
					fsCache.InvalidatePath(p)
				}
			})
		}
	}
	a.healthSub = rule.NewHealthSubscriber(a.ruleEngine, a.artistService, a.logger)
	a.eventBus.Subscribe(event.ArtistUpdated, a.healthSub.HandleEvent)
	a.dirtySub = rule.NewDirtySubscriber(a.artistService, a.logger)
	a.eventBus.Subscribe(event.ArtistUpdated, a.dirtySub.HandleEvent)
}

// resolveRuleSchedule reads the rule schedule interval from the settings table,
// migrating legacy hours-to-minutes entries, and initializes the scheduler when
// the interval is at least 5 minutes.
func resolveRuleSchedule(a *Application, db *sql.DB, logger *slog.Logger) {
	ctx := context.Background()
	a.ruleScheduleMinutes = getDBIntSetting(ctx, db, "rule_schedule.interval_minutes", 0)
	if a.ruleScheduleMinutes == 0 {
		if legacyHours := getDBIntSetting(ctx, db, "rule_schedule.interval_hours", 0); legacyHours > 0 {
			a.ruleScheduleMinutes = legacyHours * 60
			_, _ = db.ExecContext(ctx,
				`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
				"rule_schedule.interval_minutes", fmt.Sprintf("%d", a.ruleScheduleMinutes),
				time.Now().UTC().Format(time.RFC3339))
			_, _ = db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, "rule_schedule.interval_hours")
			logger.Info("migrated rule schedule from hours to minutes", "minutes", a.ruleScheduleMinutes)
		}
	}
	// Bound-check the persisted rule_schedule.interval_minutes before using it.
	// Legacy rows are read without validation, so out-of-range values that would
	// overflow time.Duration*time.Minute are ignored and the scheduler stays off.
	if a.ruleScheduleMinutes > 0 && a.ruleScheduleMinutes > settingsvalidate.MaxRuleScheduleMinutes {
		logger.Warn("ignoring persisted rule_schedule.interval_minutes: value out of range", "stored_value", a.ruleScheduleMinutes, "max", settingsvalidate.MaxRuleScheduleMinutes)
		a.ruleScheduleMinutes = 0
	}
	if a.ruleScheduleMinutes >= 5 {
		a.ruleScheduler = rule.NewScheduler(a.pipeline, a.ruleService, a.artistService, logger)
		langprefRepo := langpref.NewRepository(db)
		a.ruleScheduler.SetLangPrefProvider(langprefRepo.EffectiveForBackground)
		// Seed the scheduler's in-memory lastRunAt from the DB so the
		// dashboard's "Last evaluated" stat reflects the most recent previous-
		// session evaluation after a server restart (#1796). Without this, the
		// stat always shows "Never" until the first tick fires because lastRunAt
		// is zero-initialized and never persisted across restarts.
		if ts, err := a.artistService.LatestRulesEvaluatedAt(ctx); err != nil {
			logger.Warn("could not seed last-evaluated timestamp from DB", "error", err)
		} else if ts != nil {
			a.ruleScheduler.SeedLastEvaluated(*ts)
			logger.Debug("seeded scheduler last-evaluated from DB", "ts", ts.String())
		}
	} else if a.ruleScheduleMinutes > 0 && a.ruleScheduleMinutes < 5 {
		logger.Warn("rule scheduler interval too short (minimum 5 minutes); scheduler not started",
			"minutes", a.ruleScheduleMinutes)
	}
}

// wireAuth wires library, artist, history, platform, connection, and the
// authentication service / registry (plus any external auth provider
// configured in the settings table -- emby / jellyfin). All failure modes
// today are log-and-degrade: external auth provider construction Warns on
// error and skips that provider, so the function never returns a non-nil
// error and the signature has no error return (per unparam).
func (a *Application) wireAuth(ctx context.Context) {
	db := a.db
	logger := a.logger
	cfg := a.cfg

	// --- Library ---
	a.libraryService = library.NewService(db)
	a.defaultLibID = backfillDefaultLibrary(ctx, a.libraryService, cfg.Music.LibraryPath, db, logger)

	// --- Artist / History ---
	a.artistService = artist.NewService(db)
	a.historyService = artist.NewHistoryService(db)
	a.artistService.SetHistoryService(a.historyService)

	// --- Platform / Connection ---
	a.platformService = platform.NewService(db)
	a.connectionService = connection.NewService(db, a.encryptor)

	// --- Auth ---
	a.authService = auth.NewService(db)
	a.authRegistry = auth.NewRegistry()
	a.authRegistry.Register(auth.NewLocalProvider(db))
	authMethod := getDBStringSetting(ctx, db, "auth.method", "local")
	authServerURL := getDBStringSetting(ctx, db, "auth.server_url", "")
	if authServerURL != "" {
		switch authMethod {
		case "emby":
			if p, err := auth.NewEmbyProvider(authServerURL, false, "admin", "operator"); err == nil {
				a.authRegistry.Register(p)
			} else {
				logger.Warn("failed to create emby auth provider", "error", err)
			}
		case "jellyfin":
			if p, err := auth.NewJellyfinProvider(authServerURL, false, "admin", "operator"); err == nil {
				a.authRegistry.Register(p)
			} else {
				logger.Warn("failed to create jellyfin auth provider", "error", err)
			}
		}
	}
}

// wireProviders wires the metadata provider registry (MusicBrainz, Fanart.tv,
// and the remaining nine adapters), the web-search registry, the orchestrator,
// and the scraper service that backs the orchestrator's executor.
func (a *Application) wireProviders(ctx context.Context) error {
	db := a.db
	logger := a.logger

	a.rateLimiters = provider.NewRateLimiterMap()
	a.providerSettings = provider.NewSettingsService(db, a.encryptor)
	a.providerRegistry = provider.NewRegistry()

	// Build the AIMD controller and load any stored per-provider ceiling
	// overrides from the settings database.
	aimdCtrl := provider.NewAIMDController(a.rateLimiters, provider.SystemClock())
	for _, name := range provider.AllProviderNames() {
		ceiling, err := a.providerSettings.GetRateLimitCeiling(ctx, name)
		if err != nil {
			logger.Warn("failed to load AIMD rate-limit ceiling from database",
				slog.String("provider", string(name)), "error", err)
			continue
		}
		if ceiling > 0 {
			aimdCtrl.SetCeiling(name, rate.Limit(ceiling))
			logger.Info("loaded AIMD rate-limit ceiling",
				slog.String("provider", string(name)),
				slog.Float64("ceiling_req_per_sec", ceiling))
		}
	}

	mb := musicbrainz.New(a.rateLimiters, logger)
	if baseURL, err := a.providerSettings.GetBaseURL(ctx, provider.NameMusicBrainz); err != nil {
		logger.Warn("failed to load MusicBrainz mirror URL from database", "error", err)
	} else if baseURL != "" {
		mb.SetBaseURL(baseURL)
		logger.Info("loaded MusicBrainz mirror URL", slog.String("base_url", baseURL))
	}
	if limit, err := a.providerSettings.GetRateLimit(ctx, provider.NameMusicBrainz); err != nil {
		logger.Warn("failed to load MusicBrainz rate limit from database", "error", err)
	} else if limit > 0 {
		a.rateLimiters.SetLimit(provider.NameMusicBrainz, rate.Limit(limit))
		logger.Info("loaded MusicBrainz custom rate limit", slog.Float64("req_per_sec", limit))
	}
	a.providerRegistry.Register(mb)
	a.providerRegistry.Register(fanarttv.New(a.rateLimiters, a.providerSettings, logger))
	a.providerRegistry.Register(audiodb.New(a.rateLimiters, a.providerSettings, logger))
	a.providerRegistry.Register(discogs.New(a.rateLimiters, a.providerSettings, logger))
	a.providerRegistry.Register(lastfm.New(a.rateLimiters, a.providerSettings, logger))
	a.providerRegistry.Register(wikidata.New(a.rateLimiters, logger))
	a.providerRegistry.Register(deezer.New(a.rateLimiters, logger))
	a.providerRegistry.Register(wikipedia.New(a.rateLimiters, a.providerSettings, logger))
	a.providerRegistry.Register(genius.New(a.rateLimiters, a.providerSettings, logger))
	a.providerRegistry.Register(spotify.New(a.rateLimiters, a.providerSettings, logger))

	a.webSearchRegistry = provider.NewWebSearchRegistry()
	a.newAIBlocklist()
	a.webSearchRegistry.Register(duckduckgo.New(a.rateLimiters, logger))

	// --- Scraper ---
	a.scraperService = scraper.NewService(db, logger)
	if err := a.scraperService.SeedDefaults(ctx); err != nil {
		return fmt.Errorf("seeding default scraper config: %w", err)
	}
	scraperExecutor := scraper.NewExecutor(a.scraperService, a.providerRegistry, a.providerSettings, logger, aimdCtrl)
	a.orchestrator = provider.NewOrchestrator(a.providerRegistry, a.providerSettings, logger, aimdCtrl, scraperExecutor)

	return nil
}

// wireRuleEngine wires the rule engine, fixers, pipeline, and bulk executor.
// wireProviders must run before this sub-phase so that a.orchestrator and
// a.platformService are available for fixer construction.
func (a *Application) wireRuleEngine(ctx context.Context, logger *slog.Logger) error {
	db := a.db

	// --- Rule engine ---
	a.ruleService = rule.NewService(db).WithLogger(logger)
	if err := a.ruleService.SeedDefaults(ctx); err != nil {
		return fmt.Errorf("seeding default rules: %w", err)
	}
	a.ruleEngine = rule.NewEngine(a.ruleService, db, a.platformService, a.libraryService, logger)
	a.ruleEngine.SetFSCache(rule.NewFSCache(0, 0, logger))
	// Lets duplicate detection persist the hashes it computes, so each image
	// is read and decoded once for the life of the file rather than on every
	// rule evaluation.
	a.ruleEngine.SetImageHashRecorder(a.artistService)
	a.ruleEngine.SetMetadataProvider(a.orchestrator)
	// Lets the provider_id_missing checker require a provider ID only for
	// providers that are actually configured (issue #2457).
	a.ruleEngine.SetProviderAvailability(a.providerSettings)

	// Wire image bridge so logo_padding rule can check/fix API-only artists.
	a.imageBridge = imagebridge.New(a.connectionService, a.artistService, logger)
	a.ruleEngine.SetImageFetcher(a.imageBridge)

	// --- Scanner ---
	cfg := a.cfg
	a.scannerService = scanner.NewService(a.artistService, a.ruleEngine, a.ruleService, logger, cfg.Music.LibraryPath, cfg.Scanner.Exclusions)
	a.scannerService.SetDefaultLibraryID(a.defaultLibID)
	a.scannerService.SetLibraryLister(a.libraryService)
	a.scannerService.SetMtimeFastPath(cfg.Scanner.MtimeFastPath)

	// --- NFO ---
	a.nfoSnapshotService = nfo.NewSnapshotService(db)
	a.nfoSettingsService = nfo.NewNFOSettingsService(db, logger)

	// --- Rule fixers and pipeline ---
	a.fsCheck = rule.NewSharedFSCheck(a.libraryService, logger)
	a.expectedWrites = watcher.NewExpectedWrites()

	// Guard the ordering invariant: wireEventBus must run first so the
	// Notifier adapter captures a non-nil bus. Without the bus, every
	// connection.push_failed event silently no-ops in the notifier guard,
	// which we hit live during M52 PR6 UAT.
	if a.eventBus == nil {
		panic("wireRuleEngine: a.eventBus is nil; wireEventBus must run first (see main.go phase ordering)")
	}
	a.publisher = publish.New(publish.Deps{
		ArtistService:      a.artistService,
		ArtistLister:       a.artistService,
		ArtistGetter:       a.artistService,
		ArtistImages:       a.artistService,
		ConnectionService:  a.connectionService,
		LibraryService:     a.libraryService,
		NFOSnapshotService: a.nfoSnapshotService,
		NFOSettingsService: a.nfoSettingsService,
		PlatformService:    a.platformService,
		ExpectedWrites:     a.expectedWrites,
		ImageCacheDir:      a.imageCacheDir,
		Logger:             logger,
		// Bridge per-connection push errors from detached goroutines onto
		// the event bus so the SSE hub can surface them as toasts.
		Notifier: publish.NewBusNotifier(a.eventBus),
	})
	// #3175: record the fanart bytes pushed to Emby so a later cleanup can tell
	// Stillwater-written images from operator-added ones.
	a.publisher.SetFanartPushLedger(pushledger.New(db))
	// LockSync pulls platform-side <lockdata> changes back into Stillwater
	// (issue #1726 Part C). Wired here because all three dependencies
	// (DB, connection service, artist service) are now ready.
	a.lockSyncService = connection.NewLockSync(db, a.connectionService, a.artistService, publish.LockSyncClientFactory(), logger)

	// Wire the rename-time platform syncer so Service.RenameDirectory
	// re-issues the artist path on Emby/Jellyfin/Lidarr after a successful
	// directory rename (#1222, #1231). The publisher already owns
	// per-platform clients and connection-service access, so it is the
	// natural home for this orchestration.
	a.artistService.SetPlatformRenameSyncer(a.publisher)

	// Wire the post-merge platform refresher so Service.MergeAndReconcile
	// re-indexes the survivor and evicts stale loser items on Emby/Jellyfin
	// (library scan) and Lidarr (survivor artist refresh) after a merge
	// (#2303). Load-bearing: without this the refresher stays nil and every
	// merge falls back to the manual-refresh warning instead of fanning out.
	a.artistService.SetPlatformMergeRefresher(a.publisher)

	logoPaddingFixer := rule.NewLogoPaddingFixer(a.platformService, a.fsCheck, logger)
	logoPaddingFixer.SetImageFetcher(a.imageBridge, a.ruleEngine.ConsumeAPIImage)

	// Resolve the MusicBrainz release-group fetcher from the provider registry.
	// The MB adapter implements provider.ReleaseGroupFetcher; the discography
	// checker and fixer both need it. When MB is unregistered the rule degrades
	// gracefully (checker flags only empty discographies; fixer reports a
	// non-fatal "not available" result).
	releaseGroupFetcher := resolveReleaseGroupFetcher(a.providerRegistry)
	a.ruleEngine.SetReleaseGroupFetcher(releaseGroupFetcher)

	// #2540: the cross-artist backdrop collision fixer backs the polluting slot
	// out via the pipeline's #2564 remediation. The pipeline is built AFTER this
	// slice, so the fixer is wired with a late SetRemediator setter below.
	collisionFixer := rule.NewCrossArtistBackdropCollisionFixer(logger)

	// #2565: the rule-engine image fixer is one of the two internal/rule write
	// chokepoints that needs the #2540 collision seam. Hold the reference here
	// so it can be late-wired below -- it must be constructed as part of this
	// fixer slice (the pipeline is built from it), but the collision.Notifier
	// does not exist until after the pipeline, so constructor injection is
	// impossible. Same shape as collisionFixer.SetRemediator below.
	imageFixer := rule.NewImageFixer(a.orchestrator, a.platformService, a.fsCheck, logger)

	// #2858: gate the nfo_has_mbid fixer's MusicBrainz-ID write on album
	// evidence. Both collaborators may be nil (no MusicBrainz provider
	// registered), which leaves the gate inert -- fail-open is the decided
	// policy, since a MusicBrainz provider is not a precondition for running the
	// rule engine and a gate that disabled the rule it guards would be a
	// regression. See internal/rule/album_gate.go.
	metadataFixer := rule.NewMetadataFixer(a.orchestrator, logger)
	metadataFixer.SetAlbumGate(artist.NewFilesystemAlbumSource(), releaseGroupFetcher)

	// #3138: held so its platform phase can be late-wired once the Router (the
	// owner of the caches a platform delete must invalidate) exists.
	a.imageDupFixer = rule.NewImageDuplicateFixer(a.db, a.platformService, a.fsCheck, a.artistService, logger)
	extraneousFixer := rule.NewExtraneousImagesFixer(a.platformService, a.fsCheck, logger)
	a.extraneousFixer = extraneousFixer

	fixers := []rule.Fixer{
		rule.NewNFOFixer(a.nfoSnapshotService, a.nfoSettingsService, a.fsCheck, a.expectedWrites, a.publisher, a.platformService),
		metadataFixer,
		rule.NewNameLanguageFixer(a.orchestrator, logger),
		imageFixer,
		extraneousFixer,
		logoPaddingFixer,
		rule.NewDirectoryRenameFixer(a.fsCheck, a.artistService, logger),
		rule.NewBackdropSequencingFixer(a.platformService, a.fsCheck, a.artistService, logger),
		a.imageDupFixer,
		rule.NewDiscographyFixer(releaseGroupFetcher, a.fsCheck, a.nfoSnapshotService, logger),
		rule.NewProviderIDBackfillFixer(a.orchestrator, a.artistService, logger),
		collisionFixer,
	}
	a.pipeline = rule.NewPipeline(a.ruleEngine, a.artistService, a.ruleService, fixers, a.publisher, logger)
	// Late-wire the collision fixer's remediator now that the pipeline exists.
	collisionFixer.SetRemediator(a.pipeline)

	// #3175 S2c: one shared recorder for every deliberate local fanart
	// deletion, built before the HTTP router, which reuses it.
	a.fanartRemovals = img.NewFanartRemovalRecorder(logger)
	a.fanartRemovals.SetLedger(pushledger.New(db))
	a.pipeline.SetFanartRemovalRecorder(a.fanartRemovals)
	a.imageDupFixer.SetFanartRemovalRecorder(a.fanartRemovals)
	extraneousFixer.SetFanartRemovalRecorder(a.fanartRemovals)
	// A push repair that writes fanart back clears its removal record.
	a.publisher.SetFanartRemovalRecorder(a.fanartRemovals)
	// The library scan clears every removal record whose bytes are local
	// again (size-first compare, artists without records cost nothing).
	a.scannerService.SetRemovalLedger(pushledger.New(db))

	// #2540 notify seam: one collision.Notifier shared by the write-time
	// (populate, via the Router) and outbound (publisher) chokepoints. It emits
	// the ephemeral SSE toast and upserts the durable, operator-fixable Action
	// Queue entry (rule.Service.RaiseBackdropCollision) on a detected collision.
	// The name closure resolves the colliding artist's display name with a
	// name-only hydration (no side tables) on the rare mismatch path.
	a.collisionNotifier = collision.NewNotifier(
		a.eventBus,
		a.ruleService.RaiseBackdropCollision,
		func(ctx context.Context, id string) string {
			ca, err := a.artistService.GetByID(ctx, id, artist.HydrateOpts{})
			if err != nil || ca == nil {
				return ""
			}
			return ca.Name
		},
		// #2970: the rule's Enabled toggle gates the ephemeral toast only (see
		// eventDrivenRules / IsRuleEnabled in internal/rule/service.go). A
		// lookup failure fails open (emits the toast) rather than risking a
		// hidden collision. Extracted to rule.RuleEnabledNotifyFunc
		// (rather than an inline closure here) so the predicate is covered by
		// the patch-coverage gate: this file is in codecov.yml's ignore list
		// and a closure built inline here would be permanently invisible to
		// coverage measurement (see collision_notify.go and
		// collision_notify_test.go in internal/rule).
		rule.RuleEnabledNotifyFunc(a.ruleService, rule.RuleCrossArtistBackdropCollision, logger),
		logger,
	)
	a.publisher.SetCollisionNotifier(a.collisionNotifier, a.artistService)
	// #3200: the rule service surfaces a backdrop the push cannot read as an
	// informational finding. The setter takes the interface, so a signature drift
	// in rule.Service fails this line at build time. Unwired means the finding is
	// never raised and the operator only gets log lines, so say so once, loudly.
	if a.ruleService == nil {
		logger.Error("unreadable-fanart findings are disabled: no rule service to report to")
	} else {
		a.publisher.SetFanartHealthReporter(a.ruleService)
	}
	// #2565: extend the same seam to the rule-engine write chokepoint. The
	// notifier exists only now, so this is a late wire (see imageFixer above).
	imageFixer.SetCollisionGuard(a.collisionNotifier, a.artistService)
	a.pipeline.SetHistoryService(a.historyService)
	// Push a live activity row on every successful auto-fix (single Fix and
	// Run-rules) so the next/ dashboard rail updates without a manual reload
	// (#1804). Mirrors BulkExecutor.SetEventBus -- the established event-bus
	// injection in internal/rule.
	a.pipeline.SetEventBus(a.eventBus)
	// Wire the provider Orchestrator so the pipeline can build a per-artist
	// EvaluationContext that coalesces upstream fetches across the rule
	// fixer chain (M54 #1133). Without this setter the pipeline still
	// runs -- fixers fall back to direct orchestrator calls -- but every
	// rule that needs the same provider data triggers its own fetch.
	a.pipeline.SetOrchestrator(a.orchestrator)
	// Issue #1730: size the per-pass artist worker pool. Default 2 overlaps
	// two artists' fetch latency; 1 forces the original strictly-sequential
	// walk. The shared per-provider rate limiter bounds total throughput
	// regardless of this value.
	a.pipeline.SetArtistWorkers(cfg.RuleEngine.ArtistWorkers)
	// Issue #2928: bound concurrent image decodes process-wide. This is a
	// package-level bound in internal/image rather than a per-service one
	// because the decoders that had NO bound before are request-reachable
	// (logo trim, image upload/save, placeholder generation) and do not run
	// under the pipeline's worker pool at all.
	img.SetMaxConcurrentDecodes(cfg.Image.DecodeConcurrency)

	a.bulkService = rule.NewBulkService(db)
	a.bulkExecutor = rule.NewBulkExecutor(a.bulkService, a.artistService, a.orchestrator, a.pipeline, a.nfoSnapshotService, a.platformService, a.expectedWrites, a.publisher, logger)
	// #2565: the bulk auto-fix path is the other internal/rule chokepoint. It is
	// built after the notifier, but its constructor already takes nine arguments,
	// so it takes the same setter shape as SetEventBus.
	a.bulkExecutor.SetCollisionGuard(a.collisionNotifier, a.artistService)
	// #2825/#2845: record a metadata_changes row whenever the bulk fetch-images
	// job self-heals a missing MusicBrainz ID, mirroring the pipeline's own
	// SetHistoryService wiring above.
	a.bulkExecutor.SetHistoryService(a.historyService)
	// #2858: the bulk fetch-images job's MBID self-heal is the other internal/rule
	// automated write path, and it holds a bare *provider.Orchestrator with no
	// capability path, so the release-group fetcher is injected directly here.
	// Same fail-open contract as the metadata fixer's gate above.
	a.bulkExecutor.SetAlbumGate(artist.NewFilesystemAlbumSource(), releaseGroupFetcher)

	// Overlay UI-persisted operational settings (#1746, #1753) now that the
	// scanner and rule pipeline are wired. Env-wins; see applyPersistedOpsSettings.
	// Runs before startListeners so the backup-interval write-back reaches the
	// scheduler at boot.
	applyPersistedOpsSettings(ctx, a, logger)

	return nil
}

// resolveReleaseGroupFetcher returns the MusicBrainz adapter from the provider
// registry when it implements provider.ReleaseGroupFetcher, or nil when the
// adapter is unregistered or does not support release-group fetching. The
// discography_populated checker and DiscographyFixer both accept a nil value
// and degrade gracefully, so a nil return is not a fatal wiring error.
func resolveReleaseGroupFetcher(registry *provider.Registry) provider.ReleaseGroupFetcher {
	if registry == nil {
		return nil
	}
	p := registry.Get(provider.NameMusicBrainz)
	if p == nil {
		return nil
	}
	// Type-assert via the interface so the MB concrete type is not imported
	// here purely for this check.
	fetcher, ok := p.(provider.ReleaseGroupFetcher)
	if !ok {
		return nil
	}
	return fetcher
}

// resolveMBIDCheckClient returns the MusicBrainz adapter from the provider
// registry when it implements mbidcheck.MusicBrainzClient, or nil when the
// adapter is unregistered. Mirrors resolveReleaseGroupFetcher's shape: same
// registry lookup, same nil-degrades contract. Unlike the release-group
// fetcher, a nil return here means the #2810 sweep cannot start at all
// (mbidcheck.New panics on a nil client), so the caller must check it before
// constructing the sweep rather than passing it straight through.
func resolveMBIDCheckClient(registry *provider.Registry) mbidcheck.MusicBrainzClient {
	if registry == nil {
		return nil
	}
	p := registry.Get(provider.NameMusicBrainz)
	if p == nil {
		return nil
	}
	client, ok := p.(mbidcheck.MusicBrainzClient)
	if !ok {
		return nil
	}
	return client
}

// startListeners starts all background workers and the HTTP listener, then
// blocks until the server exits. It also performs the graceful shutdown
// sequence including webhook draining and scanner shutdown.
//
// logManager.Close, eventBus.Stop, and db.Close are deferred in run() so
// they fire even if this phase returns early.
// startFanartHashBackfill launches the per-slot fanart hash backfill (#2564).
//
// It heals artist_images rows whose phash was never written: fanart that was
// scanned rather than saved, and every slot appended before the append path
// started recording provenance. Without it, a per-slot phash reader cannot tell
// an uncorrupted slot from one it simply has no data for.
//
// The primary fanart name is resolved per-run from the ACTIVE platform profile
// rather than captured once at startup, so switching profiles (Emby's
// backdrop.jpg to Kodi's fanart.jpg) is picked up by the next pass instead of
// leaving the task discovering nothing forever.
//
// Extracted from startListeners to keep that method's cognitive complexity
// under the lint cap, matching startLockSyncScheduler below.
func (a *Application) startFanartHashBackfill(ctx context.Context, db *sql.DB) {
	if a.maintenanceService == nil || a.platformService == nil {
		return
	}
	backfillHours := getDBIntSetting(ctx, db, "fanart_hash_backfill.interval_hours", 6)
	if backfillHours <= 0 {
		backfillHours = 6
	}
	primaryFn := fanartPrimaryResolver(a.platformService.GetActive, a.logger)
	go a.maintenanceService.StartFanartHashBackfill(ctx, primaryFn, time.Duration(backfillHours)*time.Hour, 45*time.Second)
}

// startPlatformHashBackfill launches the #2513 pass hashing thumb/logo/banner of
// platform-only artists via the image bridge; interval_hours <= 0 disables it.
func (a *Application) startPlatformHashBackfill(ctx context.Context, db *sql.DB) {
	if a.imageBridge == nil || a.maintenanceService == nil {
		return
	}
	hours := getDBIntSetting(ctx, db, "platform_hash_backfill.interval_hours", 6)
	if hours <= 0 {
		a.logger.Info("platform hash backfill disabled", slog.String("setting", "platform_hash_backfill.interval_hours"))
		return
	}
	opts := maintenance.PlatformHashBackfillOpts{
		RequestsPerMinute: getDBIntSetting(ctx, db, "platform_hash_backfill.requests_per_minute", 120),
		MaxPerPass:        getDBIntSetting(ctx, db, "platform_hash_backfill.max_per_pass", 200),
	}
	if a.platformService != nil {
		// The save path's configured names; a read failure leaves the row unverified.
		opts.Names = profileImageNames(a.platformService.GetActive)
	}
	go a.maintenanceService.StartPlatformHashBackfill(ctx, a.imageBridge, opts, time.Duration(hours)*time.Hour, 60*time.Second)
}

// profileImageNames builds the backfill's Names hook. GetActive returns
// (nil, nil) when no profile is active; that is an error here, never a silent
// fall back to the default names, so the pass stays fail-closed (the row is
// unverifiable: nothing fetched, nothing written), as fanartPrimaryResolver does.
func profileImageNames(
	getActive func(context.Context) (*platform.Profile, error),
) func(context.Context, string) ([]string, error) {
	return func(c context.Context, imageType string) ([]string, error) {
		profile, err := getActive(c)
		if err != nil {
			return nil, err
		}
		if profile == nil {
			return nil, errors.New("no active platform profile")
		}
		return profile.ImageNaming.NamesForType(imageType), nil
	}
}

// fanartPrimaryResolver builds the maintenance.FanartPrimaryFn that resolves the
// active profile's primary fanart filename.
//
// It returns "" when the active profile cannot be READ -- a GetActive error, or
// a nil profile with no error. Per maintenance.FanartPrimaryFn's contract, an
// unknown profile must NOT be papered over with the default naming: falling back
// to "fanart.jpg" against an Emby library (whose files are backdrop.jpg) makes
// DiscoverFanart match nothing, so every starved slot is skipped and the pass
// logs a clean, error-free run having healed nothing. Returning "" instead makes
// BackfillFanartHashes fail loudly and retry on the next tick, when the profile
// read may well succeed.
//
// A profile that reads back FINE but simply configures no custom fanart name is
// a different case, and the default IS correct there: that is an ordinary Kodi
// profile, whose primary name genuinely is "fanart.jpg".
//
// getActive is injected rather than reached for through *platform.Service so the
// error and nil-profile branches are directly testable; both are branches whose
// regression is silent by construction.
func fanartPrimaryResolver(
	getActive func(context.Context) (*platform.Profile, error),
	logger *slog.Logger,
) maintenance.FanartPrimaryFn {
	return func(c context.Context) string {
		profile, err := getActive(c)
		if err != nil {
			logger.Warn("fanart hash backfill: reading active platform profile, skipping pass",
				slog.Any("error", err))
			return ""
		}
		if profile == nil {
			logger.Warn("fanart hash backfill: no active platform profile, skipping pass")
			return ""
		}
		if name := profile.ImageNaming.PrimaryName("fanart"); name != "" {
			return name
		}
		return img.PrimaryFileName(img.DefaultFileNames, "fanart")
	}
}

// startLockSyncScheduler launches the LockSync platform-pull scheduler if
// lockSyncService is wired and lock_sync.interval_minutes is not 0
// (explicit disable). Negative values fall back to the 30-minute default,
// which matches the cadence at which most Stillwater users notice and react
// to platform-side changes without hammering Emby/Jellyfin for libraries
// with thousands of artists. Extracted from startListeners to keep that
// method's cognitive complexity under the lint cap.
func (a *Application) startLockSyncScheduler(ctx context.Context, db *sql.DB, logger *slog.Logger) {
	if a.lockSyncService == nil {
		return
	}
	lockSyncMinutes := getDBIntSetting(ctx, db, "lock_sync.interval_minutes", 30)
	if lockSyncMinutes < 0 {
		lockSyncMinutes = 30
	}
	if lockSyncMinutes == 0 {
		logger.Info("lock-sync scheduler disabled", slog.String("setting", "lock_sync.interval_minutes"))
		return
	}
	go a.lockSyncService.StartScheduler(ctx, time.Duration(lockSyncMinutes)*time.Minute, 60*time.Second)
}

// startMBIDRevalidateSweep launches the #2810 background sweep that confirms
// a stored MusicBrainz id still resolves to the artist it is attached to.
// Extracted from startListeners to keep that method's cognitive complexity
// under the lint cap, matching startFanartHashBackfill and
// startLockSyncScheduler above.
//
// Defaults to DISABLED, opt-in like the config-gated schedulers above it.
// rule.Service seeds mbid_resolves (the rule this sweep's findings land
// under) with Enabled: false -- see internal/rule/service.go and the
// precondition asserted in internal/rule/mbid_resolves_test.go -- so a
// default-ON sweep would raise Action Queue findings attributed to a rule
// the operator sees as off in Settings. It would also start roughly two
// outbound MusicBrainz requests per artist, every pass, on every existing
// install the moment it upgrades, with no UI toggle. Default-off keeps the
// producer honest about the surface and leaves opting in to the operator.
func (a *Application) startMBIDRevalidateSweep(ctx context.Context, db *sql.DB, logger *slog.Logger) {
	enabled := getDBBoolSetting(ctx, db, "mbid_revalidate.enabled", false)
	if !enabled {
		logger.Info("mbid re-validation sweep disabled",
			slog.String("setting", "mbid_revalidate.enabled"))
		return
	}

	mbClient := resolveMBIDCheckClient(a.providerRegistry)
	if mbClient == nil {
		// resolveMBIDCheckClient collapses three distinct causes into one nil:
		// no registry, no musicbrainz provider registered, or a registered
		// provider whose adapter does not implement mbidcheck.MusicBrainzClient.
		// The message below has to cover all three, not just the first, so an
		// operator debugging a wrong-shape adapter is not told to go register
		// something that is already registered.
		logger.Warn("mbid re-validation sweep not started: musicbrainz provider not registered, " +
			"or the registered provider does not support MBID re-validation")
		return
	}

	ledger := a.artistService.MBIDValidations()
	if ledger == nil {
		// Defense in depth: the production artist.Service always attaches a
		// ledger (artist.NewService wires it unconditionally in wireAuth), so
		// this branch is unreached in a real boot. It exists because
		// mbidcheck.NewSweep panics on a nil Ledger, and a boot panic is the
		// wrong way to report a wiring gap that a log line can say just as
		// clearly.
		logger.Warn("mbid re-validation sweep not started: no MBID validation ledger attached")
		return
	}

	interval, maxPerPass := resolveMBIDRevalidateSchedule(
		getDBIntSetting(ctx, db, "mbid_revalidate.interval_hours", 0),
		getDBIntSetting(ctx, db, "mbid_revalidate.max_per_pass", 0))
	// Threshold settings are passed straight through: WithNameThreshold and
	// WithCatalogueThreshold already ignore any value outside 0-100 and fall
	// back to their package default, so getDBIntSetting's -1 sentinel for "no
	// row saved" resolves itself without a second layer of defaulting here.
	nameThreshold := getDBIntSetting(ctx, db, "mbid_revalidate.name_similarity_threshold", -1)
	catalogueThreshold := getDBIntSetting(ctx, db, "mbid_revalidate.catalogue_match_percent", -1)

	resolver := mbidcheck.New(mbClient, artist.NewFilesystemAlbumSource(),
		mbidcheck.WithNameThreshold(nameThreshold),
		mbidcheck.WithCatalogueThreshold(catalogueThreshold),
		mbidcheck.WithLogger(logger))
	mbidSweep := mbidcheck.NewSweep(a.artistService, a.artistService, ledger, resolver,
		mbidcheck.Config{
			Interval:   interval,
			MaxPerPass: maxPerPass,
		}, logger)
	// Wired before Start launches: Start's goroutine reads the flagger on the
	// first failed verdict, and SetFlagger's own ordering note is explicit
	// that late wiring after Start has already begun is a race the mutex
	// does not resolve on its own.
	mbidSweep.SetFlagger(a.ruleService)
	// #2970: the same rule's Enabled toggle gates the sweep's ONE-per-pass
	// summary toast (event.MBIDRevalidationSummary), never the durable ledger
	// row or the per-artist Action Queue entry SetFlagger above already wires
	// unconditionally. Reuses rule.RuleEnabledNotifyFunc -- the same
	// extracted, independently-coverage-tested predicate the collision toast
	// uses above -- rather than a second inline closure in this
	// codecov-ignored file.
	mbidSweep.SetNotifier(a.eventBus, rule.RuleEnabledNotifyFunc(a.ruleService, rule.RuleMBIDResolves, logger))
	go mbidSweep.Start(ctx)
}

func (a *Application) startListeners() error {
	if a.router == nil {
		return errors.New("startListeners: buildServices must run first")
	}
	cfg := a.cfg
	logger := a.logger
	db := a.db

	// Graceful shutdown signal handling.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Health subscriber.
	go a.healthSub.Start(ctx)
	defer a.healthSub.Stop()

	// Bootstrap stale health scores in the background after a short delay.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("health bootstrap panicked", "panic", r)
			}
		}()
		select {
		case <-time.After(5 * time.Second):
			a.healthSub.Bootstrap(ctx)
		case <-ctx.Done():
		}
	}()

	// Backup scheduler.
	if cfg.Backup.Enabled {
		go a.backupService.StartScheduler(ctx, time.Duration(cfg.Backup.IntervalHours)*time.Hour)
	}

	// Maintenance scheduler (interval from DB settings, defaults to daily).
	{
		maintEnabled := getDBBoolSetting(ctx, db, "db_maintenance.enabled", true)
		maintHours := getDBIntSetting(ctx, db, "db_maintenance.interval_hours", 24)
		if maintHours <= 0 {
			maintHours = 24
		}
		if maintEnabled {
			go a.maintenanceService.StartScheduler(ctx, time.Duration(maintHours)*time.Hour)
		}
	}

	// Proactive exists_flag consistency scanner.
	{
		existsFlagHours := getDBIntSetting(ctx, db, "exists_flag_scan.interval_hours", 1)
		if existsFlagHours <= 0 {
			existsFlagHours = 1
		}
		// The scheduled pass also restores flags (#3456); it shares the repair
		// claim with the detector and refreshes the banner cache afterwards.
		a.startExistsFlagScanner(ctx, time.Duration(existsFlagHours)*time.Hour)
	}

	// Duplicate-image sidebar/report count refresh (#2608 cadence). #3118: this
	// call was missing entirely -- dupimages.Cache.TriggerRefresh is
	// best-effort (a failed refresh deliberately writes nothing, per #2608, so
	// as not to latch a never-successfully-scanned cache as authoritative-
	// clean), so without a standing periodic caller a refresh that fails once
	// (platform unreachable, disk unavailable) left the sidebar pill and the
	// platform-backdrop-duplicates report stale forever, with nothing left to
	// retry it. dupimages.Shared() is the same cache instance NewRouter already
	// installed this process's scan sources into (see router.go), so this
	// adds cadence only -- it does not touch source wiring.
	go a.maintenanceService.StartDuplicateImageCountRefresh(ctx, dupimages.Shared(), 0, 0)

	// Registry-repair detector (#2678): cached dry run behind the banner
	// endpoint, same 12h/2m cadence. Skips ticks while a repair is running.
	a.startRegistryRepairCheck(ctx)

	// One-shot repair of locked fields a past rule run overwrote (#3038).
	a.startLockDamageRepair(ctx, db, logger)

	// AI-image blocklist used to filter web image search results (#2310):
	// load the cached copy, then fetch and refresh daily.
	a.startAIBlocklist(ctx)

	// Fanart per-slot hash backfill (issue #2564).
	a.startFanartHashBackfill(ctx, db)
	a.startPlatformHashBackfill(ctx, db) // #2513, independent of the fanart pass

	// LockSync platform-pull scheduler (issue #1726 Part C).
	a.startLockSyncScheduler(ctx, db, logger)

	// Foreign-file scanner.
	{
		foreignHours := getDBIntSetting(ctx, db, "foreign_file_scan.interval_hours", 6)
		if foreignHours <= 0 {
			foreignHours = 6
		}
		go a.maintenanceService.StartForeignFileScanner(ctx, a.artistService, time.Duration(foreignHours)*time.Hour, 30*time.Second)
	}

	// Proactive artwork reconciliation to mirror platforms (issue #1869).
	{
		reconcileHours := getDBIntSetting(ctx, db, "artwork_reconcile.interval_hours", 6)
		if reconcileHours <= 0 {
			reconcileHours = 6
		}
		go a.publisher.StartArtworkReconciler(ctx, time.Duration(reconcileHours)*time.Hour, 60*time.Second)
	}

	// Platform near-duplicate sweep (#3138 S3a); idle unless the rule option is on.
	// Drained before the database closes: a pass reads artists and rules.
	sweepDone := make(chan struct{})
	go func() { defer close(sweepDone); a.platformDupSweep.Start(ctx) }()

	// Background relink reconciliation: retries an unverified post-move peer
	// link on an interval measured in minutes, so a peer whose library scan
	// takes longer than the rename's poll budget still self-heals without an
	// operator having to trigger a manual library scan (issue #2426).
	{
		interval, enabled := resolveRelinkReconcileInterval(
			getDBIntSetting(ctx, db, relinkReconcileIntervalSetting, defaultRelinkReconcileMinutes))
		if !enabled {
			logger.Info("relink reconciler disabled",
				slog.String("setting", relinkReconcileIntervalSetting))
		} else {
			go a.publisher.StartRelinkReconciler(ctx, interval, 90*time.Second)
		}
	}

	// MusicBrainz ID re-validation sweep (issue #2810).
	a.startMBIDRevalidateSweep(ctx, db, logger)

	// Session cleanup.
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := a.authService.CleanExpiredSessions(ctx); err != nil {
					logger.Error("session cleanup failed", "error", err)
				}
			}
		}
	}()

	// Rule scheduler.
	if a.ruleScheduler != nil {
		go a.ruleScheduler.Start(ctx, time.Duration(a.ruleScheduleMinutes)*time.Minute)
	}

	// Updater background scheduler.
	go a.updaterService.StartScheduler(ctx)

	// Filesystem watcher for libraries with fs_watch enabled.
	{
		scanFn := func(ctx context.Context) error {
			_, err := a.scannerService.Run(ctx)
			return err
		}
		watcherService := watcher.NewService(scanFn, a.libraryService, a.eventBus, logger, a.probeCache, a.expectedWrites)
		go watcherService.Start(ctx)
	}

	startAttrs := []any{
		slog.Int("port", cfg.Server.Port),
		slog.String("base_path", cfg.Server.BasePath),
		slog.Bool("tls", cfg.Server.TLS.Enabled()),
	}
	if cfg.Server.TLS.Enabled() && cfg.Server.TLS.Port != 0 && cfg.Server.TLS.Port != cfg.Server.Port {
		startAttrs = append(startAttrs, slog.Int("tls_port", cfg.Server.TLS.Port))
	}
	logger.Info("server starting", startAttrs...)

	// RunListeners blocks until ctx is canceled or a listener fails. The
	// encryptor is threaded through for the lego ACME path, which encrypts the
	// cached account + certificate at rest (the autocert and BYO paths ignore it).
	srvErr := server.RunListeners(ctx, cfg, a.router.Handler(ctx), logger, a.encryptor)

	logger.Info("shutting down")

	// Cancel the shared ctx so background goroutines stop before the scanner
	// shuts down. On the SIGTERM path stop() has already fired; on the
	// listener-failure path RunListeners returns without ctx being canceled.
	stop()

	// Drain in-flight INBOUND webhook handlers first. Each handler can spawn
	// outbound work (HandleEvent -> webhookDispatcher.Send), so we want them
	// finished before we start draining the dispatcher; otherwise the
	// dispatcher's deadline could expire while new outbound jobs are still
	// being enqueued by surviving handlers. The 5-minute bound matches the
	// per-handler context window and ensures shutdown cannot hang on a worker
	// stuck in non-context-aware code.
	inboundDrainCtx, inboundDrainCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer inboundDrainCancel()
	if err := a.router.DrainWebhooks(inboundDrainCtx); err != nil {
		logger.Warn("webhook drain did not complete cleanly", "error", err)
	}

	// Drain in-flight OUTBOUND webhook deliveries. A 10s deadline matches
	// requestTimeout and prevents a misbehaving external webhook target from
	// blocking shutdown indefinitely.
	outboundDrainCtx, outboundDrainCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer outboundDrainCancel()
	if err := a.webhookDispatcher.Drain(outboundDrainCtx); err != nil {
		logger.Warn("webhook drain timed out", slog.String("error", err.Error()))
	}

	// Drain the background duplicate-image refresh (#2977). It is started
	// fire-and-forget from the sidebar/report request paths, so nothing else in
	// this sequence accounts for it, and it reads the library from disk and the
	// database. Without this it can still be running -- and still querying --
	// after the database is closed. Done here, after the listeners have drained
	// (so no new request can start one) and before the scanner shuts down,
	// which is the same slot the webhook drains occupy. The 30s bound is
	// deliberately short: stop() has already canceled the shared context and
	// Drain cancels the cache's own, so a well-behaved scan aborts almost
	// immediately; the deadline only stops a scan wedged in non-context-aware
	// I/O from holding up shutdown indefinitely.
	dupDrainCtx, dupDrainCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer dupDrainCancel()
	if err := dupimages.Shared().Drain(dupDrainCtx); err != nil {
		logger.Warn("duplicate-image refresh drain did not complete cleanly", slog.String("error", err.Error()))
	}

	// Drain the one-shot locked-field damage repair goroutine (#3088). Same
	// slot as the drains above, and the same short deadline reasoning: stop()
	// has already canceled ctx and the repair pass checks ctx.Err() between
	// candidates, so a well-behaved pass aborts almost immediately. The bound
	// only stops a pass wedged in non-context-aware I/O from holding up
	// shutdown. See drainLockDamageRepair for why this drain still matters
	// even though #3088 also closed the commit/history-insert split at its
	// source (internal/artist/lock_restore.go).
	lockDamageDrainCtx, lockDamageDrainCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer lockDamageDrainCancel()
	if err := a.drainLockDamageRepair(lockDamageDrainCtx); err != nil {
		logger.Warn("locked-field damage repair drain did not complete cleanly", slog.String("error", err.Error()))
	}

	// Drain the AI blocklist refresh loop (#2310). Same slot and reasoning as
	// the drains above; the helper owns its bound and logs a timeout.
	a.drainAIBlocklistOnShutdown()

	// Drain the platform near-duplicate sweep (#3138 S3a). stop() has already
	// canceled its ctx, and a pass checks ctx between artists and fetches.
	waitForSweep(sweepDone, logger)

	// Drain the registry-repair detector (#2678) and the exists_flag scanner
	// (#3456): both read the DB (the scanner also writes), so they must finish (or be abandoned at the bound) before run closes it.
	a.drainRegistryRepairCheckOnShutdown()

	// Stop the scanner -- the listener layer has drained, so no new scan
	// requests can race with the scanner's WaitGroup.
	a.scannerService.Shutdown()

	return srvErr
}

// newAIBlocklist builds the runtime-fetched AI-image blocklist behind web
// image search result filtering (#2310) and installs it as aiblock's
// default. It only constructs: nothing is read or fetched until
// startAIBlocklist runs from startListeners, so building services stays free
// of network and disk side effects.
//
// The cache file lives at <data dir>/cache/ai_blocklist.txt, next to the
// image cache, so a restart filters with the last good list before the first
// fetch completes.
func (a *Application) newAIBlocklist() {
	st := aiblock.NewStore(aiblock.Options{
		CacheDir: filepath.Join(filepath.Dir(a.cfg.Database.Path), "cache"),
		URL:      a.cfg.Image.AIBlocklistURL,
		Logger:   a.logger,
		// Reported through Status so the UI can say "off", not "not loaded
		// yet"; startAIBlocklist never starts a disabled store.
		Disabled: a.cfg.Image.AIBlocklistURL == "",
	})
	a.aiBlocklist = st
	aiblock.SetDefault(st)
}

// startAIBlocklist starts the store's load-then-refresh loop. When
// SW_AI_BLOCKLIST_URL is explicitly empty the loop is never started: no
// download and no cached copy adopted, so the matcher stays empty and Status
// reports not loaded. The test harness servers rely on that to stay offline.
// (The empty check must happen here: aiblock.NewStore maps an empty URL to
// its upstream default.)
func (a *Application) startAIBlocklist(ctx context.Context) {
	if a.aiBlocklist == nil {
		a.logger.Error("AI blocklist: startAIBlocklist called before newAIBlocklist; the filter will remove nothing")
		return
	}
	if a.cfg.Image.AIBlocklistURL == "" {
		a.logger.Info("AI blocklist download disabled (SW_AI_BLOCKLIST_URL is empty); no list will be loaded")
		return
	}
	a.aiBlocklistDone = a.aiBlocklist.Start(ctx)
}

// startRegistryRepairCheck launches the detector loop and records its done
// channel so shutdown can wait for a scan in flight (it queries the DB, which
// run closes right after startListeners returns).
func (a *Application) startRegistryRepairCheck(ctx context.Context) {
	done := make(chan struct{})
	a.registryRepairCheckDone = done
	go func() {
		defer close(done)
		every := registryRepairCheckEvery(a.logger, os.Getenv(registryRepairCheckEveryEnv))
		a.maintenanceService.StartRegistryRepairCheck(ctx, a.registryRepairCache, a.router.TryClaimRegistryRepairCheck, every, every)
	}()
}

// registryRepairCheckEveryEnv is a TEST SEAM, not an operator setting (it is
// deliberately absent from the Config struct and the env reference). It is a Go
// duration that replaces BOTH the detector's 2-minute startup delay and its
// 12-hour interval, so the browser harness can boot its own server and see a
// fixture seeded after boot within seconds.
//
// What is guarded: a release build refuses to start with it set (see
// refuseRegistryRepairSeam, called from run(), mirroring SW_FORCE_PROVIDER_ERROR);
// any value outside [1s, 24h] or unparsable is logged and ignored in favor of
// the production cadence. What is NOT guarded: a non-release build (make build,
// IDE, harness) honors any value in range, so 1s means a full-library dry-run
// scan every second there. Unset passes 0 for both args, the production cadence.
const registryRepairCheckEveryEnv = "SW_REGISTRY_REPAIR_CHECK_EVERY"

const (
	registryRepairCheckEveryMin = time.Second
	registryRepairCheckEveryMax = 24 * time.Hour
)

// refuseRegistryRepairSeam returns an error when the seam is set on a release
// build, matching the SW_FORCE_PROVIDER_ERROR refusal in run().
func refuseRegistryRepairSeam(value string, release bool) error {
	if value != "" && release {
		return fmt.Errorf(
			"%s is set but this is a release build -- "+
				"this env var is reserved for smoke testing only; unset it before starting",
			registryRepairCheckEveryEnv,
		)
	}
	return nil
}

// registryRepairCheckEvery parses the seam. Empty returns 0, which
// StartRegistryRepairCheck reads as "use the defaults". A value that does not
// parse, or lies outside [1s, 24h], is logged and ignored: below the floor it
// would loop full-library scans back to back, above the cap it would silently
// disable the detector.
func registryRepairCheckEvery(logger *slog.Logger, raw string) time.Duration {
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < registryRepairCheckEveryMin || d > registryRepairCheckEveryMax {
		logger.Error("ignoring out-of-range registry repair check cadence; using defaults",
			"env", registryRepairCheckEveryEnv, "value", raw,
			"min", registryRepairCheckEveryMin, "max", registryRepairCheckEveryMax)
		return 0
	}
	return d
}

// startExistsFlagScanner attaches the scheduled-restore hooks (#3456) and
// launches the scanner loop, recording its done channel for shutdown. The pass
// restores flags under the claim it shares with the detector and the operator
// repair, then refreshes the banner cache.
func (a *Application) startExistsFlagScanner(ctx context.Context, interval time.Duration) {
	a.maintenanceService.SetScheduledRestore(a.router.TryClaimRegistryRepairCheck, a.registryRepairCache)
	done := make(chan struct{})
	a.existsFlagScannerDone = done
	go func() {
		defer close(done)
		a.maintenanceService.StartExistsFlagScanner(ctx, interval, 10*time.Second)
	}()
}

// drainRegistryRepairCheck waits for the detector loop and the exists_flag
// scanner loop to exit after the shared ctx is canceled, or for ctx to expire.
// A loop never started has nothing to wait on.
func (a *Application) drainRegistryRepairCheck(ctx context.Context) error {
	for _, done := range []chan struct{}{a.registryRepairCheckDone, a.existsFlagScannerDone} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// drainRegistryRepairCheckOnShutdown runs drainRegistryRepairCheck with a 30s
// bound and warns on timeout.
func (a *Application) drainRegistryRepairCheckOnShutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.drainRegistryRepairCheck(ctx); err != nil {
		a.logger.Warn("registry repair check drain did not complete cleanly", slog.String("error", err.Error()))
	}
}

// drainAIBlocklistOnShutdown runs drainAIBlocklist with a 10s bound and logs
// a timeout. stop() has already canceled the shared ctx and the fetch is
// ctx-bound, so the bound only covers a cache write wedged in
// non-context-aware I/O. (Kept out of startListeners to hold its cognitive
// complexity under the lint ceiling.)
func (a *Application) drainAIBlocklistOnShutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.drainAIBlocklist(ctx); err != nil {
		a.logger.Warn("AI blocklist refresh drain did not complete cleanly", slog.String("error", err.Error()))
	}
}

// waitForSweep bounds the shutdown wait for the platform near-duplicate sweep.
func waitForSweep(done <-chan struct{}, logger *slog.Logger) {
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		logger.Warn("platform duplicate sweep did not stop within 10s of shutdown")
	}
}

// drainAIBlocklist waits for the refresh loop to exit after the shared ctx is
// canceled, or for ctx to expire. The fetch is ctx-bound, so a healthy loop
// exits at once; the drain keeps a cache-file write from outliving shutdown,
// the same reason the other background workers are drained. A loop that was
// never started (disabled, or startup never got that far) has nothing to wait on.
func (a *Application) drainAIBlocklist(ctx context.Context) error {
	if a.aiBlocklistDone == nil {
		return nil
	}
	select {
	case <-a.aiBlocklistDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// applyPersistedBasePath reads the server.base_path override from the settings
// table and applies it to cfg when the env var was not the source of truth
// (cfg.Server.BasePathFromEnv == false). The HTTP mux is wired once at
// startup and cannot rebind on the fly; a corrupt persisted value is
// warn-and-ignored so operators are not locked out.
func applyPersistedBasePath(ctx context.Context, db *sql.DB, cfg *config.Config, logger *slog.Logger) {
	if cfg.Server.BasePathFromEnv {
		return
	}
	override := getDBStringSetting(ctx, db, "server.base_path", "")
	// "" and "/" both mean "no path prefix" and must behave identically. They
	// did not: "" returned early leaving a configured base_path alone, while
	// "/" fell through, normalised back to "" below, and was APPLIED -- wiping
	// a base path set in config.toml. The API canonicalises an empty PUT to
	// "/" (validateBasePath), so an operator clearing the field in the UI
	// already stored the value that takes the second branch; #3008 made import
	// reach it too by storing the canonical form. Treat them the same here,
	// which is what the rest of this function already assumes.
	if override == "" || override == "/" {
		return
	}
	// Reject an ALL-SLASH value BEFORE trimming. TrimRight reduces "//" and
	// "///" to "", which then slips past the validation guard below (it only
	// checks a non-empty normalized value) and reaches the apply step as a
	// cleared base path -- silently wiping a configured one. The guard's own
	// comment promises to reject a leading "//" (CodeQL "bad redirect check"),
	// and before this it did so for "//foo" but not for "//" itself.
	if strings.TrimLeft(override, "/") == "" {
		logger.Warn("ignoring invalid persisted base_path override",
			"override", override,
			"reason", "value is only slashes; use \"/\" for no path prefix",
		)
		return
	}
	normalized := strings.TrimRight(override, "/")
	if normalized == "/" {
		normalized = ""
	}
	// Validate before applying. The HTTP mux composes routes as
	// basePath+"/api/v1/..." so a malformed override (missing
	// leading "/") would poison every route pattern and the
	// process would fail to start with an opaque mux error.
	// Warn-and-ignore so a corrupt persisted value cannot lock
	// operators out -- they can repair it via SW_BASE_PATH env or
	// by editing the settings table directly.
	//
	// The persisted value reaches mux pattern composition without a
	// second pass through the API handler's charset filter, so this
	// loader must reject the same things directly: a missing leading
	// "/", a leading "//" or "/\\" (CodeQL "bad redirect check" --
	// schema-relative URLs and Windows-style separators that could
	// be reflected back in router/redirect contexts), and any
	// character outside the API-validated set. The empty string is
	// the canonical "no override" sentinel and is allowed through.
	if normalized != "" && !isValidPersistedBasePath(normalized) {
		logger.Warn("ignoring invalid persisted base_path override",
			"override", override,
			"reason", "must start with single \"/\" and contain only letters, digits, hyphens, underscores, and slashes",
		)
		return
	}
	if normalized != cfg.Server.BasePath {
		logger.Info("applying persisted base_path override",
			"previous", cfg.Server.BasePath, "override", normalized)
		cfg.Server.BasePath = normalized
	}
}

// envSet reports whether an SW_* override is present and non-empty, matching
// the loader's non-empty os.Getenv semantics (config.loadFromEnv applies a
// binding only when the variable is non-empty).
func envSet(key string) bool {
	return strings.TrimSpace(os.Getenv(key)) != ""
}

// dbSettingPresent reports whether a settings-table row exists for key,
// regardless of its (possibly empty) value. Used to distinguish "the operator
// explicitly saved an empty value" (e.g. cleared all scanner exclusions) from
// "never saved", which a value-with-fallback read cannot tell apart.
func dbSettingPresent(ctx context.Context, db *sql.DB, logger *slog.Logger, key string) bool {
	var v string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == nil {
		return true
	}
	if !errors.Is(err, sql.ErrNoRows) {
		logger.Warn("reading persisted ops setting presence failed; leaving default in force",
			"key", key, "error", err)
	}
	return false
}

// applyPersistedOpsSettings overlays the operational settings saved from the UI
// (#1746, #1753) onto the live services at startup so a UI change survives a
// restart. Precedence mirrors applyPersistedBasePath: env wins. When the
// corresponding SW_* env var is set, the persisted value is skipped entirely so
// an operator who pinned the knob via the environment is never overridden by a
// stale settings-table row (AC4). When neither env nor a persisted value is
// present, the config/default value already wired stands unchanged, so a user
// who set nothing sees no behavior change.
//
// The scanner and rule-engine values apply live (next scan / next pass). The
// backup interval is written back into cfg so the backup scheduler -- started
// later in startListeners and only bound once -- launches with the persisted
// cadence; the UI carries a restart-required affordance for the running process.
func applyPersistedOpsSettings(ctx context.Context, a *Application, logger *slog.Logger) {
	db := a.db
	cfg := a.cfg

	// scanner.exclusions -- presence-checked so an explicit "cleared" (empty)
	// value persists rather than falling back to the config default list.
	if !envSet("SW_SCANNER_EXCLUSIONS") && dbSettingPresent(ctx, db, logger, "scanner.exclusions") {
		raw := getDBStringSetting(ctx, db, "scanner.exclusions", "")
		parts := strings.Split(raw, ",")
		exclusions := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				exclusions = append(exclusions, t)
			}
		}
		a.scannerService.SetExclusions(exclusions)
		logger.Info("applied persisted scanner.exclusions override", "count", len(exclusions))
	}

	// scanner.mtime_fast_path -- stored as "true"/"false"; non-empty when set.
	if !envSet("SW_SCANNER_MTIME_FAST_PATH") && dbSettingPresent(ctx, db, logger, "scanner.mtime_fast_path") {
		enabled := getDBBoolSetting(ctx, db, "scanner.mtime_fast_path", cfg.Scanner.MtimeFastPath)
		a.scannerService.SetMtimeFastPath(enabled)
		logger.Info("applied persisted scanner.mtime_fast_path override", "enabled", enabled)
	}

	// rule_engine.artist_workers -- validated 1..64 by the API. Presence-gated
	// like the scanner keys so a present-but-malformed row (or a DB read error)
	// is warn-logged rather than silently reverting to the default: the boot
	// overlay is the only place a corrupt persisted value would otherwise
	// disappear without a trace.
	if !envSet("SW_RULE_ENGINE_ARTIST_WORKERS") {
		applyPersistedPositiveInt(ctx, db, logger, "rule_engine.artist_workers",
			func(n int) {
				if n > 64 {
					logger.Warn("ignoring persisted rule_engine.artist_workers: value out of range (max 64)",
						"stored_value", n)
					return
				}
				a.pipeline.SetArtistWorkers(n)
				logger.Info("applied persisted rule_engine.artist_workers override", "workers", n)
			})
	}

	// image.decode_concurrency -- same presence-gated, warn-on-corrupt shape as
	// the worker count above. The upper bound is 64 for the same reason: past
	// that the memory peak (400 MB per concurrent decode) dwarfs any plausible
	// container limit, so a larger stored value is far likelier to be a typo
	// than an intent.
	if !envSet("SW_IMAGE_DECODE_CONCURRENCY") {
		applyPersistedPositiveInt(ctx, db, logger, "image.decode_concurrency",
			func(n int) {
				if n > 64 {
					logger.Warn("ignoring persisted image.decode_concurrency: value out of range (max 64)",
						"stored_value", n)
					return
				}
				img.SetMaxConcurrentDecodes(n)
				logger.Info("applied persisted image.decode_concurrency override", "decodes", n)
			})
	}

	// backup.interval_hours -- write back into cfg before the scheduler starts.
	// Same presence-gated, warn-on-corrupt handling as the worker count above.
	// Values above MaxIntervalHours would overflow time.Duration(hours)*time.Hour
	// and panic the process, so they are ignored and the default is kept.
	if !envSet("SW_BACKUP_INTERVAL") {
		applyPersistedPositiveInt(ctx, db, logger, "backup.interval_hours",
			func(n int) {
				if n > settingsvalidate.MaxIntervalHours {
					logger.Warn("ignoring persisted backup.interval_hours: value out of range",
						"stored_value", n, "max", settingsvalidate.MaxIntervalHours)
					return
				}
				cfg.Backup.IntervalHours = n
				logger.Info("applied persisted backup.interval_hours override", "hours", n)
			})
	}
}

// applyPersistedPositiveInt applies a persisted integer ops-setting override at
// boot, distinguishing the three states the silent getDBIntSetting collapses so
// a corrupt value is never dropped without a log (mirrors applyPersistedBasePath
// and the scanner keys' presence gate):
//   - no row                       -> no-op, the wired config/default stands.
//   - row present and a valid >0   -> apply via the supplied callback.
//   - row present but unparsable, out of range, or a DB read error -> warn.
func applyPersistedPositiveInt(ctx context.Context, db *sql.DB, logger *slog.Logger, key string, apply func(n int)) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return // absent: leave the config/default value in force.
	}
	if err != nil {
		logger.Warn("reading persisted ops setting failed; leaving default in force", "key", key, "error", err)
		return
	}
	n, perr := strconv.Atoi(strings.TrimSpace(raw))
	if perr != nil {
		logger.Warn("ignoring persisted ops setting: value is not a valid integer",
			"key", key, "stored_value", raw)
		return
	}
	if n <= 0 {
		logger.Warn("ignoring persisted ops setting: value out of range (must be positive)",
			"key", key, "stored_value", n)
		return
	}
	apply(n)
}

// keyFilePermsTooOpen reports whether an encryption key file's permission
// bits grant any access to group or others (anything beyond 0o600-style
// owner-only access). Extracted for testability.
func keyFilePermsTooOpen(perm os.FileMode) bool {
	return perm&0o077 != 0
}

// warnIfKeyFileTooOpen emits a startup warning when an operator-supplied
// encryption key file is readable by group or others. Warn-only (never
// refuse): a pre-existing deployment must keep starting, but the operator
// should tighten the mode. The key contents are never logged. Best-effort:
// a stat failure is ignored because the caller has already read the file.
func warnIfKeyFileTooOpen(path string, logger *slog.Logger) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	if perm := info.Mode().Perm(); keyFilePermsTooOpen(perm) {
		logger.Warn(fmt.Sprintf("encryption key file is group/other-accessible (mode %04o); restrict it with: chmod 600", perm),
			slog.String("path", path))
	}
}

// resolveEncryptionKey determines the encryption key to use.
//
// Priority, highest first:
//  1. SW_ENCRYPTION_KEY -- the raw key VALUE (cfg.Encryption.Key).
//  2. SW_ENCRYPTION_KEY_FILE -- a path whose CONTENTS are the key value
//     (cfg.Encryption.KeyFile). When set the file must exist and be non-empty;
//     a missing/empty/unreadable file is fatal so an operator who explicitly
//     pointed at a secret file is never silently fed a different key.
//  3. encryption.key file alongside the database (the historical default).
//  4. Generate a new key -- BUT only when the database is genuinely fresh.
//     Generating a fresh key against a DB that already holds encrypted secrets
//     would orphan every one of them ("cipher: message authentication failed"),
//     so this path aborts loudly when secrets are present.
func resolveEncryptionKey(cfg *config.Config, logger *slog.Logger) (string, error) {
	if cfg.Encryption.Key != "" {
		return cfg.Encryption.Key, nil
	}

	// SW_ENCRYPTION_KEY_FILE: read the key VALUE from the operator-supplied path.
	// Any failure here is fatal -- the operator explicitly asked us to load the
	// key from this file, so falling through to a different source (sibling file
	// or a freshly generated key) would silently substitute the wrong key and
	// orphan every encrypted secret.
	if cfg.Encryption.KeyFile != "" {
		data, err := os.ReadFile(cfg.Encryption.KeyFile)
		if err != nil {
			return "", fmt.Errorf("reading SW_ENCRYPTION_KEY_FILE %s: %w", cfg.Encryption.KeyFile, err)
		}
		key := strings.TrimSpace(string(data))
		if key == "" {
			return "", fmt.Errorf("SW_ENCRYPTION_KEY_FILE %s is empty", cfg.Encryption.KeyFile)
		}
		warnIfKeyFileTooOpen(cfg.Encryption.KeyFile, logger)
		logger.Debug("loaded encryption key from SW_ENCRYPTION_KEY_FILE", slog.String("path", cfg.Encryption.KeyFile))
		return key, nil
	}

	dataDir := filepath.Dir(cfg.Database.Path)
	keyFile := filepath.Join(dataDir, "encryption.key")

	// Try loading from file. A read error other than "file not found" must be
	// fatal: silently falling through to key generation would orphan every
	// previously-encrypted secret if the existing file is unreadable due to
	// permissions, a filesystem fault, or transient IO failure.
	data, err := os.ReadFile(keyFile) //nolint:gosec // G304: path derived from trusted config
	switch {
	case err == nil:
		key := strings.TrimSpace(string(data))
		if key != "" {
			warnIfKeyFileTooOpen(keyFile, logger)
			logger.Debug("loaded encryption key from file", slog.String("path", keyFile))
			return key, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("reading encryption key file %s: %w", keyFile, err)
	}

	// No key was supplied or found. Generating one is only safe on a genuinely
	// fresh database; doing it against a DB that already holds encrypted secrets
	// would orphan all of them. Refuse loudly in that case so the operator
	// restores the real key (SW_ENCRYPTION_KEY, SW_ENCRYPTION_KEY_FILE, or the
	// sibling encryption.key) rather than silently losing every secret.
	hasSecrets, err := databaseHasEncryptedSecrets(cfg.Database.Path)
	if err != nil {
		return "", fmt.Errorf("checking %s for existing encrypted secrets before generating a key: %w", cfg.Database.Path, err)
	}
	if hasSecrets {
		return "", fmt.Errorf(
			"refusing to generate a new encryption key: DB %s exists with encrypted secrets but no key found "+
				"(no SW_ENCRYPTION_KEY, no SW_ENCRYPTION_KEY_FILE, no sibling encryption.key) -- "+
				"generating now would orphan all existing secrets", cfg.Database.Path)
	}

	// Generate a new key
	_, key, err := encryption.NewEncryptor("")
	if err != nil {
		return "", fmt.Errorf("generating encryption key: %w", err)
	}

	// Persist to file atomically. Failure here is fatal: if the key is not
	// written, the next startup generates a different key and makes every
	// previously encrypted secret unrecoverable (provider API keys, connection
	// API keys). filesystem.WriteFileAtomic uses the tmp/bak/rename pattern so
	// a crash or disk-full mid-write cannot leave a truncated key on disk.
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return "", fmt.Errorf("creating data directory for encryption key: %w", err)
	}

	if err := filesystem.WriteFileAtomic(keyFile, []byte(key+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("saving encryption key to file %s: %w", keyFile, err)
	}
	logger.Warn("generated new encryption key -- back up this file",
		slog.String("path", keyFile))

	return key, nil
}

// databaseHasEncryptedSecrets reports whether the SQLite database at dbPath
// already holds at-rest encrypted secrets (connection API keys or provider API
// keys). It is the guard that stops resolveEncryptionKey from generating a
// fresh key against a populated database, which would orphan every secret.
//
// It opens the database read-only so the check never mutates the file or
// creates WAL sidecars. An absent or empty file means a genuinely fresh
// install (no secrets), so it returns false. A missing secrets table likewise
// means there is nothing to orphan. Any other open/query error is returned so
// the caller can fail loudly rather than guess.
func databaseHasEncryptedSecrets(dbPath string) (bool, error) {
	info, err := os.Stat(dbPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil // fresh install, nothing to orphan
	case err != nil:
		return false, fmt.Errorf("stat database %s: %w", dbPath, err)
	case info.Size() == 0:
		return false, nil // freshly created, no schema or rows yet
	}

	// Read-only DSN. The file: prefix is LOAD-BEARING: modernc's driver
	// honors mode=ro only in URI form -- without the prefix the parameter is
	// silently ignored and the handle opens READ-WRITE (verified against the
	// driver; see the dry run's opener in lock_damage_repair.go for the
	// enforcement test). With it, probing the DB cannot alter it.
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return false, fmt.Errorf("opening database read-only: %w", err)
	}
	defer func() { _ = db.Close() }()

	// Bound every probe with a Go-side deadline so a locked or corrupted DB
	// cannot hang startup indefinitely; the read-only DSN's busy_timeout only
	// covers SQLite-level lock waits, not a wedged handle.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return false, fmt.Errorf("pinging database read-only: %w", err)
	}

	// Each probe carries the table it reads so we can check existence explicitly
	// via sqlite_master rather than string-matching a "no such table" error
	// (brittle, driver-dependent). An absent table means the schema predates it,
	// so there is nothing to orphan; an empty table (sql.ErrNoRows) likewise has
	// no secret. Only an unexpected error is fatal.
	probes := []struct {
		desc  string
		table string
		query string
	}{
		{"connection API keys", "connections", `SELECT 1 FROM connections WHERE TRIM(encrypted_api_key) != '' LIMIT 1`},
		{"provider API keys", "settings", `SELECT 1 FROM settings WHERE key LIKE 'provider.%.api_key' AND TRIM(value) != '' LIMIT 1`},
	}
	for _, p := range probes {
		var name string
		err := db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type='table' AND name=? LIMIT 1`,
			p.table).Scan(&name)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue // table absent, nothing to orphan
		case err != nil:
			return false, fmt.Errorf("checking %s table existence: %w", p.table, err)
		}

		var found int
		err = db.QueryRowContext(ctx, p.query).Scan(&found)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, sql.ErrNoRows):
			continue
		default:
			return false, fmt.Errorf("probing %s: %w", p.desc, err)
		}
	}
	return false, nil
}

// resolveSessionSecret determines the CSRF signing secret to use.
// Priority: SW_SESSION_SECRET env var > session.secret file alongside DB > generate new.
//
// An explicitly supplied secret (env or file) must be at least 32 bytes; a
// too-short value returns an error so the operator sees a clear startup message
// rather than a silently weak HMAC key. Generated secrets are always 32 random
// bytes (64 hex chars) and satisfy the minimum length requirement.
func resolveSessionSecret(cfg *config.Config, logger *slog.Logger) (string, error) {
	if cfg.Auth.SessionSecret != "" {
		if len(cfg.Auth.SessionSecret) < 32 {
			return "", fmt.Errorf(
				"SW_SESSION_SECRET is too short: need at least 32 bytes, got %d; "+
					"set a longer value or remove it to let Stillwater auto-generate one",
				len(cfg.Auth.SessionSecret))
		}
		return cfg.Auth.SessionSecret, nil
	}

	dataDir := filepath.Dir(cfg.Database.Path)
	secretFile := filepath.Join(dataDir, "session.secret")

	// Try loading from file. A read error other than "file not found" must be
	// fatal: silently falling through to generation would create a new secret and
	// invalidate all in-flight CSRF cookies without any operator signal.
	data, err := os.ReadFile(secretFile) //nolint:gosec // G304: path derived from trusted config
	switch {
	case err == nil:
		secret := strings.TrimSpace(string(data))
		if secret != "" {
			if len(secret) < 32 {
				return "", fmt.Errorf(
					"session.secret file contains a too-short secret: need at least 32 bytes, got %d; "+
						"remove %s and restart to auto-generate a new one",
					len(secret), secretFile)
			}
			logger.Debug("loaded session secret from file", slog.String("path", secretFile))
			return secret, nil
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("reading session secret file %s: %w", secretFile, err)
	}

	// Generate 32 random bytes encoded as 64 lowercase hex characters.
	b := make([]byte, 32)
	if _, randErr := rand.Read(b); randErr != nil {
		return "", fmt.Errorf("generating session secret: %w", randErr)
	}
	secret := hex.EncodeToString(b)

	// Persist atomically. If this write fails the next startup generates a
	// different key, invalidating all existing CSRF cookies — so the error is
	// fatal, not a warning.
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return "", fmt.Errorf("creating data directory for session secret: %w", err)
	}
	if err := filesystem.WriteFileAtomic(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("saving session secret to file %s: %w", secretFile, err)
	}
	logger.Warn("generated new CSRF session secret -- back up this file",
		slog.String("path", secretFile))
	return secret, nil
}

// printVersion writes the ldflags-injected version string to w. Extracted
// from the "version" subcommand case so it has a seam a test can drive
// without invoking main() or the process's real os.Stdout.
func printVersion(w io.Writer) {
	fmt.Fprintln(w, version.String()) //nolint:errcheck // stdout write; nothing actionable if it fails
}

// resetCredentials wipes all stored credentials from the database.
// This is an offline operation intended for recovery when the encryption key
// is lost or credentials need to be re-entered.
func resetCredentials() error {
	configPath := os.Getenv("SW_CONFIG_PATH")
	if configPath == "" {
		configPath = "/config/config.toml"
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// Issue #2272: migrate FK-off on a short-lived handle, then operate on a
	// FK-on runtime pool (mirrors openStorage).
	db, err := openMigratedRuntimeDB(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer db.Close() //nolint:errcheck // Close error not actionable on cleanup

	ctx := context.Background()

	// Clear provider API keys from settings
	if _, err := db.ExecContext(ctx, "DELETE FROM settings WHERE key LIKE 'provider.%.api_key'"); err != nil {
		return fmt.Errorf("clearing provider API keys: %w", err)
	}

	// Clear connection API keys
	if _, err := db.ExecContext(ctx, "UPDATE connections SET encrypted_api_key = ''"); err != nil {
		return fmt.Errorf("clearing connection API keys: %w", err)
	}

	// Clear user accounts (forces re-setup)
	if _, err := db.ExecContext(ctx, "DELETE FROM users"); err != nil {
		return fmt.Errorf("clearing user accounts: %w", err)
	}

	// Clear all sessions
	if _, err := db.ExecContext(ctx, "DELETE FROM sessions"); err != nil {
		return fmt.Errorf("clearing sessions: %w", err)
	}

	fmt.Println("Credentials reset successfully.")
	fmt.Println("All API keys, connection credentials, and user accounts have been cleared.")
	fmt.Println("The application will prompt for initial setup on next start.")
	return nil
}

// resetPassword updates the password for a user in the database.
// It opens the database, runs migrations, prompts for a password if needed,
// then delegates to resetPasswordDB.
func resetPassword(username, password string) error {
	configPath := os.Getenv("SW_CONFIG_PATH")
	if configPath == "" {
		configPath = "/config/config.toml"
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// Issue #2272: migrate FK-off on a short-lived handle, then operate on a
	// FK-on runtime pool (mirrors openStorage).
	db, err := openMigratedRuntimeDB(cfg.Database.Path)
	if err != nil {
		return err
	}
	defer db.Close() //nolint:errcheck // Close error not actionable on cleanup

	if password == "" {
		password, err = promptPassword()
		if err != nil {
			return fmt.Errorf("reading password: %w", err)
		}
	}

	return resetPasswordDB(context.Background(), db, username, password)
}

// resetPasswordDB performs the password reset against an already-open database.
// Accessible from tests in the same package.
func resetPasswordDB(ctx context.Context, db *sql.DB, username, password string) error {
	if username == "" {
		if err := db.QueryRowContext(ctx,
			"SELECT username FROM users WHERE role = 'admin' LIMIT 1").Scan(&username); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("no admin users found in database")
			}
			return fmt.Errorf("querying admin user: %w", err)
		}
	} else {
		var exists int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM users WHERE username = ?", username).Scan(&exists); err != nil {
			return fmt.Errorf("querying user: %w", err)
		}
		if exists == 0 {
			return fmt.Errorf("user not found: %s", username)
		}
	}

	hash, err := bcrypt.GenerateFromPassword(auth.PrehashPassword(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hashing password: %w", err)
	}

	result, err := db.ExecContext(ctx,
		"UPDATE users SET password_hash = ? WHERE username = ?", string(hash), username)
	if err != nil {
		return fmt.Errorf("updating password: %w", err)
	}

	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("user not found: %s", username)
	}

	fmt.Printf("Password for user '%s' has been reset successfully.\n", username)
	return nil
}

// promptPassword reads a password from stdin with TTY echo suppression.
// For TTY (interactive): prompts twice and confirms passwords match.
// For non-TTY (pipes/scripts): reads single line without confirmation.
func promptPassword() (string, error) {
	fd := int(os.Stdin.Fd())

	fmt.Fprint(os.Stderr, "Enter new password: ")
	password, err := readPasswordNoEcho()
	if err != nil {
		return "", err
	}
	fmt.Fprintln(os.Stderr)

	// Only prompt for confirmation on TTY (interactive mode)
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "Confirm password: ")
		confirm, err := readPasswordNoEcho()
		if err != nil {
			return "", err
		}
		fmt.Fprintln(os.Stderr)

		if password != confirm {
			return "", fmt.Errorf("passwords do not match")
		}
	}

	if password == "" {
		return "", fmt.Errorf("password cannot be empty")
	}

	return password, nil
}

// readPasswordNoEcho reads a password from stdin with echo suppression on TTY.
// If stdin is not a TTY, falls back to plain line reading (for scripts/pipes).
func readPasswordNoEcho() (string, error) {
	fd := int(os.Stdin.Fd())

	// Try to suppress echo on TTY
	if term.IsTerminal(fd) {
		password, err := term.ReadPassword(fd)
		if err != nil {
			return "", fmt.Errorf("reading password: %w", err)
		}
		return string(password), nil
	}

	// Fall back to plain reading for non-TTY (pipes, scripts)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("reading password from stdin: %w", err)
	}
	return strings.TrimSpace(line), nil
}

// backfillDefaultLibrary ensures at least one library exists. Returns the
// default library ID for the scanner. Assignment of "orphaned" artists
// (artists without a membership row) is no longer performed here: the
// legacy artists.library_id column was dropped in migration 004 and
// artist_libraries is the authoritative membership record. Newly
// scanned artists pick up a membership via Service.Create's
// AddDerivingSource path.
func backfillDefaultLibrary(ctx context.Context, libService *library.Service, musicPath string, db *sql.DB, logger *slog.Logger) string {
	_ = db // legacy parameter retained for call-site stability
	libs, err := libService.List(ctx)
	if err != nil {
		logger.Error("listing libraries for backfill", "error", err)
		return ""
	}

	var defaultID string
	if len(libs) > 0 {
		// Prefer a library named "Default", then one matching the legacy
		// musicPath, and fall back to the first listed library.
		var pathMatchID string
		cleanedMusic := filepath.Clean(musicPath)
		for i := range libs {
			lib := &libs[i]
			if lib.Name == "Default" {
				defaultID = lib.ID
				break
			}
			if musicPath != "" && pathMatchID == "" && filepath.Clean(lib.Path) == cleanedMusic {
				pathMatchID = lib.ID
			}
		}
		if defaultID == "" {
			if pathMatchID != "" {
				defaultID = pathMatchID
			} else {
				defaultID = libs[0].ID
			}
		}
	} else {
		// No libraries exist yet: create a Default library from SW_MUSIC_PATH
		lib := &library.Library{
			Name: "Default",
			Path: musicPath,
			Type: library.TypeRegular,
		}
		if err := libService.Create(ctx, lib); err != nil {
			logger.Error("creating default library", "error", err)
			return ""
		}
		logger.Info("created default library",
			slog.String("id", lib.ID),
			slog.String("path", musicPath))
		defaultID = lib.ID
	}

	return defaultID
}

// loadDBLoggingConfig reads logging settings from the DB and reconfigures the
// log manager if any are present. Called once after migrations.
func loadDBLoggingConfig(ctx context.Context, db *sql.DB, mgr *logging.Manager, logger *slog.Logger) {
	level := getDBStringSetting(ctx, db, "logging.level", "")
	format := getDBStringSetting(ctx, db, "logging.format", "")
	filePath := getDBStringSetting(ctx, db, "logging.file_path", "")
	fileMaxSize := getDBIntSetting(ctx, db, "logging.file_max_size_mb", 0)
	fileMaxFiles := getDBIntSetting(ctx, db, "logging.file_max_files", 0)
	fileMaxAge := getDBIntSetting(ctx, db, "logging.file_max_age_days", 0)
	if level == "" && format == "" && filePath == "" && fileMaxSize <= 0 && fileMaxFiles <= 0 && fileMaxAge <= 0 {
		return // no DB overrides
	}

	cfg := mgr.Config()
	if level != "" && logging.ValidLevel(level) {
		cfg.Level = level
	}
	if format != "" && logging.ValidFormat(format) {
		cfg.Format = format
	}
	if filePath != "" {
		cfg.FilePath = filePath
	}
	if fileMaxSize > 0 {
		cfg.FileMaxSizeMB = fileMaxSize
	}
	if fileMaxFiles > 0 {
		cfg.FileMaxFiles = fileMaxFiles
	}
	if fileMaxAge > 0 {
		cfg.FileMaxAgeDays = fileMaxAge
	}

	// Probe the log file path before handing it to the log manager. Containers
	// have /config/logs pre-created by the entrypoint, but native installs
	// (dev, Homebrew, bare systemd) often do not. Attempt to create the parent
	// directory and open the file for append. If either fails, drop the file
	// handler entirely and log a single WARN so the user sees the path that
	// was rejected without spamming stderr with per-log failures.
	if cfg.FilePath != "" {
		if err := logFilePathWritable(cfg.FilePath); err != nil {
			logger.Warn("log file path unwritable; using stdout only",
				slog.String("path", cfg.FilePath),
				slog.Any("error", err))
			cfg.FilePath = ""
		}
	}

	mgr.Reconfigure(cfg)
	logger.Info("applied DB logging overrides", "config", cfg.String())
}

// logFilePathWritable returns nil if path can be created and appended to, or
// the underlying error so callers can surface the reason in a warning. It
// creates the parent directory if missing and opens the file in
// O_APPEND|O_CREATE mode so a successful probe does not truncate an
// existing log. The file handle is closed before returning.
func logFilePathWritable(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("creating parent directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // G304: operator-provided log path
	if err != nil {
		return fmt.Errorf("opening log file for append: %w", err)
	}
	_ = f.Close()
	return nil
}

// getDBStringSetting reads a string setting directly from the database.
func getDBStringSetting(ctx context.Context, db *sql.DB, key, fallback string) string {
	var v string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err != nil || v == "" {
		return fallback
	}
	return v
}

// getDBBoolSetting reads a boolean setting directly from the database.
func getDBBoolSetting(ctx context.Context, db *sql.DB, key string, fallback bool) bool {
	var v string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err != nil {
		return fallback
	}
	return v == "true" || v == "1"
}

// isValidPersistedBasePath mirrors the API handler's server.base_path
// validation (handlers_settings.go) so a value loaded from the settings
// table at boot is held to the same rules a fresh PUT would have to pass.
// The persisted value is composed directly into mux route patterns and may
// surface in router-side redirect contexts, so a leading "//" or "/\\"
// (CodeQL "bad redirect check") and unexpected characters must be refused
// rather than warn-and-applied. Caller is responsible for stripping the
// trailing slash and treating "" as "no override"; this function assumes
// the input has at least one character.
func isValidPersistedBasePath(s string) bool {
	if !strings.HasPrefix(s, "/") {
		return false
	}
	if len(s) >= 2 && (s[1] == '/' || s[1] == '\\') {
		return false
	}
	for _, c := range s {
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '/'
		if !ok {
			return false
		}
	}
	return true
}

// getDBIntSetting reads an integer setting directly from the database.
func getDBIntSetting(ctx context.Context, db *sql.DB, key string, fallback int) int {
	var v string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err != nil || v == "" {
		return fallback
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		return fallback
	}
	return n
}

const (
	// relinkReconcileIntervalSetting is the settings key controlling the #2426
	// background relink reconciler's cadence.
	relinkReconcileIntervalSetting = "relink_reconcile.interval_minutes"
	// defaultRelinkReconcileMinutes is its cadence when unset or invalid.
	defaultRelinkReconcileMinutes = 15
)

// resolveRelinkReconcileInterval maps the operator's configured minute count
// onto (interval, enabled), giving each value exactly ONE meaning:
//
//   - n > 0  -> run every n minutes, up to maxRelinkReconcileMinutes.
//   - n == 0 -> DISABLED. An explicit, deliberate off switch.
//   - n < 0  -> nonsense; fall back to the default rather than guess.
//   - n above the cap -> equally nonsense; same fallback. See the cap's own
//     comment: without it the multiplication below OVERFLOWS into a negative
//     or zero duration while this function still reports enabled == true.
//
// This mirrors lock_sync.interval_minutes (startLockSyncScheduler) so the two
// schedulers cannot disagree about what a stored 0 means.
//
// The distinction is the whole point of the function. An earlier version
// collapsed the last two cases into `<= 0 -> default`, which SILENTLY re-enabled
// a reconciler the operator had deliberately switched off -- leaving no way at
// all to stop an unattended job that rewrites platform links, and no log line
// saying the setting had been overridden.
//
// Split out of startListeners (which binds ports and so cannot be unit-tested)
// purely so this mapping is directly testable. See
// TestResolveRelinkReconcileInterval.
func resolveRelinkReconcileInterval(minutes int) (time.Duration, bool) {
	if minutes == 0 {
		return 0, false
	}
	// UPPER BOUND, not decoration. time.Duration is an int64 of NANOSECONDS, so
	// `time.Duration(minutes) * time.Minute` overflows above roughly 1.5e11
	// minutes and wraps to a negative or zero duration -- while this function
	// still returns enabled == true, breaking the invariant its own doc comment
	// promises. StartRelinkReconciler's `interval <= 0` guard then refuses to
	// start and logs a PROGRAMMING-error message for what is really a bad
	// configuration value, so the operator is told the wrong thing about the
	// wrong layer and the reconciler silently never runs.
	//
	// A year is far past any sane cadence for a 15-minute-default job, so
	// treating a larger value as nonsense costs nothing and keeps the fallback
	// identical to the negative case.
	const maxRelinkReconcileMinutes = 60 * 24 * 365
	if minutes < 0 || minutes > maxRelinkReconcileMinutes {
		minutes = defaultRelinkReconcileMinutes
	}
	return time.Duration(minutes) * time.Minute, true
}

// resolveMBIDRevalidateSchedule maps the operator's configured hours-per-pass
// and artists-per-pass onto the (interval, maxPerPass) pair startListeners
// passes into mbidcheck.Config, applying the same "reject nonsense, don't
// silently reinterpret it" policy as resolveRelinkReconcileInterval.
//
// Unlike relink_reconcile.interval_minutes, 0 here is NOT a deliberate
// disable -- that is mbid_revalidate.enabled's job, read separately in
// startListeners -- so an hours value of 0 (nothing ever saved) falls back to
// mbidcheck.DefaultInterval exactly like a negative or out-of-range one.
// mbidcheck.Config.interval() and .maxPerPass() already treat any
// non-positive field as "use the package default", so the only thing this
// function adds is the upper bound: without it,
// `time.Duration(hours) * time.Hour` can overflow int64 nanoseconds for a
// sufficiently large hours value, and the wrap is NOT reliably negative --
// integer overflow is modular, not sign-preserving, so it lands on whatever
// value the modulus produces. Measured: hours=5124096 wraps to a positive
// 25m26s, hours=10248192 to a positive 50m52s, hours=15372287 to a positive
// 16m18s. Config.interval() only rejects <= 0, so each of those would be
// ACCEPTED as the real interval: a nonsense operator-entered value turns into
// a sweep hammering MusicBrainz every 16-50 minutes instead of degrading
// safely. The cap is what prevents that -- it is load-bearing, not a
// belt-and-suspenders accident. maxPerPass has no equivalent DURATION
// overflow (it stays an int, never multiplied into a duration), so it is
// passed through unclamped here; Config.maxPerPass() already turns any
// non-positive value into DefaultMaxPerPass. A large positive maxPerPass
// (e.g. the int max, still reachable because #3004's validator sets a lower
// bound only -- validatePositiveInt has no ceiling) is instead bounded where
// the arithmetic actually happens:
// Sweep.selectSlice clamps against the remaining population rather than
// computing start+limit directly, so it is safe for every caller including
// this one regardless of what value flows through here.
//
// Split out of startListeners purely so this mapping is unit-testable, same
// rationale as resolveRelinkReconcileInterval.
func resolveMBIDRevalidateSchedule(hours, maxPerPass int) (time.Duration, int) {
	// MaxIntervalHours is one year. A value past that would be nonsensical for a
	// background sweep whose own default is one day, and keeps the fallback
	// identical to the negative and unset cases.
	if hours <= 0 || hours > settingsvalidate.MaxIntervalHours {
		return mbidcheck.DefaultInterval, maxPerPass
	}
	return time.Duration(hours) * time.Hour, maxPerPass
}

// buildTLSStatus condenses the runtime TLS configuration into the read-only
// shape the Settings General tab renders. Three branches:
//   - off:  no cert configured        -- plain HTTP on Server.Port.
//   - byo:  cert and key set          -- HTTPS on TLS.Port, or on Server.Port
//     in collapse mode.
//   - acme: SW_ACME_DOMAIN or SW_ACME_IP set -- HTTPS via ACME (autocert for a
//     DNS name, or the lego provider for EAB / IP-SAN). The identifier (domain
//     or IP) is surfaced via AcmeDomain so the operator can confirm the binding
//     without parsing logs; the card reuses the single "acme" mode for both
//     implementations (it stays Experimental either way). Config validation
//     guarantees ACME and BYO are mutually exclusive, so the order of branches
//     here is also their order of precedence.
//
// HTTPRedirectPort is forwarded as-is; the template renders the redirect
// listener row only when it is non-zero.
func buildTLSStatus(cfg *config.Config) templates.TLSStatusData {
	if cfg.ACME.Active() {
		port := cfg.Server.TLS.Port
		if port == 0 {
			port = cfg.Server.Port
		}
		// One of Domain or IP is set (mutually exclusive); surface whichever
		// identifies this binding.
		identifier := cfg.ACME.Domain
		if identifier == "" {
			identifier = cfg.ACME.IP
		}
		return templates.TLSStatusData{
			Mode:             "acme",
			AcmeDomain:       identifier,
			HTTPSPort:        port,
			HTTPRedirectPort: cfg.Server.HTTPRedirect.Port,
			HTTP3Port:        server.EffectiveHTTP3Port(cfg),
		}
	}
	if cfg.Server.TLS.Enabled() {
		port := cfg.Server.TLS.Port
		if port == 0 {
			port = cfg.Server.Port
		}
		return templates.TLSStatusData{
			Mode:             "byo",
			HTTPSPort:        port,
			HTTPRedirectPort: cfg.Server.HTTPRedirect.Port,
			HTTP3Port:        server.EffectiveHTTP3Port(cfg),
		}
	}
	return templates.TLSStatusData{
		Mode:             "off",
		HTTPPort:         cfg.Server.Port,
		HTTPRedirectPort: cfg.Server.HTTPRedirect.Port,
		// HTTP/3 requires TLS; off-mode never advertises a UDP listener.
	}
}
