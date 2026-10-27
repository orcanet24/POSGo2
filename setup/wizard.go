package setup

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"erpgow/POS/config"
)

// Run ejecuta el wizard de configuración del POS.
func Run() error {
	reader := bufio.NewReader(os.Stdin)

	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println("  ERPGo POS — Asistente de Configuración")
	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println()

	cfg := loadExisting()

	fmt.Println()
	fmt.Println("Configuración del terminal POS:")
	fmt.Println()

	serverURL := ask(reader, "URL del servidor ERPGo", cfg.ServerURL)
	apiKey := ask(reader, "API Key", cfg.APIKey)
	terminalID := ask(reader, "ID de terminal", cfg.TerminalID)
	branchID := askInt(reader, "ID de sucursal", cfg.BranchID)
	branchName := ask(reader, "Nombre de sucursal", cfg.BranchName)

	fmt.Println()
	fmt.Println("Impresora fiscal:")
	printerPort := ask(reader, "Puerto COM", cfg.PrinterPort)
	printerBrand := ask(reader, "Marca (epson/bematech)", cfg.PrinterBrand)
	printerModel := ask(reader, "Modelo", cfg.PrinterModel)
	baudRate := askInt(reader, "Baud rate", cfg.BaudRate)

	fmt.Println()
	fmt.Println("Sincronización:")
	syncInterval := askInt(reader, "Intervalo sync (segundos)", cfg.SyncInterval)
	grpcPort := ask(reader, "Puerto gRPC", "9095")

	// Guardar .env
	envContent := fmt.Sprintf(`POS_SERVER_URL=%s
POS_API_KEY=%s
POS_TERMINAL_ID=%s
POS_BRANCH_ID=%d
POS_BRANCH_NAME=%s
POS_PRINTER_PORT=%s
POS_PRINTER_BRAND=%s
POS_PRINTER_MODEL=%s
POS_BAUD_RATE=%d
POS_DB_PATH=%s
POS_LOG_PATH=%s
POS_SYNC_INTERVAL=%d
POS_FISCAL_ENABLED=true
POS_OFFLINE_ALLOWED=true
POS_MAX_OFFLINE_SALES=1000
POS_GRPC_PORT=%s
`, serverURL, apiKey, terminalID, branchID, branchName,
		printerPort, printerBrand, printerModel, baudRate,
		cfg.DBPath, cfg.LogPath, syncInterval, grpcPort)

	if err := os.WriteFile(".env", []byte(envContent), 0644); err != nil {
		return fmt.Errorf("guardando .env: %w", err)
	}

	fmt.Println()
	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println("  CONFIGURACIÓN COMPLETADA")
	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println()
	fmt.Println("  Archivo .env creado en el directorio actual.")
	fmt.Println("  Arrancar POS: pos.exe")
	fmt.Println()

	return nil
}

func loadExisting() *config.Config {
	cfg := &config.Config{}
	cfg.SetDefault()

	data, err := os.ReadFile(".env")
	if err != nil {
		return cfg
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])

		switch key {
		case "POS_SERVER_URL":
			cfg.ServerURL = val
		case "POS_API_KEY":
			cfg.APIKey = val
		case "POS_TERMINAL_ID":
			cfg.TerminalID = val
		case "POS_BRANCH_ID":
			if id, err := strconv.Atoi(val); err == nil {
				cfg.BranchID = id
			}
		case "POS_BRANCH_NAME":
			cfg.BranchName = val
		case "POS_PRINTER_PORT":
			cfg.PrinterPort = val
		case "POS_PRINTER_BRAND":
			cfg.PrinterBrand = val
		case "POS_PRINTER_MODEL":
			cfg.PrinterModel = val
		case "POS_BAUD_RATE":
			if b, err := strconv.Atoi(val); err == nil {
				cfg.BaudRate = b
			}
		case "POS_DB_PATH":
			cfg.DBPath = val
		case "POS_LOG_PATH":
			cfg.LogPath = val
		case "POS_SYNC_INTERVAL":
			if s, err := strconv.Atoi(val); err == nil {
				cfg.SyncInterval = s
			}
		case "POS_GRPC_PORT":
			if p, err := strconv.Atoi(val); err == nil {
				cfg.GRPCServerURL = fmt.Sprintf("localhost:%d", p)
			}
		}
	}

	return cfg
}

func ask(reader *bufio.Reader, label, defaultVal string) string {
	if defaultVal != "" {
		fmt.Printf("  %s [%s]: ", label, defaultVal)
	} else {
		fmt.Printf("  %s: ", label)
	}
	val, _ := reader.ReadString('\n')
	val = strings.TrimSpace(val)
	if val == "" {
		return defaultVal
	}
	return val
}

func askInt(reader *bufio.Reader, label string, defaultVal int) int {
	for {
		fmt.Printf("  %s [%d]: ", label, defaultVal)
		val, _ := reader.ReadString('\n')
		val = strings.TrimSpace(val)
		if val == "" {
			return defaultVal
		}
		if n, err := strconv.Atoi(val); err == nil {
			return n
		}
		fmt.Println("    Ingrese un número válido")
	}
}
