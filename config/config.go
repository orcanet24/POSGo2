package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds all POS terminal configuration.
//
// Precedencia al cargar:
//
//  1. Variables de entorno (incluidas las del .env ya cargado)
//  2. Archivo JSON pasado con -config (compatibilidad)
//  3. Valores por defecto
//
// El .env es el archivo que edita el técnico en la caja. config.json sigue
// funcionando para instalaciones antiguas, pero no es necesario.
type Config struct {
	// Identidad del terminal y empresa.
	Tenant     string `json:"tenant"`
	TerminalID string `json:"terminal_id"`
	BranchID   int    `json:"branch_id"`
	BranchName string `json:"branch_name"`

	// Conexión con ERPGo.
	APIKey        string `json:"api_key"`
	ERPAPIKey     string `json:"erp_api_key"`
	ERPBaseURL    string `json:"erp_base_url"`
	ServerURL     string `json:"server_url"`
	GRPCServerURL string `json:"grpc_server_url"`

	// TLS. TLSCACert permite confiar en una CA propia (VPS con certificado
	// interno). TLSInsecure desactiva la verificación: solo para una LAN de
	// laboratorio; se avisa en el arranque.
	TLSCACert   string `json:"tls_ca_cert"`
	TLSInsecure bool   `json:"tls_insecure"`

	// Impresora fiscal.
	PrinterPort  string `json:"printer_port"`
	PrinterBrand string `json:"printer_brand"`
	PrinterModel string `json:"printer_model"`
	BaudRate     int    `json:"baud_rate"`

	// Almacenamiento local.
	DBPath  string `json:"db_path"`
	LogPath string `json:"log_path"`

	// Ritmos. SyncInterval es cada cuánto se intenta subir la cola (ventas y
	// turnos). CatalogInterval es cada cuánto se baja catálogo/clientes: no
	// hace falta cada 30 s y castiga al servidor.
	SyncInterval    int `json:"sync_interval"`
	CatalogInterval int `json:"catalog_interval"`
	RequestTimeout  int `json:"request_timeout"`

	// Operación.
	FiscalEnabled   bool   `json:"fiscal_enabled"`
	OfflineAllowed  bool   `json:"offline_allowed"`
	MaxOfflineSales int    `json:"max_offline_sales"`
	CashRegisterID  string `json:"cash_register_id"`

	// IGTFRate es el porcentaje de retención por pagos en divisa, en decimal
	// (0.03 = 3 %). Se configurable porque la alícuota la fija la SENIAT y
	// puede cambiar sin recompilar la caja; el default es el 3 % vigente.
	IGTFRate float64 `json:"igtf_rate"`

	// EnvFile es el .env del que se leyó/escribió esta configuración. No se
	// serializa: es una ruta local de la estación.
	EnvFile string `json:"-"`

	// tenantWasSet recuerda si la empresa vino de una fuente explícita
	// (.env, entorno o JSON). Sin esto no se distingue "no elegida" de
	// "elegida como default" y se volvería a preguntar en cada arranque.
	tenantWasSet bool
}

// SetDefaults fills zero-value fields with their defaults.
func (c *Config) SetDefaults() {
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
		c.DBPath = "data/pos_terminal.db"
	}
	if c.LogPath == "" {
		c.LogPath = "data/pos.log"
	}
	if c.SyncInterval == 0 {
		c.SyncInterval = 30
	}
	if c.CatalogInterval == 0 {
		c.CatalogInterval = 900
	}
	if c.RequestTimeout == 0 {
		c.RequestTimeout = 25
	}
	if c.MaxOfflineSales == 0 {
		c.MaxOfflineSales = 1000
	}
	// El 0 no es un valor válido de alícuota: si nadie la configuró, la regla
	// fiscal vigente (3 %) es el default.
	if c.IGTFRate <= 0 {
		c.IGTFRate = 0.03
	}
	// Los booleanos no distinguen "no puesto" de "false". El .env los fija
	// explícitamente; el default operativo es permitir offline y no exigir
	// impresora (una caja sin fiscal debe poder vender igual).
	if os.Getenv("POS_FISCAL_ENABLED") == "" && !c.FiscalEnabled {
		c.FiscalEnabled = false
	}
	if os.Getenv("POS_OFFLINE_ALLOWED") == "" && !c.OfflineAllowed {
		c.OfflineAllowed = true
	}
}

