// ERP Go POS - Terminal de punta de venta offline-first
//
// Este binario se instala en cada caja registradora.
// Se conecta al servidor central ERPGo por gRPC para sincronizar ventas.
// Opera localmente con SQLite cuando no hay conexión.
//
// Uso:
//   pos.exe -api-key <key> -server <url> -terminal <id> [-port COM1]
//   pos.exe -config config.json
//
// Variables de entorno (alternativa a flags):
//   POS_API_KEY     - API key de la sucursal
//   POS_SERVER_URL  - URL del servidor ERPGo
//   POS_TERMINAL_ID - ID de esta caja (ej: caja-caracas-01)
//   POS_PRINTER_PORT - Puerto COM de la impresora fiscal (default: COM1)

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"erpgo-pos/config"
	"erpgo-pos/fiscal"
	grpc2 "erpgo-pos/grpc"
	sqlite2 "erpgo-pos/sqlite"
)

// POS representa la terminal de punta de venta
type POS struct {
	config    *config.Config
	db        *sqlite2.LocalDB
	sync      *grpc2.SyncWorker
	fiscal    *fiscal.FiscalWrapper
	uiServer  *http.Server
	auth      *grpc2.AuthClient
	startedAt time.Time
	mu        sync.Mutex
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Println("═══════════════════════════════════════════════════")
	log.Println("  ERP Go POS - Terminal de Punta de Venta")
	log.Println("═══════════════════════════════════════════════════")

	// Cargar configuración
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("Error cargando configuración: %v", err)
	}

	// POS_SETUP: ejecutar wizard si se pasa --setup
	setupFlag := flag.Bool("setup", false, "Ejecutar asistente de configuración")
	flag.Parse()

	if *setupFlag {
		if err := posWizard(); err != nil {
			log.Fatalf("Wizard falló: %v", err)
		}
		return
	}

	log.Printf("Terminal: %s", cfg.TerminalID)
	log.Printf("Sucursal: %s (ID: %d)", cfg.BranchName, cfg.BranchID)
	log.Printf("Servidor: %s", cfg.ServerURL)
	log.Printf("Impresora: %s (%s %s)", cfg.PrinterPort, cfg.PrinterBrand, cfg.PrinterModel)

	// Inicializar base de datos local
	dataDir := filepath.Dir(cfg.DBPath)
	os.MkdirAll(dataDir, 0755)

	db, err := sqlite2.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Error abriendo base de datos local: %v", err)
	}
	defer db.Close()
	log.Printf("Base de datos local: %s", cfg.DBPath)

	// Crear terminal POS
	pos := &POS{
		config:    cfg,
		db:        db,
		startedAt: time.Now(),
	}

	// Cliente de autenticación
	pos.auth = grpc2.NewAuthClient(cfg.ServerURL, cfg.APIKey, cfg.TerminalID)

	// Inicializar impresora fiscal (si está habilitada)
	if cfg.FiscalEnabled {
		var err error
		pos.fiscal, err = fiscal.NewFiscalWrapper(cfg.PrinterBrand, cfg.PrinterPort, cfg.BaudRate)
		if err != nil {
			log.Printf("⚠️  Error inicializando impresora fiscal: %v", err)
			log.Println("   La caja opera sin impresora fiscal. Las ventas se registrarán pero no se imprimirán comprobantes fiscales.")
		} else {
			log.Printf("🖨️  Impresora fiscal inicializada: %s (%s @ %d baud)", cfg.PrinterBrand, cfg.PrinterPort, cfg.BaudRate)
			defer pos.fiscal.Close()
		}
	} else {
		log.Println("📋 Impresora fiscal deshabilitada por configuración")
	}

	// Validar API key con el servidor central
	if client, err := grpc2.NewClient(cfg.ServerURL, cfg.APIKey, cfg.TerminalID); err != nil {
		log.Printf("⚠️  Error creando cliente: %v", err)
	} else {
		if err := pos.validateAPIKey(client); err != nil {
			log.Printf("⚠️  No se pudo validar API key: %v", err)
			log.Println("   La caja opera en modo offline hasta reconectar")
		} else {
			log.Println("✅ API key validada correctamente")
		}
		client.Close()
	}

	// Iniciar sincronización con el servidor central
	syncWorker := grpc2.NewSyncWorker(db, cfg, time.Duration(cfg.SyncInterval)*time.Second)

	// Cliente de bloques fiscales offline por caja
	if cfg.ServerURL != "" && cfg.APIKey != "" {
		fiscalBlockClient := grpc2.NewFiscalBlockClient(cfg.ServerURL, cfg.APIKey, cfg.TerminalID)
		syncWorker.SetFiscalBlockClient(fiscalBlockClient)
		// Reservar bloque inicial al arrancar
		if err := syncWorker.ReserveFiscalBlock(); err != nil {
			log.Printf("   No se pudo reservar bloque fiscal inicial: %v", err)
		}
	}
	pos.sync = syncWorker

	// Crear cliente HTTP de sincronización
	syncClient, err := grpc2.NewHTTPClient(cfg.ServerURL, cfg.APIKey, cfg.TerminalID)
	if err != nil {
		log.Printf("⚠️  Error creando cliente HTTP: %v", err)
	} else {
		log.Println("✅ Cliente HTTP de sincronización listo")
		syncWorker.SetClient(syncClient)
	}

	syncWorker.Start()
	log.Printf("🔄 Sincronización iniciada (cada %d segundos)", cfg.SyncInterval)

	// Iniciar servidor web local para la UI del POS
	pos.startUIServer()

	// Esperar señal de salida
	log.Println("═══════════════════════════════════════════════════")
	log.Println("  POS listo. Presione Ctrl+C para salir.")
	log.Println("═══════════════════════════════════════════════════")

	// Mantener el programa corriendo
	select {}
}

