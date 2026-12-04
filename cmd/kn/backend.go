package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/backend"
	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/datapath"
	"github.com/Stack-Cairn/K-brain/internal/imagelink"
	"github.com/Stack-Cairn/K-brain/internal/mcp"
	"github.com/Stack-Cairn/K-brain/internal/memory"
	"github.com/Stack-Cairn/K-brain/internal/memoryruntime"
	sysprompt "github.com/Stack-Cairn/K-brain/internal/prompts"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/routing"
	"github.com/Stack-Cairn/K-brain/internal/stackdump"
	"github.com/Stack-Cairn/K-brain/internal/storage"
	"github.com/Stack-Cairn/K-brain/internal/tools/bashrun"
)

func backendCLI(args []string) error {
	fs := flag.NewFlagSet("backend", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:47321", "HTTP listen address")
	parentStdio := fs.Bool("parent-stdio", false, "shut down when stdin reaches EOF or returns a read error")
	token := fs.String("token", os.Getenv("K_BRAIN_BACKEND_TOKEN"), "Bearer token; defaults to K_BRAIN_BACKEND_TOKEN")
	configPath := fs.String("config", "", "Configuration file; defaults to the user configuration")
	dataDir := fs.String("data-dir", "", "User data root (configuration, sessions, memory, and prompts)")
	prepareStorage := fs.Bool("prepare-storage", false, "Initialize and validate storage, then exit without starting tools or model clients")
	legacyDesktopDir := fs.String("legacy-desktop-dir", "", "Import legacy desktop data before opening storage (honors previous migration markers)")
	sessionDir := fs.String("session-dir", "", "Session storage directory; defaults to project storage")
	var filesystemRoots []string
	fs.Func("filesystem-root", "Directory exposed for remote file browsing (repeatable; defaults to working directory)", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return errors.New("filesystem root is required")
		}
		path, err := filepath.Abs(value)
		if err == nil {
			filesystemRoots = append(filesystemRoots, path)
		}
		return err
	})
	imageTokenMaxCount := fs.Int("image-token-max-count", 1, "images one job request may ask for when it uses the image-only token")
	memoryOrganizerInterval := fs.Duration("memory-organizer-interval", 24*time.Hour, "default interval for backend memory organizer runs; 0 uses 24h. A schedule saved in settings (memoryOrganizer) takes precedence")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: kn backend [-listen address] [-parent-stdio] [-token bearer-token]")
		fmt.Fprintln(os.Stderr, "serve the K-brain canonical session API for LiveAgent")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	// The bearer token now lives in *token; drop it (and other parent-supplied
	// secrets) from the environment so agent shells, MCP servers and hooks never
	// inherit it.
	bashrun.UnsetSecretEnv()
	if *imageTokenMaxCount < 1 {
		return errors.New("image-token-max-count must be at least 1")
	}
	if *dataDir != "" {
		root, err := filepath.Abs(*dataDir)
		if err != nil {
			return err
		}
		// Resource loaders in the runtime must use the same root as persistent stores.
		if err := os.Setenv("LIVEAGENT_HOME", root); err != nil {
			return err
		}
		*dataDir = root
	}
	data, err := storage.OpenLocal(storage.Options{Root: *dataDir, ConfigPath: *configPath, SessionDir: *sessionDir, LegacyDesktopDir: *legacyDesktopDir})
	if err != nil {
		return fmt.Errorf("initialize backend storage: %w", err)
	}
	defer data.Close()
	// Backend sessions no longer offer remember/forget; carry their saved facts into the store.
	if _, err := data.Memory.ImportMarkdown(memory.Installation()); err != nil {
		fmt.Fprintln(os.Stderr, "memory: memory.md import incomplete:", err)
	}
	if *prepareStorage {
		fmt.Println("k-brain backend storage prepared")
		return nil
	}
	cfg, store, configFilename := data.Config, data.Sessions, data.ConfigPath
	settings := backend.NewSettingsStore(cfg, data.SaveConfig)
	// The organizer schedule saved through /v1/settings overrides the flag.
	if err := settings.UseMemoryOrganizerFile(configFilename); err != nil {
		fmt.Fprintln(os.Stderr, "memory organizer: ignoring unreadable saved schedule:", err)
	}
	closeTools, err := initializeToolRuntime(cfg)
	if err != nil {
		return err
	}
	defer closeTools()
	// LiveAgent edits get language-server diagnostics through the agent's reminders.
	defer startLSP(cfg)()
	liveMCP, err := mcp.OpenLiveManager(context.Background(), configFilename+".live-mcp.json", mcp.FromConfigMap(cfg.MCPServers))
	if err != nil {
		return fmt.Errorf("MCP manager: %w", err)
	}
	defer liveMCP.Close()
	promptStore := data.Prompts

	models := make([]backendModel, 0, len(cfg.Models))
	for name, model := range cfg.Models {
		provider := routing.ResolvedProvider(cfg, name, "")
		models = append(models, backendModel{name: name, provider: provider, id: model.ID})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].name < models[j].name })
	modelRefs := make([]protocol.ModelRef, 0, len(models))
	for _, model := range models {
		id := model.id
		if id == "" {
			id = model.name
		}
		modelRefs = append(modelRefs, protocol.ModelRef{Provider: model.provider, Model: id})
	}

	factory := func(ctx context.Context, cwd string, selected protocol.ModelRef) (*agent.Agent, error) {
		current := settings.Snapshot()
		modelName := selected.Model
		provider := selected.Provider
		if modelName == "" {
			modelName = current.DefaultModel
		}
		route, err := routing.ResolveFailoverRouteContext(ctx, current, modelName, provider, false)
		if err != nil {
			return nil, err
		}
		resolvePrompt := func() (string, error) {
			base, err := sysprompt.WithResources(sysprompt.BuildStable(cwd), cwd, promptStore)
			if err != nil {
				return "", fmt.Errorf("resolve prompt resources: %w", err)
			}
			return base + sysprompt.SkillsPrompt(cwd), nil
		}
		resolvedPrompt, promptResolveErr := resolvePrompt()
		if promptResolveErr != nil {
			return nil, promptResolveErr
		}
		ag := agent.New(route.Client, route.APIModel, route.MaxOutput, resolvedPrompt, agent.WithExperimental(current.Experimental), agent.WithSystemPromptResolver(resolvePrompt), agent.WithTurnTimeContext(), agent.WithOutputLimitContinuation(), withToolAvailability(current))
		ag.ModelName, ag.Provider = route.ModelName, route.ProviderName
		ag.ContextLimit, ag.Vision, ag.WorkingDir = route.ContextLimit, route.Vision, cwd
		ag.WorktreeSubagents = current.WorktreeSubagents != nil && *current.WorktreeSubagents
		ag.SandboxPolicy = current.Sandbox.Policy(cwd)
		if current.TaskModel != "" {
			if task, taskErr := routing.TaskDefaultForContext(ctx, current); taskErr == nil {
				ag.TaskDefault = task
			}
		}
		return ag, nil
	}

	memoryStore := data.Memory
	memoryRuntimeFactory := func(ctx context.Context, cwd string, selected protocol.ModelRef) (*memoryruntime.Runtime, error) {
		resolve := func(resolveCtx context.Context, requested string) (ai.Client, string, error) {
			name := requested
			if name == "" {
				name = selected.Model
			}
			route, routeErr := routing.ResolveFailoverRouteContext(resolveCtx, settings.Snapshot(), name, selected.Provider, false)
			if routeErr != nil {
				return nil, "", routeErr
			}
			return route.Client, route.APIModel, nil
		}
		return memoryruntime.New(memoryruntime.Config{Store: memoryStore, ResolveModel: resolve, ExtractionModel: selected.Model, OrganizerModel: selected.Model})
	}

	organizerInterval := *memoryOrganizerInterval
	if organizerInterval <= 0 {
		organizerInterval = 24 * time.Hour
	}
	images, imageErr := openImageRuntime(context.Background(), data.Root, settings, localImageListener(*listen))
	var imageModule *backend.ImageModule
	if imageErr != nil {
		if cfg.ImageConfigUnavailable() {
			fmt.Fprintln(os.Stderr, "image workspace unavailable: invalid image configuration; original configuration preserved, ordinary chat remains available")
		} else {
			fmt.Fprintln(os.Stderr, "image workspace unavailable: unable to initialize image storage")
		}
	} else {
		imageModule = images.module
		// The image-only token exists only where the desktop owner scope does:
		// a loopback listener protected by the main token.
		if imageModule.AllowLocalImageScope && *token != "" {
			var raw [32]byte
			if _, err := rand.Read(raw[:]); err != nil {
				return fmt.Errorf("image token: %w", err)
			}
			imageModule.RestrictedToken = hex.EncodeToString(raw[:])
			imageModule.RestrictedMaxJobCount = *imageTokenMaxCount
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := images.Close(closeCtx); err != nil {
				fmt.Fprintln(os.Stderr, "image workspace shutdown did not complete")
			}
		}()
	}
	// SSHManager's hosts and known_hosts live beside the config file, hidden
	// from sandboxed commands like the rest of the backend's data.
	sshDir := ""
	if configFilename != "" {
		sshDir = filepath.Join(filepath.Dir(configFilename), "ssh")
	}
	masked := sandboxMaskedDirs(store.SessionsDir())
	if sshDir != "" {
		masked = append(masked, sshDir)
	}
	server, err := backend.New(backend.Options{
		Image:                   imageModule,
		Store:                   store,
		MemoryStore:             memoryStore,
		Factory:                 factory,
		MemoryRuntimeFactory:    memoryRuntimeFactory,
		MemoryOrganizerInterval: organizerInterval,
		EventDir:                store.SessionsDir() + string(os.PathSeparator) + "backend-events",
		Token:                   *token,
		Models:                  modelRefs,
		Settings:                settings,
		MCP:                     liveMCP,
		Prompts:                 promptStore,
		Roles:                   data.Roles,
		DefaultCWD:              cwd(),
		FilesystemRoots:         filesystemRoots,
		Build:                   protocol.NewBuild(version, revision),
		PermissionRulesDir:      permissionRulesDir(),
		SandboxMasked:           masked,
		SandboxEnvKeep:          cfg.Sandbox.EnvKeep,
		SSHDir:                  sshDir,
		// Plugins load as in the other modes; a workspace's own plugins only
		// while the folder is trusted.
		Plugins: backend.NewPluginHost(),
	})
	if err != nil {
		return err
	}
	defer server.Close()

	httpServer := &http.Server{Addr: *listen, Handler: server, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 0, IdleTimeout: 2 * time.Minute}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(listener) }()
	readyAddr := listener.Addr().String()
	if host, port, splitErr := net.SplitHostPort(readyAddr); splitErr == nil && (host == "" || host == "::" || host == "0.0.0.0") {
		readyAddr = net.JoinHostPort("127.0.0.1", port)
	}
	// Publish the image endpoint for kn mcp serve. It is optional: a write
	// failure leaves the backend fully usable from LiveAgent.
	if imageModule != nil && imageModule.RestrictedToken != "" {
		link := imagelink.Discovery{URL: "http://" + readyAddr, ImageToken: imageModule.RestrictedToken, MaxJobCount: imageModule.RestrictedMaxJobCount, PID: os.Getpid(), Version: version}
		if err := imagelink.Write(data.Root, link); err != nil {
			fmt.Fprintln(os.Stderr, "image MCP discovery unavailable:", err)
		} else {
			defer imagelink.Remove(data.Root, link.PID)
		}
	}
	fmt.Printf("k-brain backend listening on http://%s\n", readyAddr)
	// A wedged backend can be inspected without stopping it: SIGUSR1 (Unix)
	// or GET /v1/debug/stacks writes every goroutine's stack next to
	// k-brain.log, and the watchdog does so by itself after a 20 s stall.
	stopStacks := stackdump.OnSignal(reportStacks("k-brain backend"))
	defer stopStacks()
	watchdogCtx, stopWatchdog := context.WithCancel(context.Background())
	defer stopWatchdog()
	server.Watchdog(backendWatchdogTimeout).Start(watchdogCtx)
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdown := sigCtx.Done()
	var parentStdioDone <-chan struct{}
	if *parentStdio {
		parentStdioDone = watchParentStdio(os.Stdin)
	}
	select {
	case <-shutdown:
	case <-parentStdioDone:
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	// Stop accepting requests and close SSE before cancelling runs; draining HTTP
	// first waits for streams whose tasks are only cancelled by server.Close.
	httpErr := httpServer.Close()
	return errors.Join(httpErr, server.Close())
}

func watchParentStdio(r io.Reader) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, r)
	}()
	return done
}

type backendModel struct {
	name, provider, id string
}

// permissionRulesDir is the data directory for user and project permission rules,
// shared with the TUI; empty, when unavailable, keeps remembered rules per session.
// sandboxMaskedDirs are the backend's data directories (configuration with API
// keys, sessions, memory, permission rules), hidden from sandboxed commands so a
// run cannot read credentials or grant itself permissions.
func sandboxMaskedDirs(sessionsDir string) []string {
	var dirs []string
	if dir, err := config.Dir(); err == nil && dir != "" {
		dirs = append(dirs, dir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, datapath.LegacyDirName))
	}
	if sessionsDir != "" {
		dirs = append(dirs, sessionsDir)
	}
	return dirs
}

func permissionRulesDir() string {
	dir, err := config.Dir()
	if err != nil {
		return ""
	}
	return dir
}
