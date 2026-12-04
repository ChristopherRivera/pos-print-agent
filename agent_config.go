package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const defaultGitHubUpdateURL = "https://api.github.com/repos/ChristopherRivera/pos-print-agent/releases/latest"

type AgentConfig struct {
	EnableFacturacionWS bool   `json:"enable_facturacion_ws"`
	EnableErpPrintAPI   bool   `json:"enable_erp_print_api"`
	ShowGetnetPOS       bool   `json:"show_getnet_pos"`
	UpdateURL           string `json:"update_url"`
}

var (
	agentConfigMutex   sync.RWMutex
	currentAgentConfig = AgentConfig{
		EnableFacturacionWS: true,
		EnableErpPrintAPI:   true,
		ShowGetnetPOS:       false,
		UpdateURL:           defaultGitHubUpdateURL,
	}

	facturacionSrvMutex sync.Mutex
	facturacionServer   *http.Server
)

func getAgentConfig() AgentConfig {
	agentConfigMutex.RLock()
	defer agentConfigMutex.RUnlock()
	return currentAgentConfig
}

func loadAgentConfig() {
	cfgPath := filepath.Join(getDataDir(), "agent_config.json")
	if data, err := os.ReadFile(cfgPath); err == nil {
		cfg := currentAgentConfig
		if err := json.Unmarshal(data, &cfg); err == nil {
			if cfg.UpdateURL == "" {
				cfg.UpdateURL = defaultGitHubUpdateURL
			}
			agentConfigMutex.Lock()
			currentAgentConfig = cfg
			agentConfigMutex.Unlock()
			addLog("SYSTEM", "INFO", "Módulos cargados -> Facturación WS: %v | API ERP: %v | Getnet Visible: %v",
				cfg.EnableFacturacionWS, cfg.EnableErpPrintAPI, cfg.ShowGetnetPOS)
			return
		}
	}
	_ = saveAgentConfig(currentAgentConfig)
}

func saveAgentConfig(cfg AgentConfig) error {
	if cfg.UpdateURL == "" {
		cfg.UpdateURL = defaultGitHubUpdateURL
	}
	cfgPath := filepath.Join(getDataDir(), "agent_config.json")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	agentConfigMutex.Lock()
	currentAgentConfig = cfg
	agentConfigMutex.Unlock()
	return os.WriteFile(cfgPath, data, 0644)
}

func syncFacturacionServer(port string) {
	cfg := getAgentConfig()

	facturacionSrvMutex.Lock()
	defer facturacionSrvMutex.Unlock()

	if cfg.EnableFacturacionWS && facturacionServer == nil {
		go startFacturacionClWebSocketServer(port)
	} else if !cfg.EnableFacturacionWS && facturacionServer != nil {
		srv := facturacionServer
		facturacionServer = nil
		go func(s *http.Server) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = s.Shutdown(ctx)
			addLog("FACTURACION", "WARN", "WebSocket Facturación.cl (puerto %s) desactivado por configuración.", port)
		}(srv)
	}
}