// loadConfig carga la configuración desde flags, variables de entorno o archivo
func loadConfig() (*config.Config, error) {
	cfg := &config.Config{}

	// Variables de entorno (tienen prioridad sobre defaults)
	if v := os.Getenv("POS_TERMINAL_ID"); v != "" {
		cfg.TerminalID = v
	}
	if v := os.Getenv("POS_API_KEY"); v != "" {
		cfg.APIKey = v
	}
	if v := os.Getenv("POS_SERVER_URL"); v != "" {
		cfg.ServerURL = v
	}
	if v := os.Getenv("POS_PRINTER_PORT"); v != "" {
		cfg.PrinterPort = v
	}
	if v := os.Getenv("POS_PRINTER_BRAND"); v != "" {
		cfg.PrinterBrand = v
	}

	// Flags de línea de comandos (tienen prioridad sobre variables de entorno)
	var configPath string
	flag.StringVar(&configPath, "config", "", "Archivo de configuración JSON")
	apiKey := flag.String("api-key", cfg.APIKey, "API key de la sucursal")
	serverURL := flag.String("server", cfg.ServerURL, "URL del servidor ERPGo")
	terminalID := flag.String("terminal", cfg.TerminalID, "ID de la caja (ej: caja-caracas-01)")
	printerPort := flag.String("port", cfg.PrinterPort, "Puerto COM de la impresora fiscal")
	flag.Parse()

	// Si hay archivo de configuración, cargarlo
	if configPath != "" {
		fileCfg, err := config.Load(configPath)
		if err == nil {
			cfg = fileCfg
		}
	}

	// Overrides desde flags
	if *apiKey != "" {
		cfg.APIKey = *apiKey
	}
	if *serverURL != "" {
		cfg.ServerURL = *serverURL
	}
	if *terminalID != "" {
		cfg.TerminalID = *terminalID
	}
	if *printerPort != "" {
		cfg.PrinterPort = *printerPort
	}

	// Defaults para valores vacíos
	if cfg.PrinterPort == "" {
		cfg.PrinterPort = "COM1"
	}
	if cfg.PrinterBrand == "" {
		cfg.PrinterBrand = "epson"
	}
	if cfg.DBPath == "" {
		cfg.DBPath = "./data/pos_terminal.db"
	}
	if cfg.SyncInterval == 0 {
		cfg.SyncInterval = 30
	}
	if cfg.BaudRate == 0 {
		cfg.BaudRate = 9600
	}

	// Validar campos requeridos
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("API key requerida. Use -api-key o variable POS_API_KEY")
	}
	if cfg.ServerURL == "" {
		return nil, fmt.Errorf("URL del servidor requerida. Use -server o variable POS_SERVER_URL")
	}
	if cfg.TerminalID == "" {
		hostname, _ := os.Hostname()
		cfg.TerminalID = fmt.Sprintf("caja-%s-%d", hostname, os.Getpid())
		log.Printf("Terminal ID auto-generado: %s", cfg.TerminalID)
	}

	return cfg, nil
}

// validateAPIKey valida la API key con el servidor central
func (p *POS) validateAPIKey(client *grpc2.Client) error {
	valid, branchInfo, err := client.ValidateAPIKey()
	if err != nil {
		return err
	}
	if !valid {
		return fmt.Errorf("API key inválida o revocada")
	}

	p.config.BranchID = branchInfo.BranchID
	p.config.BranchName = branchInfo.BranchName
	return nil
}

// startUIServer inicia el servidor web local para la UI del POS
func (p *POS) startUIServer() {
	mux := http.NewServeMux()

	// UI principal
	mux.HandleFunc("/", p.handlePOSUI)
	mux.HandleFunc("/api/auth/login", p.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", p.handleAuthLogout)
	mux.HandleFunc("/api/auth/session", p.handleAuthSession)
	mux.HandleFunc("/api/auth/supervisor", p.handleAuthSupervisor)

	// API local
	mux.HandleFunc("/api/products", p.handleProductSearch)
	mux.HandleFunc("/api/sale", p.handleSale)
	mux.HandleFunc("/api/sale/create", p.handleSaleCreate)
	mux.HandleFunc("/api/shift/open", p.handleShiftOpen)
	mux.HandleFunc("/api/shift/close", p.handleShiftClose)
	mux.HandleFunc("/api/shift/status", p.handleShiftStatus)
	mux.HandleFunc("/api/sync/now", p.handleSyncNow)
	mux.HandleFunc("/api/config", p.handleConfig)

	// API de impresora fiscal
	mux.HandleFunc("/api/printer/status", p.handlePrinterStatus)
	mux.HandleFunc("/api/printer/x-report", p.handleXReport)
	mux.HandleFunc("/api/printer/z-report", p.handleZReport)
	mux.HandleFunc("/api/printer/drawer", p.handleDrawer)

	// Encontrar puerto disponible
	port := findAvailablePort(9090)
	addr := fmt.Sprintf("localhost:%d", port)

	p.uiServer = &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	log.Printf("🖥️  UI POS disponible en: http://%s", addr)

	go func() {
		if err := p.uiServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("Error en servidor UI: %v", err)
		}
	}()
}

// handleAuthLogin procesa el login del POS.
func (p *POS) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if err := p.auth.Login(req.Username, req.Password); err != nil {
		jsonError(w, err.Error(), http.StatusUnauthorized)
		return
	}

	// Registrar evento de login
	p.db.CreateEvent(sqlite2.POSEvent{
		TerminalID: p.config.TerminalID,
		UserID:     p.auth.GetUserInfo()["user_id"].(string),
		EventType:  "login",
		EventTime:  time.Now(),
	})

	writeJSON(w, map[string]interface{}{
		"status":  "ok",
		"token":   p.auth.GetToken(),
		"user":    p.auth.GetUserInfo(),
	})
}

// handleAuthLogout procesa el logout del POS.
func (p *POS) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Registrar evento de logout
	if p.auth.IsAuthenticated() {
		p.db.CreateEvent(sqlite2.POSEvent{
			TerminalID: p.config.TerminalID,
			UserID:     p.auth.GetUserInfo()["user_id"].(string),
			EventType:  "logout",
			EventTime:  time.Now(),
		})
	}

	p.auth.Logout()
	writeJSON(w, map[string]interface{}{"status": "logged_out"})
}

// handleAuthSession valida la sesión actual.
func (p *POS) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if !p.auth.IsAuthenticated() {
		jsonError(w, "No autenticado", http.StatusUnauthorized)
		return
	}

	writeJSON(w, map[string]interface{}{
		"authenticated": true,
		"user":          p.auth.GetUserInfo(),
	})
}

// handleAuthSupervisor procesa la autorización de supervisor.
func (p *POS) handleAuthSupervisor(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		jsonError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Barcode  string `json:"barcode"`
		Username string `json:"username"`
		Password string `json:"password"`
		Reason   string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "Invalid request", http.StatusBadRequest)
		return
	}

	result, err := p.auth.AutorizaSupervisor(req.Barcode, req.Username, req.Password, "devolucion", req.Reason)
	if err != nil {
		jsonError(w, err.Error(), http.StatusUnauthorized)
		return
	}

	// Registrar autorización
	p.db.CreateSupervisorAuth(sqlite2.SupervisorAuth{
		SupervisorID: result["supervisor_id"].(string),
		AuthType:     result["auth_type"].(string),
		BarcodeUsed:  req.Barcode,
		AuthTime:     time.Now(),
	})

	writeJSON(w, result)
}

