package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/modelsphere/model-store/internal/agent"
	"github.com/modelsphere/model-store/internal/config"
)

func main() {
	var (
		configPath = flag.String("config", envOrDefault("CONFIG_PATH", "/etc/model-store/config.yaml"), "Path to model-store YAML config file")
		nodeName   = flag.String("node-name", envOrDefault("NODE_NAME", ""), "Kubernetes Node name this agent manages")
		namespace  = flag.String("namespace", envOrDefault("POD_NAMESPACE", "modelsphere-system"), "Namespace used as default for Secret lookups")
		kubeconfig = flag.String("kubeconfig", envOrDefault("KUBECONFIG", ""), "Path to kubeconfig (uses in-cluster config when empty)")
		healthAddr = flag.String("health-addr", envOrDefault("HEALTH_ADDR", ":8081"), "Address for /healthz, /readyz, and /status")
		logLevel   = flag.String("log-level", envOrDefault("LOG_LEVEL", "info"), "Log level: debug, info, warn, error")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(*logLevel),
	}))
	slog.SetDefault(logger)

	if strings.TrimSpace(*nodeName) == "" {
		logger.Error("node-name / NODE_NAME is required")
		os.Exit(1)
	}

	var cfg *config.Config
	var err error
	if _, statErr := os.Stat(*configPath); statErr == nil {
		cfg, err = config.LoadFile(*configPath)
		if err != nil {
			logger.Error("failed to load config", "path", *configPath, "err", err)
			os.Exit(1)
		}
	} else {
		logger.Warn("config file not found; using built-in defaults", "path", *configPath)
		cfg = config.Default()
	}

	restCfg, err := buildRestConfig(*kubeconfig)
	if err != nil {
		logger.Error("failed to build kubernetes config", "err", err)
		os.Exit(1)
	}

	kubeClient, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Error("failed to create kubernetes client", "err", err)
		os.Exit(1)
	}
	dynClient, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		logger.Error("failed to create dynamic client", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ag := agent.New(agent.Options{
		NodeName:      *nodeName,
		Namespace:     *namespace,
		HealthAddr:    *healthAddr,
		Config:        cfg,
		KubeClient:    kubeClient,
		DynamicClient: dynClient,
		Logger:        logger,
	})

	if err := ag.Run(ctx); err != nil {
		logger.Error("agent exited with error", "err", err)
		os.Exit(1)
	}
}

func buildRestConfig(kubeconfigPath string) (*rest.Config, error) {
	if strings.TrimSpace(kubeconfigPath) != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config failed (pass --kubeconfig for local runs): %w", err)
	}
	return cfg, nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
