package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds all POS terminal configuration.
type Config struct {
	TerminalID      string `json:"terminal_id"`
	BranchID        int    `json:"branch_id"`
	BranchName      string `json:"branch_name"`
	APIKey          string `json:"api_key"`
	ERPAPIKey       string `json:"erp_api_key"`
	ERPBaseURL      string `json:"erp_base_url"`
	ServerURL       string `json:"server_url"`
	GRPCServerURL   string `json:"grpc_server_url"`
	PrinterPort     string `json:"printer_port"`
	PrinterBrand    string `json:"printer_brand"`
	PrinterModel    string `json:"printer_model"`
	BaudRate        int    `json:"baud_rate"`
	DBPath          string `json:"db_path"`
	SyncInterval    int    `json:"sync_interval"`
	LogPath         string `json:"log_path"`
	FiscalEnabled   bool   `json:"fiscal_enabled"`
	OfflineAllowed  bool   `json:"offline_allowed"`
	MaxOfflineSales int    `json:"max_offline_sales"`
	CashRegisterID   string `json:"cash_register_id"`
}

// setDefault fills zero-value fields with their defaults.
func (c *Config) setDefault() {
	if c.GRPCServerURL == "" {
		c.GRPCServerURL = "localhost:9095"
	}
	if c.PrinterPort == "" {
		c.PrinterPort = "COM1"
	}
	if c.PrinterBrand == "" {
		c.PrinterBrand = "epson"
	}
	if c.PrinterModel == "" {
		c.PrinterModel = "TM-2000"
	}
	if c.BaudRate == 0 {
		c.BaudRate = 9600
	}
	if c.DBPath == "" {
		c.DBPath = "../data/pos_terminal.db"
	}
	if c.SyncInterval == 0 {
		c.SyncInterval = 30
	}
	if c.LogPath == "" {
		c.LogPath = "../data/pos.log"
	}
	if !c.FiscalEnabled {
		c.FiscalEnabled = true
	}
	if !c.OfflineAllowed {
		c.OfflineAllowed = true
	}
	if c.MaxOfflineSales == 0 {
		c.MaxOfflineSales = 1000
	}
}

// overrideWithEnv replaces fields from environment variables when present.
func (c *Config) overrideWithEnv() {
	if v := os.Getenv("POS_TERMINAL_ID"); v != "" {
		c.TerminalID = v
	}
	if v := os.Getenv("POS_BRANCH_ID"); v != "" {
		if id, err := strconv.Atoi(v); err == nil {
			c.BranchID = id
		}
	}
	if v := os.Getenv("POS_BRANCH_NAME"); v != "" {
		c.BranchName = v
	}
	if v := os.Getenv("POS_API_KEY"); v != "" {
		c.APIKey = v
	}
	if v := os.Getenv("POS_ERP_API_KEY"); v != "" {
		c.ERPAPIKey = v
	}
	if v := os.Getenv("POS_ERP_BASE_URL"); v != "" {
		c.ERPBaseURL = v
	}
	if v := os.Getenv("POS_SERVER_URL"); v != "" {
		c.ServerURL = v
	}
	if v := os.Getenv("POS_GRPC_PORT"); v != "" {
		c.GRPCServerURL = "localhost:" + v
	}
	if v := os.Getenv("POS_PRINTER_PORT"); v != "" {
		c.PrinterPort = v
	}
	if v := os.Getenv("POS_PRINTER_BRAND"); v != "" {
		c.PrinterBrand = v
	}
	if v := os.Getenv("POS_PRINTER_MODEL"); v != "" {
		c.PrinterModel = v
	}
	if v := os.Getenv("POS_BAUD_RATE"); v != "" {
		if b, err := strconv.Atoi(v); err == nil {
			c.BaudRate = b
		}
	}
	if v := os.Getenv("POS_DB_PATH"); v != "" {
		c.DBPath = v
	}
	if v := os.Getenv("POS_SYNC_INTERVAL"); v != "" {
		if s, err := strconv.Atoi(v); err == nil {
			c.SyncInterval = s
		}
	}
	if v := os.Getenv("POS_LOG_PATH"); v != "" {
		c.LogPath = v
	}
	if v := os.Getenv("POS_FISCAL_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.FiscalEnabled = b
		}
	}
	if v := os.Getenv("POS_OFFLINE_ALLOWED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.OfflineAllowed = b
		}
	}
	if v := os.Getenv("POS_MAX_OFFLINE_SALES"); v != "" {
		if m, err := strconv.Atoi(v); err == nil {
			c.MaxOfflineSales = m
		}
	}
}

// validate checks required fields and returns an error if any are missing.
func (c *Config) validate() error {
	var missing []string
	if strings.TrimSpace(c.TerminalID) == "" {
		missing = append(missing, "TerminalID (POS_TERMINAL_ID)")
	}
	if strings.TrimSpace(c.APIKey) == "" {
		missing = append(missing, "APIKey (POS_API_KEY)")
	}
	if strings.TrimSpace(c.ServerURL) == "" {
		missing = append(missing, "ServerURL (POS_SERVER_URL)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required config fields: %s", strings.Join(missing, ", "))
	}
	return nil
}

// Load reads configuration with the following precedence:
//
//	1. Environment variables (highest)
//	2. JSON config file
//	3. Hard-coded defaults (lowest)
//
// It validates required fields and returns a populated *Config.
func Load(configPath string) (*Config, error) {
	cfg := &Config{}
	cfg.setDefault()

	// Try to read JSON config file (overrides defaults).
	if configPath != "" {
		if data, err := os.ReadFile(configPath); err == nil {
			if err := json.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("failed to parse config file %s: %w", configPath, err)
			}
		}
	}

	// Environment variables override everything.
	cfg.overrideWithEnv()

	// Ensure directory paths exist.
	if dir := filepath.Dir(cfg.DBPath); dir != "." && dir != "/" {
		_ = os.MkdirAll(dir, 0755)
	}
	if dir := filepath.Dir(cfg.LogPath); dir != "." && dir != "/" {
		_ = os.MkdirAll(dir, 0755)
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save persists the configuration to a JSON file with 0600 permissions.
func (c *Config) Save(configPath string) error {
	if configPath == "" {
		return fmt.Errorf("config path cannot be empty")
	}
	dir := filepath.Dir(configPath)
	if dir != "." && dir != "/" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	return nil
}

// GenerateEnvFile creates a template .env file at the given path.
// The technician fills in the values before the POS terminal runs.
func GenerateEnvFile(envPath string) error {
	template := `# =============================================
# ERP Go POS Terminal - Environment Variables
# =============================================
# Fill in the values below and restart the terminal.

# --- Server Connection ---
POS_TERMINAL_ID=
POS_API_KEY=
POS_SERVER_URL=http://localhost:8080
POS_GRPC_PORT=9095

# --- Branch Info ---
POS_BRANCH_ID=
POS_BRANCH_NAME=

# --- Printer Settings ---
POS_PRINTER_PORT=COM1
POS_PRINTER_BRAND=epson
POS_PRINTER_MODEL=TM-2000
POS_BAUD_RATE=9600

# --- Database & Logging ---
POS_DB_PATH=../data/pos_terminal.db
POS_LOG_PATH=../data/pos.log
POS_SYNC_INTERVAL=30

# --- Operational Flags ---
POS_FISCAL_ENABLED=true
POS_OFFLINE_ALLOWED=true
POS_MAX_OFFLINE_SALES=1000
`
	if err := os.WriteFile(envPath, []byte(template), 0600); err != nil {
		return fmt.Errorf("failed to write .env template: %w", err)
	}
	return nil
}