// handlePOSUI sirve la interfaz principal del POS
func (p *POS) handlePOSUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, posHTMLTemplate)
}

// handleProductSearch busca productos en la base de datos local
func (p *POS) handleProductSearch(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		jsonError(w, "query required", http.StatusBadRequest)
		return
	}

	products, err := p.db.SearchProducts(query)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, products)
}

// handleSaleCreate crea una nueva venta local
func (p *POS) handleSaleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Items    []sqlite2.SaleItem `json:"items"`
		Customer struct {
			RIF  string `json:"rif"`
			Name string `json:"name"`
		} `json:"customer"`
		Payments []sqlite2.SalePayment `json:"payments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid data", http.StatusBadRequest)
		return
	}

	// Calcular totales
	var subtotal, tax, total float64
	for _, item := range req.Items {
		itemTotal := item.Quantity * item.UnitPrice
		itemTax := itemTotal * item.TaxRate / 100
		subtotal += itemTotal
		tax += itemTax
		total += itemTotal + itemTax
	}
	for _, item := range req.Items {
		item.Total = item.Quantity * item.UnitPrice * (1 + item.TaxRate/100)
	}

	// Crear venta en SQLite local
	sale := sqlite2.Sale{
		TerminalID:    p.config.TerminalID,
		CustomerRIF:   req.Customer.RIF,
		CustomerName:  req.Customer.Name,
		Subtotal:      subtotal,
		Tax:           tax,
		Total:         total,
		Status:        "pending",
		PaymentMethod: "cash",
	}

	localID, err := p.db.CreateSale(sale, req.Items, req.Payments)
	if err != nil {
		jsonError(w, "error creando venta: "+err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("✅ Venta #%d registrada localmente (%.2f)", localID, total)

	// Imprimir factura fiscal (no bloquea el registro de la venta)
	var fiscalNumber string
	if p.fiscal != nil {
		fiscalItems := make([]fiscal.SaleItem, len(req.Items))
		for i, item := range req.Items {
			fiscalItems[i] = fiscal.SaleItem{
				Description: item.Description,
				Quantity:    item.Quantity,
				UnitPrice:   item.UnitPrice,
				TaxType:     fiscal.TaxRateToType(item.TaxRate),
			}
		}
		fiscalPayments := make([]fiscal.SalePayment, len(req.Payments))
		for i, payment := range req.Payments {
			fiscalPayments[i] = fiscal.SalePayment{
				Method: payment.Method,
				Amount: payment.Amount,
			}
		}

		fiscalNumber, err = p.fiscal.PrintInvoice(fiscalItems, fiscalPayments, req.Customer.RIF, req.Customer.Name)
		if err != nil {
			log.Printf("⚠️  Error imprimiendo factura fiscal: %v", err)
			log.Println("   La venta se registró correctamente. Podrá reimprimir la factura más tarde.")
			// Guardar error de impresión para reintento posterior
			_ = p.db.MarkSaleRetry(localID, 0, "error impresión fiscal: "+err.Error())
		} else {
			log.Printf("✅ Factura fiscal #%s impresa para venta #%d", fiscalNumber, localID)
			// Actualizar número fiscal en la venta
			_ = p.db.UpdateFiscalNumber(localID, fiscalNumber)
		}
	} else {
		log.Println("📋 Impresora fiscal no disponible. Venta registrada sin comprobante fiscal.")
	}

	// Intentar sincronizar inmediatamente
	go func() {
		time.Sleep(100 * time.Millisecond)
		p.sync.SyncNow()
	}()

	response := map[string]interface{}{
		"status":        "created",
		"local_id":      localID,
		"total":         total,
		"fiscal_number": fiscalNumber,
		"message":       "Venta registrada. Sincronización en progreso.",
	}

	if fiscalNumber == "" && p.fiscal != nil {
		response["warning"] = "Error en impresora fiscal. Venta registrada, factura pendiente de reimpresión."
	}

	writeJSON(w, response)
}

// handleSale lista ventas del día
func (p *POS) handleSale(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}

	sales, err := p.db.GetSalesByDate(date)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, sales)
}

// handleStatus devuelve el estado del POS
func (p *POS) handleStatus(w http.ResponseWriter, r *http.Request) {
	count, total, _ := p.db.GetSalesSummary(time.Now().Format("2006-01-02"))
	pending, _ := p.db.GetPendingSales()

	printerStatus := "disabled"
	if p.config.FiscalEnabled {
		if p.fiscal != nil {
			printerStatus = "ready"
		} else {
			printerStatus = "error"
		}
	}

	writeJSON(w, map[string]interface{}{
		"terminal_id":    p.config.TerminalID,
		"branch_id":      p.config.BranchID,
		"branch_name":    p.config.BranchName,
		"server":         p.config.ServerURL,
		"printer_port":   p.config.PrinterPort,
		"printer_status": printerStatus,
		"started_at":     p.startedAt.Format(time.RFC3339),
		"uptime":         time.Since(p.startedAt).String(),
		"sales_today":    count,
		"total_today":    total,
		"pending_sync":   len(pending),
	})
}

// handleSyncNow fuerza sincronización inmediata
func (p *POS) handleSyncNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	go p.sync.SyncNow()
	writeJSON(w, map[string]string{"status": "sync_started"})
}

// handleShiftOpen abre turno local y sincroniza con ERPGo.
func (p *POS) handleShiftOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		UserID         string  `json:"user_id"`
		UserName       string  `json:"user_name"`
		OpeningAmount  float64 `json:"opening_amount"`
		OpeningAmountUSD float64 `json:"opening_amount_usd"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}

	// Abrir turno local
	turnID, err := p.db.OpenTurn(req.UserID, req.UserName, req.OpeningAmount)
	if err != nil {
		jsonError(w, err.Error(), http.StatusConflict)
		return
	}

	// Sincronizar apertura con ERPGo en background
	go func() {
		if p.sync != nil {
			if client, ok := p.sync.GetClient(); ok {
				if remoteID, err := client.ShiftOpen(p.config.TerminalID, req.OpeningAmount, req.OpeningAmountUSD); err != nil {
					log.Printf("⚠️  Error sincronizando apertura de turno: %v", err)
				} else {
					log.Printf("✅ Turno abierto en ERPGo (remote_id: %s)", remoteID)
				}
			}
		}
	}()

	writeJSON(w, map[string]interface{}{
		"status":  "opened",
		"turn_id": turnID,
		"message": "Turno abierto localmente. Sincronización con ERPGo en progreso.",
	})
}