// overrideWithEnv replaces fields from environment variables when present.
func (c *Config) overrideWithEnv() {
	if v := os.Getenv("POS_TENANT"); strings.TrimSpace(v) != "" {
		c.Tenant = strings.TrimSpace(v)
		c.tenantWasSet = true
	}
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
	if v := os.Getenv("POS_GRPC_SERVER_URL"); v != "" {
		c.GRPCServerURL = v
	} else if v := os.Getenv("POS_GRPC_PORT"); v != "" {
		c.GRPCServerURL = "localhost:" + v
	}
	if v := os.Getenv("POS_TLS_CA_CERT"); v != "" {
		c.TLSCACert = v
	}
	if v := os.Getenv("POS_TLS_INSECURE"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.TLSInsecure = b
		}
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
	if v := os.Getenv("POS_CATALOG_INTERVAL"); v != "" {
		if s, err := strconv.Atoi(v); err == nil {
			c.CatalogInterval = s
		}
	}
	if v := os.Getenv("POS_REQUEST_TIMEOUT"); v != "" {
		if s, err := strconv.Atoi(v); err == nil {
			c.RequestTimeout = s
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
	if v := os.Getenv("POS_CASH_REGISTER_ID"); v != "" {
		c.CashRegisterID = v
	}
	// Alícuota IGTF: se acepta tanto en decimal (0.03) como en porcentaje
	// (3), porque el técnico que lee la Gaceta escribe el número que ve.
	if v := os.Getenv("POS_IGTF_RATE"); v != "" {
		if r, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && r > 0 {
			if r > 1 {
				r = r / 100.0
			}
			c.IGTFRate = r
		}
	}
}

// validate checks required fields and returns an error if any are missing.
func (c *Config) validate() error {
	var missing []string
	if strings.TrimSpace(c.APIKey) == "" {
		missing = append(missing, "APIKey (POS_API_KEY)")
	}
	if strings.TrimSpace(c.ServerURL) == "" {
		missing = append(missing, "ServerURL (POS_SERVER_URL)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("faltan datos obligatorios en el .env: %s", strings.Join(missing, ", "))
	}
	return nil
}

// Load reads configuration with the following precedence:
//
//  1. Environment variables (highest)
//  2. JSON config file
//  3. Hard-coded defaults (lowest)
//
// Además carga el .env de la estación antes de aplicar variables de entorno.
func Load(configPath string) (*Config, error) {
	envPath := ResolveEnvPath()
	if err := LoadDotEnv(envPath); err != nil {
		return nil, fmt.Errorf("leyendo %s: %w", envPath, err)
	}

	cfg := &Config{EnvFile: envPath}
	cfg.SetDefaults()

	// JSON heredado (opcional).
	if configPath != "" {
		if data, err := os.ReadFile(configPath); err == nil {
			if err := json.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("failed to parse config file %s: %w", configPath, err)
			}
			if strings.TrimSpace(cfg.Tenant) != "" {
				cfg.tenantWasSet = true
			}
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("leyendo %s: %w", configPath, err)
		}
	}

	cfg.overrideWithEnv()
	cfg.SetDefaults()

	normalized, err := NormalizeServerURL(cfg.ServerURL)
	if err != nil {
		return nil, err
	}
	cfg.ServerURL = normalized

	if dir := filepath.Dir(cfg.DBPath); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	if dir := filepath.Dir(cfg.LogPath); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0o755)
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
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}
	return nil
}

// SaveEnv persiste la identidad operativa en el .env de la estación.
func (c *Config) SaveEnv() error {
	path := c.EnvFile
	if path == "" {
		path = ResolveEnvPath()
		c.EnvFile = path
	}
	values := map[string]string{
		"POS_TENANT":      c.Tenant,
		"POS_TERMINAL_ID": c.TerminalID,
	}
	if c.BranchID > 0 {
		values["POS_BRANCH_ID"] = strconv.Itoa(c.BranchID)
	}
	if c.BranchName != "" {
		values["POS_BRANCH_NAME"] = c.BranchName
	}
	return UpsertEnvFile(path, values)
}

// NormalizeServerURL deja el server_url en una forma canónica.
//
// Reglas (pensadas para VPS por internet y para LAN, desde el día 1):
//   - Con scheme explícito se respeta tal cual (http:// o https://).
//   - Sin scheme:
//   - host local/privado → http:// (LAN)
//   - host público con puerto explícito distinto de 443 → http:// (el
//     operador está describiendo un puerto concreto, p. ej. :8080)
//   - host público sin puerto o con :443 → https://
//
// Se recorta la barra final y se valida que sea una URL absoluta.
func NormalizeServerURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("POS_SERVER_URL está vacío")
	}

	hasScheme := strings.Contains(s, "://")
	if !hasScheme {
		host, port := splitHostPortLoose(s)
		switch {
		case EsHostLocal(host):
			s = "http://" + s
		case port != "" && port != "443":
			s = "http://" + s
		default:
			s = "https://" + s
		}
	}

	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("POS_SERVER_URL inválida: %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("POS_SERVER_URL debe ser http:// o https:// (recibido %q)", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.Fragment = ""
	return u.String(), nil
}

// splitHostPortLoose separa host y puerto sin exigir IPv6 entre corchetes.
func splitHostPortLoose(s string) (host, port string) {
	s = strings.TrimPrefix(s, "//")
	// IPv6 literal sin scheme: [::1]:8080
	if strings.HasPrefix(s, "[") {
		if end := strings.Index(s, "]"); end >= 0 {
			host = s[1:end]
			if rest := s[end+1:]; strings.HasPrefix(rest, ":") {
				port = rest[1:]
			}
			return host, port
		}
	}
	if i := strings.LastIndex(s, ":"); i >= 0 && strings.Count(s, ":") == 1 {
		return s[:i], s[i+1:]
	}
	return s, ""
}

