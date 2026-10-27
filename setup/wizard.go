// Package setup contiene el asistente de configuración de la estación.
//
// El wizard escribe el .env que luego lee config.Load. No pisa el archivo
// entero: usa config.UpsertEnvFile para conservar comentarios y claves que el
// técnico haya añadido (TLS, intervalos, impresora…).
package setup

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"erpgo-pos/config"
)

// Run ejecuta el wizard de configuración del POS.
func Run() error {
	reader := bufio.NewReader(os.Stdin)
	envPath := config.ResolveEnvPath()

	existing, err := config.ParseEnvFile(envPath)
	if err != nil {
		return fmt.Errorf("leyendo %s: %w", envPath, err)
	}
	def := func(key, fallback string) string {
		if v := strings.TrimSpace(existing[key]); v != "" {
			return v
		}
		return fallback
	}

	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println("  ERPGo POS — Asistente de Configuración")
	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println()
	fmt.Printf("  Archivo: %s\n", envPath)
	fmt.Println()

	fmt.Println("Identidad de la caja:")
	tenant := ask(reader, "Empresa (tenant) de ERPGo", def("POS_TENANT", "default"))
	terminalID := ask(reader, "ID de terminal (vacío = generar uno único)", def("POS_TERMINAL_ID", ""))
	if strings.TrimSpace(terminalID) == "" {
		terminalID = config.GenerateTerminalID()
		fmt.Printf("  → Generado: %s\n", terminalID)
	}

	fmt.Println()
	fmt.Println("Servidor ERPGo (LAN o VPS):")
	fmt.Println("  LAN:      http://192.168.1.10:8080")
	fmt.Println("  VPS:      https://erp.miempresa.com")
	fmt.Println("  VPS+port: https://erp.miempresa.com:8443")

	var serverURL string
	for {
		serverURL = ask(reader, "URL del servidor", def("POS_SERVER_URL", ""))
		normalized, nerr := config.NormalizeServerURL(serverURL)
		if nerr != nil {
			fmt.Printf("  ⚠  %v\n", nerr)
			continue
		}
		serverURL = normalized
		probe := &config.Config{ServerURL: serverURL}
		if verr := probe.ValidateTransport(); verr != nil {
			fmt.Printf("  ⚠  %v\n", verr)
			if !confirm(reader, "  ¿Usar esta URL de todos modos?", false) {
				continue
			}
		}
		break
	}

	apiKey := ask(reader, "API Key de la sucursal", def("POS_API_KEY", ""))
	branchID := askInt(reader, "ID de sucursal (0 = que la aprenda del servidor)", atoiOr(def("POS_BRANCH_ID", ""), 0))
	branchName := ask(reader, "Nombre de sucursal (opcional)", def("POS_BRANCH_NAME", ""))

	fmt.Println()
	fmt.Println("TLS (solo si el servidor usa certificado propio):")
	caCert := ask(reader, "Ruta del CA PEM (vacío = CAs del sistema)", def("POS_TLS_CA_CERT", ""))
	insecure := confirm(reader, "¿Desactivar verificación de certificado? (solo laboratorio)", def("POS_TLS_INSECURE", "false") == "true")

	fmt.Println()
	fmt.Println("Impresora fiscal:")
	printerPort := ask(reader, "Puerto COM", def("POS_PRINTER_PORT", "COM1"))
	printerBrand := ask(reader, "Marca (epson/bematech)", def("POS_PRINTER_BRAND", "epson"))
	printerModel := ask(reader, "Modelo", def("POS_PRINTER_MODEL", "TM-2000"))
	baudRate := askInt(reader, "Baud rate", atoiOr(def("POS_BAUD_RATE", ""), 9600))
	fiscal := confirm(reader, "¿Impresora fiscal habilitada?", def("POS_FISCAL_ENABLED", "false") == "true")

	fmt.Println()
	fmt.Println("Sincronización y almacenamiento:")
	syncInterval := askInt(reader, "Intervalo de la cola (segundos)", atoiOr(def("POS_SYNC_INTERVAL", ""), 30))
	catalogInterval := askInt(reader, "Intervalo de catálogo (segundos)", atoiOr(def("POS_CATALOG_INTERVAL", ""), 900))
	dbPath := ask(reader, "Ruta de la base local", def("POS_DB_PATH", "data/pos_terminal.db"))
	logPath := ask(reader, "Ruta del log", def("POS_LOG_PATH", "data/pos.log"))

	values := map[string]string{
		"POS_TENANT":            tenant,
		"POS_TERMINAL_ID":       terminalID,
		"POS_SERVER_URL":        serverURL,
		"POS_API_KEY":           apiKey,
		"POS_BRANCH_NAME":       branchName,
		"POS_TLS_CA_CERT":       caCert,
		"POS_TLS_INSECURE":      boolStr(insecure),
		"POS_PRINTER_PORT":      printerPort,
		"POS_PRINTER_BRAND":     printerBrand,
		"POS_PRINTER_MODEL":     printerModel,
		"POS_BAUD_RATE":         strconv.Itoa(baudRate),
		"POS_FISCAL_ENABLED":    boolStr(fiscal),
		"POS_DB_PATH":           dbPath,
		"POS_LOG_PATH":          logPath,
		"POS_SYNC_INTERVAL":     strconv.Itoa(syncInterval),
		"POS_CATALOG_INTERVAL":  strconv.Itoa(catalogInterval),
		"POS_OFFLINE_ALLOWED":   def("POS_OFFLINE_ALLOWED", "true"),
		"POS_MAX_OFFLINE_SALES": def("POS_MAX_OFFLINE_SALES", "1000"),
	}
	if branchID > 0 {
		values["POS_BRANCH_ID"] = strconv.Itoa(branchID)
	}

	if err := config.UpsertEnvFile(envPath, values); err != nil {
		return fmt.Errorf("guardando %s: %w", envPath, err)
	}

	fmt.Println()
	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println("  CONFIGURACIÓN COMPLETADA")
	fmt.Println("═══════════════════════════════════════════════════")
	fmt.Println()
	fmt.Printf("  Archivo actualizado: %s\n", envPath)
	fmt.Println("  Arrancar POS: pos.exe")
	fmt.Println()
	fmt.Println("  Para cambiar la empresa de esta caja, edite POS_TENANT en ese .env")
	fmt.Println("  y reinicie el POS. La terminal ya tiene identidad propia.")
	fmt.Println()

	return nil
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

func confirm(reader *bufio.Reader, label string, defaultYes bool) bool {
	suffix := "s/N"
	if defaultYes {
		suffix = "S/n"
	}
	fmt.Printf("  %s [%s]: ", label, suffix)
	val, _ := reader.ReadString('\n')
	val = strings.ToLower(strings.TrimSpace(val))
	if val == "" {
		return defaultYes
	}
	return val == "s" || val == "si" || val == "sí" || val == "y" || val == "yes"
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func atoiOr(s string, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return fallback
}