// handleShiftClose cierra turno local y sincroniza con ERPGo.
func (p *POS) handleShiftClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TurnID             int64   `json:"turn_id"`
		DeclaredCash       float64 `json:"declared_cash"`
		DeclaredCard       float64 `json:"declared_card"`
		CloseNote          string  `json:"close_note"`
		ClosureType        string  `json:"closure_type"`
		SupervisorID       string  `json:"supervisor_id"`
		SupervisorCode     string  `json:"supervisor_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}

	// Cerrar turno local
	if err := p.db.CloseTurn(req.TurnID, req.DeclaredCash, req.DeclaredCard, req.CloseNote); err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Sincronizar cierre con ERPGo en background
	expectedBalance := req.DeclaredCash + req.DeclaredCard
	go func() {
		if p.sync != nil {
			if client, ok := p.sync.GetClient(); ok {
				if _, err := client.ShiftClose(
					p.config.TerminalID,
					expectedBalance,
					0,
					req.CloseNote,
					req.ClosureType,
					req.SupervisorID,
					req.SupervisorCode,
				); err != nil {
					log.Printf("⚠️  Error sincronizando cierre de turno: %v", err)
				}
			}
		}
	}()

	writeJSON(w, map[string]interface{}{
		"status":  "closed",
		"turn_id": req.TurnID,
		"message": "Turno cerrado localmente. Sincronización con ERPGo en progreso.",
	})
}

// handleShiftStatus consulta estado del turno.
func (p *POS) handleShiftStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	localTurn, err := p.db.GetActiveTurn()
	if err != nil {
		writeJSON(w, map[string]interface{}{
			"status":  "no_turn",
			"message": "No hay turno abierto localmente",
		})
		return
	}

	// Consultar estado en ERPGo
	var remoteStatus map[string]interface{}
	if p.sync != nil {
		if client, ok := p.sync.GetClient(); ok {
			if status, err := client.ShiftStatus(p.config.TerminalID); err == nil {
				remoteStatus = status
			}
		}
	}

	writeJSON(w, map[string]interface{}{
		"status":        "active",
		"local_turn":    localTurn,
		"remote_status": remoteStatus,
	})
}

// handleConfig devuelve la configuración actual
func (p *POS) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, p.config)
}

// handlePrinterStatus devuelve el estado de la impresora fiscal
func (p *POS) handlePrinterStatus(w http.ResponseWriter, r *http.Request) {
	if p.fiscal == nil {
		jsonError(w, "impresora fiscal no disponible", http.StatusServiceUnavailable)
		return
	}

	status, err := p.fiscal.GetStatus()
	if err != nil {
		jsonError(w, "error obteniendo estado: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, status)
}

// handleXReport imprime un reporte X (lectura sin contador)
func (p *POS) handleXReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if p.fiscal == nil {
		jsonError(w, "impresora fiscal no disponible", http.StatusServiceUnavailable)
		return
	}

	result, err := p.fiscal.PrintXReport()
	if err != nil {
		jsonError(w, "error imprimiendo reporte X: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "printed", "result": result})
}

// handleZReport imprime un reporte Z (cierre diario)
func (p *POS) handleZReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if p.fiscal == nil {
		jsonError(w, "impresora fiscal no disponible", http.StatusServiceUnavailable)
		return
	}

	result, err := p.fiscal.PrintZReport()
	if err != nil {
		jsonError(w, "error imprimiendo reporte Z: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "printed", "result": result})
}

// handleDrawer abre el cajón de dinero
func (p *POS) handleDrawer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if p.fiscal == nil {
		jsonError(w, "impresora fiscal no disponible", http.StatusServiceUnavailable)
		return
	}

	if err := p.fiscal.OpenDrawer(); err != nil {
		jsonError(w, "error abriendo cajón: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"status": "drawer_opened"})
}

// findAvailablePort encuentra un puerto disponible desde startPort
func findAvailablePort(startPort int) int {
	for port := startPort; port < startPort+100; port++ {
		l, err := net.Listen("tcp", fmt.Sprintf("localhost:%d", port))
		if err == nil {
			l.Close()
			return port
		}
	}
	return startPort
}

// writeJSON escribe una respuesta JSON
func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// jsonError escribe un error JSON
func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// posHTMLTemplate es la interfaz principal del POS
const posHTMLTemplate = `<!DOCTYPE html>
<html lang="es">
<head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>ERP Go POS</title>
    <style>
        *, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; }
        :root {
                    --bg: #0d1117;
                    --surface: #161b22;
                    --border: #30363d;
                    --text: #e6edf3;
                    --text-muted: #8b949e;
                    --accent: #3b82f6;
                    --accent-hover: #2563eb;
                    --success: #22c55e;
                    --danger: #ef4444;
                    --warning: #f59e0b;
                    --radius: 0px;
                    --shadow: none;
                }
        body {
            font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif;
            background: var(--bg);
            color: var(--text);
            font-size: 14px;
            line-height: 1.5;
        }

        /* --- Login Screen --- */
        .login-screen {
            display: flex;
            align-items: center;
            justify-content: center;
            min-height: 100vh;
            background: linear-gradient(135deg, #1a202c 0%, #2d3748 100%);
        }
        .login-box {
            background: var(--surface);
            padding: 40px;
            border-radius: var(--radius);
            box-shadow: 0 10px 40px rgba(0,0,0,0.3);
            width: 100%;
            max-width: 380px;
        }
        .login-box h1 {
            font-size: 20px;
            font-weight: 600;
            text-align: center;
            margin-bottom: 8px;
            color: var(--text);
        }
        .login-box .subtitle {
            text-align: center;
            color: var(--text-muted);
            font-size: 13px;
            margin-bottom: 28px;
        }
        .login-box .field { margin-bottom: 16px; }
        .login-box label {
            display: block;
            font-size: 12px;
            font-weight: 500;
            color: var(--text-muted);
            margin-bottom: 4px;
            text-transform: uppercase;
            letter-spacing: 0.5px;
        }
        .login-box input {
            width: 100%;
            padding: 10px 12px;
            border: 1px solid var(--border);
            border-radius: var(--radius);
            font-size: 14px;
            color: var(--text);
            background: var(--surface);
            transition: border-color 0.15s;
        }
        .login-box input:focus {
            outline: none;
            border-color: var(--accent);
            box-shadow: 0 0 0 3px rgba(43,108,176,0.15);
        }
        .login-box .btn-login {
            width: 100%;
            padding: 12px;
            background: var(--accent);
            color: white;
            border: none;
            border-radius: var(--radius);
            font-size: 14px;
            font-weight: 600;
            cursor: pointer;
            margin-top: 8px;
            transition: background 0.15s;
        }
        .login-box .btn-login:hover { background: var(--accent-hover); }
        .login-box .btn-login:disabled { opacity: 0.6; cursor: not-allowed; }
        .login-error {
            background: #fff5f5;
            border: 1px solid #feb2b2;
            color: var(--danger);
            padding: 10px 12px;
            border-radius: var(--radius);
            font-size: 13px;
            margin-bottom: 16px;
            display: none;
        }

        /* --- POS Layout --- */
        .pos-header {
            background: var(--surface);
            border-bottom: 1px solid var(--border);
            padding: 12px 24px;
            display: flex;
            justify-content: space-between;
            align-items: center;
            box-shadow: var(--shadow);
        }
        .pos-header .brand {
            font-size: 16px;
            font-weight: 600;
            color: var(--text);
            letter-spacing: -0.3px;
        }
        .pos-header .user-info {
            display: flex;
            align-items: center;
            gap: 16px;
            font-size: 13px;
            color: var(--text-muted);
        }
        .pos-header .user-info .name {
            font-weight: 500;
            color: var(--text);
        }
        .pos-header .badge {
            display: inline-block;
            padding: 2px 8px;
            border-radius: 3px;
            font-size: 11px;
            font-weight: 600;
            text-transform: uppercase;
            letter-spacing: 0.5px;
        }
        .badge-cajero { background: #e6fffa; color: #234e52; }
        .badge-supervisor { background: #fefcbf; color: #744210; }
        .badge-admin { background: #e9d8fd; color: #553c9a; }

        .pos-container {
            display: grid;
            grid-template-columns: 1fr 340px;
            gap: 0;
            height: calc(100vh - 53px);
        }

        /* --- Products Panel --- */
        .products-panel {
            padding: 20px;
            overflow-y: auto;
            background: var(--bg);
        }
        .search-wrap { position: relative; margin-bottom: 16px; }
        .search-input {
            width: 100%;
            padding: 10px 12px 10px 36px;
            border: 1px solid var(--border);
            border-radius: var(--radius);
            font-size: 14px;
            background: var(--surface);
            color: var(--text);
        }
        .search-input:focus {
            outline: none;
            border-color: var(--accent);
            box-shadow: 0 0 0 3px rgba(43,108,176,0.1);
        }
        .search-icon {
            position: absolute;
            left: 12px;
            top: 50%;
            transform: translateY(-50%);
            color: var(--text-muted);
            font-size: 14px;
        }
        .product-grid {
            display: grid;
            grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
            gap: 12px;
        }
        .product-card {
            background: var(--surface);
            border: 1px solid var(--border);
            border-radius: var(--radius);
            padding: 14px;
            cursor: pointer;
            transition: border-color 0.15s, box-shadow 0.15s;
        }
        .product-card:hover {
            border-color: var(--accent);
            box-shadow: 0 2px 8px rgba(0,0,0,0.08);
        }
        .product-card .p-name {
            font-weight: 500;
            font-size: 13px;
            margin-bottom: 4px;
            color: var(--text);
        }
        .product-card .p-code {
            font-size: 11px;
            color: var(--text-muted);
            margin-bottom: 8px;
        }
        .product-card .p-price {
            font-size: 16px;
            font-weight: 600;
            color: var(--success);
        }
        .empty-state {
            text-align: center;
            padding: 60px 20px;
            color: var(--text-muted);
            font-size: 14px;
        }

        /* --- Cart Panel --- */
        .cart-panel {
            background: var(--surface);
            border-left: 1px solid var(--border);
            display: flex;
            flex-direction: column;
        }
        .cart-header {
            padding: 16px 20px;
            border-bottom: 1px solid var(--border);
            font-weight: 600;
            font-size: 14px;
        }
        .cart-items {
            flex: 1;
            overflow-y: auto;
            padding: 0 20px;
        }
        .cart-item {
            display: flex;
            justify-content: space-between;
            align-items: center;
            padding: 10px 0;
            border-bottom: 1px solid #f7fafc;
            font-size: 13px;
        }
        .cart-item .item-info { flex: 1; }
        .cart-item .item-name { font-weight: 500; color: var(--text); }
        .cart-item .item-qty { color: var(--text-muted); font-size: 12px; }
        .cart-item .item-price { font-weight: 600; color: var(--text); }
        .cart-item .item-remove {
            color: var(--danger);
            cursor: pointer;
            font-size: 16px;
            padding: 4px 8px;
            border-radius: 3px;
        }
        .cart-item .item-remove:hover { background: #fff5f5; }

        .cart-footer {
            padding: 16px 20px;
            border-top: 1px solid var(--border);
        }
        .cart-total {
            display: flex;
            justify-content: space-between;
            align-items: baseline;
            margin-bottom: 12px;
        }
        .cart-total .label { font-size: 13px; color: var(--text-muted); }
        .cart-total .amount { font-size: 22px; font-weight: 700; color: var(--text); }

        .btn {
            display: block;
            width: 100%;
            padding: 12px;
            border: none;
            border-radius: var(--radius);
            font-size: 14px;
            font-weight: 600;
            cursor: pointer;
            margin-bottom: 8px;
            transition: background 0.15s, opacity 0.15s;
        }
        .btn:disabled { opacity: 0.5; cursor: not-allowed; }
        .btn-primary { background: var(--accent); color: white; }
        .btn-primary:hover:not(:disabled) { background: var(--accent-hover); }
        .btn-success { background: var(--success); color: white; }
        .btn-success:hover:not(:disabled) { background: #276749; }
        .btn-danger { background: var(--danger); color: white; }
        .btn-danger:hover:not(:disabled) { background: #9b2c2c; }
        .btn-ghost {
            background: transparent;
            color: var(--text-muted);
            border: 1px solid var(--border);
        }
        .btn-ghost:hover:not(:disabled) { background: #f7fafc; }

        /* --- Modal --- */
        .modal-overlay {
            position: fixed;
            inset: 0;
            background: rgba(0,0,0,0.4);
            display: flex;
            align-items: center;
            justify-content: center;
            z-index: 100;
        }
        .modal {
            background: var(--surface);
            border-radius: var(--radius);
            padding: 28px;
            width: 100%;
            max-width: 400px;
            box-shadow: 0 20px 60px rgba(0,0,0,0.2);
        }
        .modal h3 { font-size: 16px; font-weight: 600; margin-bottom: 4px; }
        .modal .modal-desc {
            font-size: 13px;
            color: var(--text-muted);
            margin-bottom: 20px;
        }
        .modal .field { margin-bottom: 14px; }
        .modal label {
            display: block;
            font-size: 12px;
            font-weight: 500;
            color: var(--text-muted);
            margin-bottom: 4px;
        }
        .modal input {
            width: 100%;
            padding: 10px 12px;
            border: 1px solid var(--border);
            border-radius: var(--radius);
            font-size: 14px;
        }
        .modal input:focus { outline: none; border-color: var(--accent); }
        .modal .btn-row {
            display: flex;
            gap: 8px;
            margin-top: 20px;
        }
        .modal .btn-row .btn { flex: 1; margin-bottom: 0; }

        /* --- Toast --- */
        .toast-container {
            position: fixed;
            top: 16px;
            right: 16px;
            z-index: 200;
            display: flex;
            flex-direction: column;
            gap: 8px;
        }
        .toast {
            padding: 10px 16px;
            border-radius: var(--radius);
            font-size: 13px;
            font-weight: 500;
            color: white;
            box-shadow: 0 4px 12px rgba(0,0,0,0.15);
            animation: slideIn 0.2s ease;
        }
        .toast-success { background: var(--success); }
        .toast-error { background: var(--danger); }
        .toast-info { background: var(--accent); }
        .toast-warning { background: var(--warning); }
        @keyframes slideIn {
            from { transform: translateX(100%); opacity: 0; }
            to { transform: translateX(0); opacity: 1; }
        }

        .toolbar {
            display: flex;
            gap: 8px;
            margin-bottom: 16px;
        }
        .toolbar .btn { flex: 1; margin-bottom: 0; font-size: 12px; padding: 8px; }
    </style>
</head>
<body>

<!-- LOGIN SCREEN -->
<div id="loginScreen" class="login-screen">
    <div class="login-box">
        <h1>ERP Go POS</h1>
        <p class="subtitle">Terminal de Punto de Venta</p>
        <div id="loginError" class="login-error"></div>
        <div class="field">
            <label>Usuario</label>
            <input type="text" id="loginUsername" placeholder="Ingrese su usuario" autocomplete="username">
        </div>
        <div class="field">
            <label>Contraseña</label>
            <input type="password" id="loginPassword" placeholder="Ingrese su contraseña" autocomplete="current-password">
        </div>
        <button class="btn-login" id="btnLogin" onclick="doLogin()">Iniciar Sesión</button>
    </div>
</div>

<!-- POS INTERFACE -->
<div id="posInterface" style="display: none;">
    <div class="pos-header">
        <div class="brand">ERP Go POS</div>
        <div class="user-info">
            <span id="headerTerminal" style="color: var(--text-muted); font-size: 12px;"></span>
            <span class="name" id="headerName"></span>
            <span class="badge" id="headerLevel"></span>
            <span style="cursor: pointer; color: var(--danger); font-size: 12px;" onclick="doLogout()">Cerrar Sesión</span>
        </div>
    </div>
    <div class="pos-container">
        <div class="products-panel">
            <div class="search-wrap">
                <span class="search-icon">&#x1F50D;</span>
                <input type="text" class="search-input" id="search" placeholder="Buscar producto por codigo, nombre o barcode..." autofocus>
            </div>
            <div class="toolbar">
                <button class="btn btn-ghost" onclick="printXReport()">Reporte X</button>
                <button class="btn btn-ghost" onclick="printZReport()">Reporte Z</button>
                <button class="btn btn-ghost" onclick="openDrawer()">Abrir Cajon</button>
                <button class="btn btn-ghost" onclick="openShiftModal()">Abrir Turno</button>
                <button class="btn btn-ghost" onclick="closeShiftModal()">Cerrar Turno</button>
            </div>
            <div id="products">
                <div class="empty-state">Escriba para buscar productos</div>
            </div>
        </div>
        <div class="cart-panel">
            <div class="cart-header">Carrito</div>
            <div class="cart-items" id="cart">
                <div class="empty-state" style="padding: 30px;">Carrito vacio</div>
            </div>
            <div class="cart-footer">
                <div class="cart-total">
                    <span class="label">Total</span>
                    <span class="amount" id="total">$0.00</span>
                </div>
                <button class="btn btn-success" id="btnCharge" disabled onclick="checkout()">Cobrar</button>
                <button class="btn btn-ghost" onclick="clearCart()">Limpiar Carrito</button>
            </div>
        </div>
    </div>
</div>

<!-- SHIFT MODAL -->
<div id="shiftModal" class="modal-overlay" style="display: none;">
    <div class="modal">
        <h3 id="shiftModalTitle">Abrir Turno de Caja</h3>
        <p class="modal-desc">Declare el saldo inicial en ambas monedas para iniciar el turno.</p>
        <div class="field">
            <label>Saldo inicial Bs (VES)</label>
            <input type="number" id="shiftBalanceVES" placeholder="0.00" step="0.01">
        </div>
        <div class="field">
            <label>Saldo inicial USD ($)</label>
            <input type="number" id="shiftBalanceUSD" placeholder="0.00" step="0.01">
        </div>
        <div class="field">
            <label>Tipo de apertura</label>
            <select id="shiftPurpose">
                <option value="nuevo">Nuevo turno</option>
                <option value="continuacion">Continuación (hereda saldo anterior)</option>
                <option value="cambios">Solo cambios</option>
            </select>
        </div>
        <div class="btn-row">
            <button class="btn btn-ghost" onclick="closeShiftModal()">Cancelar</button>
            <button class="btn btn-primary" onclick="submitShift()">Abrir Turno</button>
        </div>
    </div>
</div>

<!-- SUPERVISOR MODAL -->
<div id="supervisorModal" class="modal-overlay" style="display: none;">
    <div class="modal">
            <h3>Autorizacion Supervisor</h3>
            <p class="modal-desc" id="supervisorMsg">Se requiere autorizacion de supervisor para esta accion.</p>
            <div class="field">
                <label>Codigo de barras del carnet</label>
                <input type="text" id="supBarcode" placeholder="Escanee o digite el codigo">
            </div>
            <div style="text-align:center;font-size:11px;color:var(--text-muted);margin:6px 0;">— o —</div>
            <div class="field">
                <label>Usuario supervisor</label>
                <input type="text" id="supUsername" placeholder="Usuario">
            </div>
            <div class="field">
                <label>Contrasena</label>
                <input type="password" id="supPassword" placeholder="Contrasena">
            </div>
            <div class="field">
                <label>Motivo</label>
                <input type="text" id="supReason" placeholder="Razon de la devolucion">
            </div>
            <div class="btn-row">
                <button class="btn btn-ghost" onclick="closeSupervisorModal()">Cancelar</button>
                <button class="btn btn-primary" onclick="submitSupervisorAuth()">Autorizar</button>
            </div>
        </div>
</div>

<div class="toast-container" id="toasts"></div>

<script>
let cart = [];
let products = [];
let currentUser = null;
let pendingAction = null;

// --- Login ---
async function doLogin() {
    const username = document.getElementById('loginUsername').value.trim();
    const password = document.getElementById('loginPassword').value;
    const btn = document.getElementById('btnLogin');
    const errEl = document.getElementById('loginError');

    if (!username || !password) {
        errEl.textContent = 'Complete todos los campos';
        errEl.style.display = 'block';
        return;
    }

    btn.disabled = true;
    btn.textContent = 'Verificando...';
    errEl.style.display = 'none';

            const res = await fetch('/api/auth/login', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ username, password })
        });
        const data = await res.json();
        if (res.ok && data.token) {
                    localStorage.setItem('pos_token', data.token);
                    localStorage.setItem('pos_user', JSON.stringify(data));
                    localStorage.setItem('pos_user_id', data.user_id);
                    localStorage.setItem('pos_terminal', data.terminal_id || 'caja-01');
                    currentUser = data;
                    showPOS();
                } else
            errEl.textContent = data.error || 'Error de autenticacion';
            errEl.style.display = 'block';
        }
    } catch (err) {
        errEl.textContent = 'Error de conexion con el servidor';
        errEl.style.display = 'block';
    }
    btn.disabled = false;
    btn.textContent = 'Iniciar Sesion';
}

async function doLogout() {
    const token = localStorage.getItem('pos_token') || '';
    await fetch('/api/auth/logout', { method: 'POST', headers: { 'X-POS-Token': token } });
    localStorage.removeItem('pos_token');
    localStorage.removeItem('pos_user');
    currentUser = null;
    cart = [];
    document.getElementById('posInterface').style.display = 'none';
    document.getElementById('loginScreen').style.display = 'flex';
    document.getElementById('loginUsername').value = '';
    document.getElementById('loginPassword').value = '';
}

function showPOS() {
    document.getElementById('loginScreen').style.display = 'none';
    document.getElementById('posInterface').style.display = 'block';
    document.getElementById('headerName').textContent = currentUser.fullname || currentUser.username;
    const levelBadge = document.getElementById('headerLevel');
    levelBadge.textContent = currentUser.level;
    levelBadge.className = 'badge badge-' + (currentUser.level || 'cajero');
    fetch('/api/status').then(r => r.json()).then(data => {
        document.getElementById('headerTerminal').textContent = (data.terminal_id || '') + (data.branch_name ? ' | ' + data.branch_name : '');
    });
}

// --- Products ---
document.getElementById('search').addEventListener('input', debounce(async (e) => {
    const q = e.target.value.trim();
    if (q.length < 2) {
        document.getElementById('products').innerHTML = '<div class="empty-state">Escriba para buscar productos</div>';
        return;
    }
    const token = localStorage.getItem('pos_token') || '';
    const res = await fetch('/api/pos/catalog?q=' + encodeURIComponent(q), { headers: { 'X-POS-Token': token } });
    products = await res.json();
    renderProducts();
}, 300));

function renderProducts() {
    const el = document.getElementById('products');
    if (!products.length) {
        el.innerHTML = '<div class="empty-state">Sin resultados</div>';
        return;
    }
    el.className = 'product-grid';
    el.innerHTML = products.map(p =>
        '<div class="product-card" onclick="addProduct(\'' + p.code + '\')">' +
        '<div class="p-name">' + p.name + '</div>' +
        '<div class="p-code">' + p.code + '</div>' +
        '<div class="p-price">$' + p.price.toFixed(2) + '</div></div>'
    ).join('');
}

function addProduct(code) {
    const p = products.find(x => x.code === code);
    if (!p) return;
    const existing = cart.find(x => x.code === code);
    if (existing) { existing.qty++; }
    else { cart.push({ code: p.code, name: p.name, price: p.price, tax_rate: p.tax_rate || 0, qty: 1 }); }
    renderCart();
}

function removeFromCart(index) {
    const level = currentUser.level || 'cajero';
    if (level === 'cajero') {
        pendingAction = { type: 'remove', index: index };
        showSupervisorModal('Se requiere autorizacion de supervisor para eliminar un producto del carrito.');
        return;
    }
    cart.splice(index, 1);
    renderCart();
}

function renderCart() {
    const el = document.getElementById('cart');
    if (!cart.length) {
        el.innerHTML = '<div class="empty-state" style="padding: 30px;">Carrito vacio</div>';
        document.getElementById('btnCharge').disabled = true;
        document.getElementById('total').textContent = '$0.00';
        return;
    }
    let total = 0;
    el.innerHTML = cart.map((item, i) => {
        const itemTotal = item.qty * item.price * (1 + item.tax_rate / 100);
        total += itemTotal;
        return '<div class="cart-item">' +
            '<div class="item-info">' +
            '<div class="item-name">' + item.name + '</div>' +
            '<div class="item-qty">Cant: ' + item.qty + ' x $' + item.price.toFixed(2) + '</div>' +
            '</div>' +
            '<div style="display: flex; align-items: center; gap: 12px;">' +
            '<span class="item-price">$' + itemTotal.toFixed(2) + '</span>' +
            '<span class="item-remove" onclick="removeFromCart(' + i + ')">&times;</span>' +
            '</div></div>';
    }).join('');
    document.getElementById('total').textContent = '$' + total.toFixed(2);
    document.getElementById('btnCharge').disabled = false;
}

async function checkout() {
    if (!cart.length) return;
    const btn = document.getElementById('btnCharge');
    btn.disabled = true;
    btn.textContent = 'Procesando...';

    const subtotal = cart.reduce((s, i) => s + i.qty * i.price, 0);
    const totalTax = cart.reduce((s, i) => s + i.qty * i.price * (i.vat_rate || 16) / 100, 0);
    const total = subtotal + totalTax;

            const token = localStorage.getItem('pos_token') || '';
        const res = await fetch('/api/pos/checkout', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-POS-Token': token },
            body: JSON.stringify({
                items: cart.map(i => ({ product_id: i.code, quantity: i.qty })),
                payments: [{ method: 'cash', amount: total }],
                customer_rif: '',
                customer_name: '',
                notes: '',
                use_cash_session: true,
                terminal_id: localStorage.getItem('pos_terminal') || 'caja-01'
            })
        });
        const data = await res.json();
        if (data.invoice_id) {
            showToast('Factura #' + data.invoice_id + ' registrada. Total: $' + data.total.toFixed(2), 'success');
            clearCart();
        } else {
            showToast(data.error || 'Error desconocido', 'error');
        }
    } catch (err) {
        showToast('Error de conexion', 'error');
    }
    btn.disabled = false;
    btn.textContent = 'Cobrar';
}

function clearCart() { cart = []; renderCart(); }

// --- Shift Modal ---
function openShiftModal() {
    document.getElementById('shiftModalTitle').textContent = 'Abrir Turno de Caja';
    document.getElementById('shiftBalanceVES').value = '';
    document.getElementById('shiftBalanceUSD').value = '';
    document.getElementById('shiftPurpose').value = 'nuevo';
    document.getElementById('shiftModal').classList.add('active');
}

function closeShiftModal() {
    document.getElementById('shiftModal').classList.remove('active');
}

async function submitShift() {
    const balance = parseFloat(document.getElementById('shiftBalance').value) || 0;
    const token = localStorage.getItem('pos_token') || '';
    const terminal_id = localStorage.getItem('pos_terminal') || 'caja-01';
    
            const res = await fetch('/api/pos/shift/open', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-POS-Token': token },
            body: JSON.stringify({ opening_balance: balance, terminal_id: terminal_id })
        });
        const data = await res.json();
        if (data.opened) {
            alert('Turno abierto correctamente');
            closeShiftModal();
        } else {
            alert('Error: ' + (data.error || 'No se pudo abrir el turno'));
        }
    } catch (e) {
        alert('Error de conexión: ' + e.message);
    }
}