// ValidateTransport avisa/niega un enlace en claro hacia internet.
//
// Un http:// a un host público manda la API key y los datos de clientes sin
// cifrar. Se rechaza salvo que el operador declare explícitamente
// POS_ALLOW_PLAINTEXT=1 (laboratorio o VPN ya cifrada). La decisión de si el
// host es LAN o público la toma ExigirTLS (config/netsec.go).
func (c *Config) ValidateTransport() error {
	if strings.HasPrefix(strings.ToLower(c.ServerURL), "https://") {
		return nil
	}
	requiereTLS, err := ExigirTLS(c.ServerURL)
	if err != nil {
		return err
	}
	if requiereTLS {
		return fmt.Errorf(
			"POS_SERVER_URL=%s es http:// hacia un host público: la API key viajaría sin cifrar.\n"+
				"  Use https:// (recomendado) o, si ya hay una VPN/cifrado de transporte, defina POS_ALLOW_PLAINTEXT=1",
			c.ServerURL)
	}
	return nil
}

// EnsureIdentity completa la identidad de la estación:
//
//   - TerminalID: si no viene en el .env, se genera uno único y estable y se
//     persiste. Nunca se usa un contador compartido.
//   - Tenant: si no viene, se pregunta por consola la primera vez. En un
//     arranque sin consola (servicio) se usa "default" y se avisa.
//
// ask recibe el prompt y el valor por defecto; si es nil se usa stdin cuando
// hay consola.
func (c *Config) EnsureIdentity(ask func(prompt, def string) string) error {
	changed := false

	if strings.TrimSpace(c.TerminalID) == "" {
		c.TerminalID = GenerateTerminalID()
		changed = true
		fmt.Printf("Terminal generado para esta estación: %s\n", c.TerminalID)
	}

	if strings.TrimSpace(c.Tenant) == "" {
		// Si el .env no traía POS_TENANT, hay que elegir empresa. Se distingue
		// "vacío" de "default" para no pisar una elección previa.
		if ask == nil {
			ask = defaultAsk
		}
		answer := strings.TrimSpace(ask("Empresa (tenant) de ERPGo que usará esta caja", "default"))
		if answer == "" {
			answer = "default"
		}
		c.Tenant = answer
		c.tenantWasSet = true
		changed = true
	}

	if changed {
		return c.SaveEnv()
	}
	return nil
}

// defaultAsk pregunta por stdin solo si hay una consola interactiva.
func defaultAsk(prompt, def string) string {
	if !stdinIsTerminal() {
		fmt.Printf("%s: usando %q (sin consola interactiva; cámbielo en el .env)\n", prompt, def)
		return def
	}
	fmt.Printf("%s [%s]: ", prompt, def)
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// GenerateEnvFile creates a template .env file at the given path.
// The technician fills in the values before the POS terminal runs.
func GenerateEnvFile(envPath string) error {
	template := `# =============================================
# ERP Go POS — Configuración de la estación
# =============================================
# Edite este archivo y reinicie el POS.
# POS_TENANT se pregunta la primera vez; cámbielo aquí si la caja
# debe pasar a otra empresa del ERP.

# --- Identidad ---
POS_TENANT=default
POS_TERMINAL_ID=
POS_BRANCH_ID=
POS_BRANCH_NAME=

# --- Servidor ERPGo ---
# LAN:     http://192.168.1.10:8080
# VPS:     https://erp.miempresa.com
# VPS+puerto: https://erp.miempresa.com:8443
POS_SERVER_URL=
POS_API_KEY=

# --- TLS (solo si el servidor usa certificado propio) ---
# POS_TLS_CA_CERT=C:\erpgo\certs\ca.pem
POS_TLS_INSECURE=false

# --- Impresora fiscal ---
POS_PRINTER_PORT=COM1
POS_PRINTER_BRAND=epson
POS_PRINTER_MODEL=TM-2000
POS_BAUD_RATE=9600
POS_FISCAL_ENABLED=false

# --- Base de datos local y registro ---
POS_DB_PATH=data/pos_terminal.db
POS_LOG_PATH=data/pos.log

# --- Ritmos (segundos) ---
POS_SYNC_INTERVAL=30
POS_CATALOG_INTERVAL=900
POS_REQUEST_TIMEOUT=25

# --- Operación ---
POS_OFFLINE_ALLOWED=true
POS_MAX_OFFLINE_SALES=1000
# Retención IGTF sobre pagos en divisa: se acepta 0.03 o 3.
POS_IGTF_RATE=0.03
`
	if err := os.WriteFile(envPath, []byte(template), 0o600); err != nil {
		return fmt.Errorf("failed to write .env template: %w", err)
	}
	return nil
}
