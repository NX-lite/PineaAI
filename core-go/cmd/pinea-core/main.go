package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"pinea-core/internal/agent"
	"pinea-core/internal/auth"
	"pinea-core/internal/bthid"
	"pinea-core/internal/bus"
	"pinea-core/internal/config"
	"pinea-core/internal/crush"
	"pinea-core/internal/llm"
	"pinea-core/internal/server"
	"pinea-core/internal/session"
	"pinea-core/internal/tools"
)

func main() {
	debug.SetMemoryLimit(40 << 20)
	debug.SetGCPercent(50)

	configPath := flag.String("config", os.Getenv("PINEA_CONFIG"), "Path to pinea-agent.yaml")
	opencodePath := flag.String("opencode-config", "", "Optional path to opencode.json")
	listenFlag := flag.String("listen", "", "Override HTTP listen address (default 127.0.0.1:4096)")
	dataDirFlag := flag.String("data-dir", "", "Override session data directory")
	hwURLFlag := flag.String("hw-url", "", "Override hardware gateway base URL (default http://127.0.0.1:8080)")
	workspaceFlag := flag.String("workspace", "", "Override workspace directory for file/bash tools")
	flag.Parse()

	cfg, err := config.Load(*configPath, *opencodePath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *listenFlag != "" {
		cfg.Core.Listen = *listenFlag
	}
	if *dataDirFlag != "" {
		cfg.Core.DataDir = *dataDirFlag
	}
	if *hwURLFlag != "" {
		cfg.Core.HWURL = *hwURLFlag
	}
	if *workspaceFlag != "" {
		cfg.Core.WorkspaceDir = *workspaceFlag
	}

	if proxyCfg, ok, err := config.LoadProxyConfig(cfg.Core.DataDir); err != nil {
		log.Printf("warning: load proxy config: %v", err)
	} else if ok && proxyCfg.ProxyURL != "" {
		cfg.LLM.ProxyURL = proxyCfg.ProxyURL
	}

	hasActiveAccount := false
	if accStore, err := config.LoadAccountStore(cfg.Core.DataDir); err != nil {
		log.Printf("warning: load account store: %v", err)
	} else if activeAcc, ok := accStore.ActiveAccount(); ok {
		activeLLM := activeAcc.ToLLMConfig(cfg.LLM.ProxyURL)
		activeLLM.MaxContextMessages = cfg.LLM.MaxContextMessages
		activeLLM.Temperature = cfg.LLM.Temperature
		activeLLM.TimeoutSeconds = cfg.LLM.TimeoutSeconds
		cfg.LLM = activeLLM
		hasActiveAccount = true
	}

	if !hasActiveAccount {
		if override, ok, err := config.LoadProviderOverride(cfg.Core.DataDir); err != nil {
			log.Printf("warning: load provider override: %v", err)
		} else if ok {
			if override.MaxContextMessages <= 0 {
				override.MaxContextMessages = cfg.LLM.MaxContextMessages
			}
			if override.Temperature == 0 {
				override.Temperature = cfg.LLM.Temperature
			}
			if override.TimeoutSeconds <= 0 {
				override.TimeoutSeconds = cfg.LLM.TimeoutSeconds
			}
			if override.ProxyURL == "" {
				override.ProxyURL = cfg.LLM.ProxyURL
			}
			cfg.LLM = config.NormalizeLLMConfig(override)
		}
	}

	store, err := session.NewStore(cfg.Core.DataDir, cfg.LLM.MaxContextMessages)
	if err != nil {
		log.Fatalf("init session store: %v", err)
	}

	ws, err := tools.NewWorkspace(cfg.Core.WorkspaceDir)
	if err != nil {
		log.Fatalf("init workspace: %v", err)
	}

	registry := tools.NewRegistry()
	tools.RegisterFileTools(registry, ws)
	registry.Register(tools.NewBashTool(ws.Root(), cfg.Safety.BlockedBashPatterns))
	tools.RegisterHardwareTools(registry, tools.NewHardwareClient(cfg.Core.HWURL))

	if len(cfg.Core.MCPServers) > 0 {
		mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 5*time.Second)
		for _, mcpErr := range tools.RegisterMCPServers(mcpCtx, registry, cfg.Core.MCPServers) {
			log.Printf("mcp warning: %v", mcpErr)
		}
		mcpCancel()
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	btMgr := bthid.NewManager()
	btMgr.SetEStop(cfg.Safety.EStopDefault)
	btMgr.Start(rootCtx)
	defer btMgr.Close()

	eventBus := bus.New()
	defer eventBus.Close()

	llmClient := llm.NewClient(cfg.LLM)
	permTimeout := time.Duration(cfg.Safety.PermissionTimeoutSeconds) * time.Second
	agentLoop := agent.NewLoop(agent.Options{
		Model:             cfg.LLM.Model,
		MaxIterations:     cfg.Core.MaxIterations,
		ConfirmHighRisk:   cfg.Safety.ConfirmHighRisk,
		PermissionTimeout: permTimeout,
		EStopDefault:      cfg.Safety.EStopDefault,
		LLMConfig:         cfg.LLM,
	}, llmClient, registry, store, eventBus)

	authMgr, err := auth.NewManager(cfg.Core.DataDir, eventBus, func(nextCfg config.LLMConfig) {
		_, _ = agentLoop.UpdateProvider(nextCfg)
	})
	if err != nil {
		log.Fatalf("init auth manager: %v", err)
	}
	defer authMgr.Close()

	ln, err := net.Listen("tcp", cfg.Core.Listen)
	if err != nil {
		log.Fatalf("listen %s: %v", cfg.Core.Listen, err)
	}

	crushBridge := crush.NewBridge(crush.Config{
		DataDir:      cfg.Core.DataDir,
		WorkspaceDir: cfg.Core.WorkspaceDir,
		ListenAddr:   ln.Addr().String(),
		HWURL:        cfg.Core.HWURL,
		BackendMode:  os.Getenv("PINEA_BACKEND"),
		BinOverride:  os.Getenv("PINEA_CRUSH_BIN"),
	}, store, eventBus)
	if cfg.Safety.EStopDefault {
		_ = crushBridge.SetEStop(rootCtx, true)
	}

	srv := server.New(cfg.Core.Listen, store, eventBus, agentLoop, btMgr)
	srv.SetDataDir(cfg.Core.DataDir)
	srv.SetAuthManager(authMgr)
	srv.SetCrushBridge(crushBridge)
	httpServer := &http.Server{
		Addr:              cfg.Core.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if crushBridge.ShouldEnable() {
		go func() {
			if err := crushBridge.Start(rootCtx); err != nil && rootCtx.Err() == nil {
				log.Printf("crush backend unavailable, using builtin loop: %v", err)
			}
		}()
	}

	go func() {
		<-rootCtx.Done()
		authMgr.Close()
		agentLoop.CancelAllRuns()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = crushBridge.Stop(shutCtx)
		_ = httpServer.Shutdown(shutCtx)
	}()

	log.Printf("pinea-core %s listening on %s (hw_url=%s, provider=%s, protocol=%s, model=%s, backend=%s)",
		server.Version, ln.Addr().String(), cfg.Core.HWURL, cfg.LLM.Provider, cfg.LLM.Protocol, cfg.LLM.Model, crushBridge.BackendMode())
	if err := httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http server: %v", err)
	}
}