function closeShiftModalUI() {
    document.getElementById('shiftModalTitle').textContent = 'Cerrar Turno de Caja';
    document.getElementById('shiftBalanceVES').value = '';
    document.getElementById('shiftBalanceUSD').value = '';
    document.getElementById('shiftModal').classList.add('active');
    document.querySelector('#shiftModal .btn-primary').textContent = 'Cerrar Turno';
    document.querySelector('#shiftModal .btn-primary').onclick = submitCloseShift;
}

async function submitCloseShift() {
    const balance = parseFloat(document.getElementById('shiftBalance').value) || 0;
    const token = localStorage.getItem('pos_token') || '';
    const terminal_id = localStorage.getItem('pos_terminal') || 'caja-01';
    
            const res = await fetch('/api/pos/shift/close', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-POS-Token': token },
            body: JSON.stringify({ expected_balance: balance, terminal_id: terminal_id })
        });
        const data = await res.json();
        if (data.closed) {
            alert('Turno cerrado correctamente');
            closeShiftModal();
        } else {
            alert('Error: ' + (data.error || 'No se pudo cerrar el turno'));
        }
    } catch (e) {
        alert('Error de conexión: ' + e.message);
    }
}

// --- Supervisor Modal ---
function showSupervisorModal(msg) {
    document.getElementById('supervisorMsg').textContent = msg;
    document.getElementById('supBarcode').value = '';
    document.getElementById('supReason').value = '';
    document.getElementById('supervisorModal').style.display = 'flex';
    document.getElementById('supBarcode').focus();
}

function closeSupervisorModal() {
    document.getElementById('supervisorModal').style.display = 'none';
    pendingAction = null;
}

async function submitSupervisorAuth() {
    const barcode = document.getElementById('supBarcode').value.trim();
    const username = document.getElementById('supUsername').value.trim();
    const password = document.getElementById('supPassword').value.trim();
    const reason = document.getElementById('supReason').value.trim();

    if (!barcode && !username) { showToast('Codigo o usuario requerido', 'error'); return; }

    const body = { auth_type: 'devolucion', reason: reason };
    if (barcode) { body.barcode = barcode; }
    if (username) {
        body.username = username;
        body.password = password;
    }

            const token = localStorage.getItem('pos_token') || '';
        const res = await fetch('/api/auth/supervisor', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', 'X-POS-Token': token },
            body: JSON.stringify(body)
        });
        const data = await res.json();
        if (data.authorized) {
            showToast('Autorizado por: ' + data.supervisor_name, 'success');
            closeSupervisorModal();
            if (pendingAction && pendingAction.type === 'remove') {
                cart.splice(pendingAction.index, 1);
                renderCart();
            }
            pendingAction = null;
        } else {
            showToast(data.error || 'Autorizacion denegada', 'error');
        }
    } catch (err) {
        showToast('Error de conexion', 'error');
    }
}

// --- Printer ---
async function printXReport() {
            const res = await fetch('/api/printer/x-report', { method: 'POST' });
        const data = await res.json();
        showToast(data.status === 'printed' ? 'Reporte X impreso' : (data.error || 'Error'), data.status === 'printed' ? 'success' : 'error');
    } catch (e) { showToast('Error', 'error'); }
}

async function printZReport() {
            const res = await fetch('/api/printer/z-report', { method: 'POST' });
        const data = await res.json();
        showToast(data.status === 'printed' ? 'Reporte Z impreso' : (data.error || 'Error'), data.status === 'printed' ? 'success' : 'error');
    } catch (e) { showToast('Error', 'error'); }
}

async function openDrawer() {
            const res = await fetch('/api/printer/drawer', { method: 'POST' });
        const data = await res.json();
        showToast(data.status === 'drawer_opened' ? 'Cajon abierto' : (data.error || 'Error'), data.status === 'drawer_opened' ? 'success' : 'error');
    } catch (e) { showToast('Error', 'error'); }
}

// --- Toast ---
function showToast(text, type) {
    const el = document.getElementById('toasts');
    const toast = document.createElement('div');
    toast.className = 'toast toast-' + type;
    toast.textContent = text;
    el.appendChild(toast);
    setTimeout(() => toast.remove(), 4000);
}

// --- Helpers ---
function debounce(fn, ms) {
    let timer;
    return (...args) => { clearTimeout(timer); timer = setTimeout(() => fn(...args), ms); };
}

// Enter key for login
document.getElementById('loginPassword').addEventListener('keydown', (e) => { if (e.key === 'Enter') doLogin(); });
document.getElementById('loginUsername').addEventListener('keydown', (e) => { if (e.key === 'Enter') document.getElementById('loginPassword').focus(); });
</script>
</body>
</html>`
