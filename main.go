// ERP Go POS — terminal de punto de venta offline-first.
//
// La caja vende contra SQLite local y sube la cola a ERPGo cuando hay red.
// La configuración vive en el .env de la estación (ver config/env.go):
//
//	POS_TENANT        empresa de ERPGo que usa esta caja
//	POS_TERMINAL_ID   identidad única de la estación (se genera si falta)
//	POS_SERVER_URL    https://erp.empresa.com o http://192.168.1.10:8080
//	POS_API_KEY       API key de la sucursal
//
// Uso:
//
//	pos.exe -setup            asistente de configuración
//	pos.exe                   arranca con el .env
//	pos.exe -server URL ...   sobrescribe valores del .env para esta ejecución
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"erpgo-pos/config"
	"erpgo-pos/fiscal"
	grpc2 "erpgo-pos/grpc"
	"erpgo-pos/setup"
	sqlite2 "erpgo-pos/sqlite"
)

// POS representa la terminal de punto de venta.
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
	log.Println("  ERP Go POS — Terminal de Punto de Venta")
	log.Println("═══════════════════════════════════════════════════")

	var (
		configPath  = flag.String("config", "", "Archivo de configuración JSON (heredado; el .env manda)")
		apiKey      = flag.String("api-key", "", "API key de la sucursal (sobrescribe el .env)")
		serverURL   = flag.String("server", "", "URL del servidor ERPGo (sobrescribe el .env)")
		terminalID  = flag.String("terminal", "", "ID de esta caja (sobrescribe el .env)")
		tenantFlag  = flag.String("tenant", "", "Empresa (tenant) de ERPGo (sobrescribe el .env)")
		printerPort = flag.String("port", "", "Puerto COM de la impresora fiscal")
		setupFlag   = flag.Bool("setup", false, "Ejecutar el asistente de configuración")
	)
	flag.Parse()

	// El asistente corre ANTES de exigir configuración: se usa justo cuando
	// todavía no hay .env válido.
	if *setupFlag {
		if err := setup.Run(); err != nil {
			log.Fatalf("Wizard falló: %v", err)
		}
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("Error cargando configuración: %v\n\nRevise %s o ejecute: pos.exe -setup",
			err, config.ResolveEnvPath())
	}

	// Overrides de línea de comandos (solo para esta ejecución).
	persist := false
	if *apiKey != "" {
		cfg.APIKey = *apiKey
		persist = true
	}
	if *terminalID != "" {
		cfg.TerminalID = *terminalID
		persist = true
	}
	if *tenantFlag != "" {
		cfg.Tenant = *tenantFlag
		persist = true
	}
	if *printerPort != "" {
		cfg.PrinterPort = *printerPort
	}
	if *serverURL != "" {
		normalized, nerr := config.NormalizeServerURL(*serverURL)
		if nerr != nil {
			log.Fatalf("Servidor inválido: %v", nerr)
		}
		cfg.ServerURL = normalized
	}

	// Identidad: genera el terminal si falta y pregunta la empresa la primera
	// vez. Queda guardada en el .env.
	if err := cfg.EnsureIdentity(nil); err != nil {
		log.Fatalf("No se pudo fijar la identidad de la estación: %v", err)
	}
	if persist {
		if err := cfg.SaveEnv(); err != nil {
			log.Printf("⚠️  No se pudo persistir la identidad en el .env: %v", err)
		}
	}

	// Un http:// hacia internet manda la API key sin cifrar: se rechaza salvo
	// que el operador lo declare (VPN, laboratorio).
	if err := cfg.ValidateTransport(); err != nil {
		log.Fatalf("%v", err)
	}

	tlsCfg, err := config.BuildTLSConfig(cfg.TLSCACert, cfg.TLSInsecure)
	if err != nil {
		log.Fatalf("TLS mal configurado: %v", err)
	}
	if cfg.TLSInsecure {
		log.Println("⚠️  TLS: verificación de certificado DESACTIVADA (POS_TLS_INSECURE=true)")
	}

	log.Printf("Empresa (tenant): %s", cfg.Tenant)
	log.Printf("Terminal: %s", cfg.TerminalID)
	log.Printf("Sucursal: %s (ID: %d)", cfg.BranchName, cfg.BranchID)
	log.Printf("Servidor: %s", cfg.ServerURL)
	log.Printf("Impresora: %s (%s %s)", cfg.PrinterPort, cfg.PrinterBrand, cfg.PrinterModel)
	log.Printf("Archivo de configuración: %s", cfg.EnvFile)

	// Base local.
	if dir := filepath.Dir(cfg.DBPath); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	db, err := sqlite2.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Error abriendo base de datos local: %v", err)
	}
	defer db.Close()
	db.SetTerminalInfo(cfg.TerminalID, cfg.BranchID)
	log.Printf("Base de datos local: %s", cfg.DBPath)

	pos := &POS{config: cfg, db: db, startedAt: time.Now()}

	// Autenticación de cajeros.
	pos.auth = grpc2.NewAuthClient(cfg.ServerURL, cfg.APIKey, cfg.Tenant, cfg.TerminalID)
	pos.auth.SetTLSConfig(tlsCfg)

	// Impresora fiscal (opcional).
	if cfg.FiscalEnabled {
		pos.fiscal, err = fiscal.NewFiscalWrapper(cfg.PrinterBrand, cfg.PrinterPort, cfg.BaudRate)
		if err != nil {
			log.Printf("⚠️  Error inicializando impresora fiscal: %v", err)
			log.Println("   La caja opera sin impresora fiscal. Las ventas se registran igual.")
			pos.fiscal = nil
		} else {
			log.Printf("🖨️  Impresora fiscal inicializada: %s (%s @ %d baud)", cfg.PrinterBrand, cfg.PrinterPort, cfg.BaudRate)
			defer pos.fiscal.Close()
		}
	} else {
		log.Println("📋 Impresora fiscal deshabilitada por configuración")
	}

	// Cliente de sincronización (HTTP/HTTPS con la identidad de la caja).
	syncClient, err := grpc2.NewHTTPClient(grpc2.Options{
		BaseURL:    cfg.ServerURL,
		APIKey:     cfg.APIKey,
		Tenant:     cfg.Tenant,
		TerminalID: cfg.TerminalID,
		Timeout:    time.Duration(cfg.RequestTimeout) * time.Second,
		TLSConfig:  tlsCfg,
	})
	if err != nil {
		log.Fatalf("Error creando el cliente de sincronización: %v", err)
	}

	worker := grpc2.NewSyncWorker(db, cfg, time.Duration(cfg.SyncInterval)*time.Second)
	worker.SetClient(syncClient)
	pos.sync = worker

	// Bloques fiscales offline (si el ERP los tiene habilitados).
	if cfg.FiscalEnabled {
		fb := grpc2.NewFiscalBlockClient(cfg.ServerURL, cfg.APIKey, cfg.TerminalID)
		fb.SetTenant(cfg.Tenant)
		fb.SetTLSConfig(tlsCfg)
		worker.SetFiscalBlockClient(fb)
		go func() {
			if err := worker.ReserveFiscalBlock(); err != nil {
				log.Printf("   No se pudo reservar bloque fiscal inicial: %v", err)
			}
		}()
	}

	worker.Start()
	log.Printf("🔄 Sincronización iniciada (cola cada %d s, catálogo cada %d s)",
		cfg.SyncInterval, cfg.CatalogInterval)

	// UI local.
	pos.startUIServer()

	// Apagado ordenado: cierra el servidor y la base sin cortar una venta.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	log.Println("Cerrando POS…")
	worker.Stop()
	if pos.uiServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = pos.uiServer.Shutdown(ctx)
		cancel()
	}
	_ = syncClient.Close()
}

// ---------------------------------------------------------------------------
// Servidor local
// ---------------------------------------------------------------------------

func (p *POS) startUIServer() {
	mux := http.NewServeMux()

	mux.HandleFunc("/", p.handlePOSUI)

	// Sesión de cajero.
	mux.HandleFunc("/api/auth/login", p.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", p.handleAuthLogout)
	mux.HandleFunc("/api/auth/session", p.handleAuthSession)
	mux.HandleFunc("/api/auth/supervisor", p.handleAuthSupervisor)

	// Operación.
	mux.HandleFunc("/api/products", p.handleProductSearch)
	mux.HandleFunc("/api/sale", p.handleSale)
	mux.HandleFunc("/api/sale/create", p.handleSaleCreate)
	mux.HandleFunc("/api/shift/open", p.handleShiftOpen)
	mux.HandleFunc("/api/shift/close", p.handleShiftClose)
	mux.HandleFunc("/api/shift/status", p.handleShiftStatus)
	mux.HandleFunc("/api/sync/now", p.handleSyncNow)
	mux.HandleFunc("/api/status", p.handleStatus)
	mux.HandleFunc("/api/config", p.handleConfig)

	// Impresora fiscal.
	mux.HandleFunc("/api/printer/status", p.handlePrinterStatus)
	mux.HandleFunc("/api/printer/x-report", p.handleXReport)
	mux.HandleFunc("/api/printer/z-report", p.handleZReport)
	mux.HandleFunc("/api/printer/drawer", p.handleDrawer)

	port := findAvailablePort(9090)
	addr := fmt.Sprintf("localhost:%d", port)
	p.uiServer = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("🖥️  UI POS disponible en: http://%s", addr)

	go func() {
		if err := p.uiServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("Error en servidor UI: %v", err)
		}
	}()
}

// ---------------------------------------------------------------------------
// Sesión
// ---------------------------------------------------------------------------

func (p *POS) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "datos inválidos", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Username) == "" || req.Password == "" {
		jsonError(w, "usuario y contraseña son obligatorios", http.StatusBadRequest)
		return
	}

	if err := p.auth.Login(req.Username, req.Password); err != nil {
		jsonError(w, err.Error(), http.StatusUnauthorized)
		return
	}

	info := p.auth.GetUserInfo()
	userID, _ := info["user_id"].(string)

	// La sucursal que conoce el servidor manda sobre la del .env.
	if bid, ok := info["branch_id"].(int); ok && bid > 0 && bid != p.config.BranchID {
		p.config.BranchID = bid
		if name, ok := info["branch_name"].(string); ok && name != "" {
			p.config.BranchName = name
		}
		p.db.SetTerminalInfo(p.config.TerminalID, p.config.BranchID)
		if err := p.config.SaveEnv(); err != nil {
			log.Printf("aviso: no se pudo guardar la sucursal en .env: %v", err)
		}
	}

	if _, err := p.db.CreateEvent(sqlite2.POSEvent{
		TerminalID: p.config.TerminalID,
		UserID:     userID,
		EventType:  "login",
		EventTime:  time.Now(),
	}); err != nil {
		log.Printf("aviso: no se pudo registrar el evento de login: %v", err)
	}

	writeJSON(w, map[string]interface{}{
		"status": "ok",
		"token":  p.auth.GetToken(),
		"user":   info,
		"tenant": p.config.Tenant,
	})
}

func (p *POS) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	if p.auth.IsAuthenticated() {
		info := p.auth.GetUserInfo()
		userID, _ := info["user_id"].(string)
		_, _ = p.db.CreateEvent(sqlite2.POSEvent{
			TerminalID: p.config.TerminalID,
			UserID:     userID,
			EventType:  "logout",
			EventTime:  time.Now(),
		})
	}
	if err := p.auth.Logout(); err != nil {
		log.Printf("aviso: logout remoto falló: %v", err)
	}
	writeJSON(w, map[string]interface{}{"status": "logged_out"})
}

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

func (p *POS) handleAuthSupervisor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Barcode  string `json:"barcode"`
		Username string `json:"username"`
		Password string `json:"password"`
		Reason   string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "datos inválidos", http.StatusBadRequest)
		return
	}

	result, err := p.auth.AutorizaSupervisor(req.Barcode, req.Username, req.Password, "devolucion", req.Reason)
	if err != nil {
		jsonError(w, err.Error(), http.StatusUnauthorized)
		return
	}

	supervisorID, _ := result["supervisor_id"].(string)
	authType, _ := result["auth_type"].(string)
	if authType == "" {
		authType = "devolucion"
	}
	if supervisorID != "" {
		_, _ = p.db.CreateSupervisorAuth(sqlite2.SupervisorAuth{
			SupervisorID: supervisorID,
			AuthType:     authType,
			BarcodeUsed:  req.Barcode,
			AuthTime:     time.Now(),
		})
	}
	writeJSON(w, result)
}

// ---------------------------------------------------------------------------
// UI
// ---------------------------------------------------------------------------

func (p *POS) handlePOSUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, posHTMLTemplate)
}

// ---------------------------------------------------------------------------
// Catálogo y ventas
// ---------------------------------------------------------------------------

type productDTO struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Price    float64 `json:"price"`
	TaxRate  float64 `json:"tax_rate"`
	Stock    float64 `json:"stock"`
	Category string  `json:"category,omitempty"`
	Barcode  string  `json:"barcode,omitempty"`
}

func toProductDTO(p sqlite2.Product) productDTO {
	return productDTO{
		Code:     p.Code,
		Name:     p.Name,
		Price:    p.Price,
		TaxRate:  p.TaxRate,
		Stock:    p.Stock,
		Category: p.Category.String,
		Barcode:  p.Barcode.String,
	}
}

func (p *POS) handleProductSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))

	var products []sqlite2.Product
	var err error
	if query == "" {
		products, err = p.db.GetAllProducts()
	} else {
		products, err = p.db.SearchProducts(query)
	}
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	out := make([]productDTO, 0, len(products))
	for _, pr := range products {
		out = append(out, toProductDTO(pr))
	}
	writeJSON(w, out)
}

func (p *POS) handleSale(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}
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

// handleSaleCreate registra la venta en SQLite. Nunca espera a la red.
func (p *POS) handleSaleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Items []struct {
			ProductCode string  `json:"product_code"`
			Description string  `json:"description"`
			Quantity    float64 `json:"quantity"`
			UnitPrice   float64 `json:"unit_price"`
			TaxRate     float64 `json:"tax_rate"`
		} `json:"items"`
		Customer struct {
			RIF  string `json:"rif"`
			Name string `json:"name"`
		} `json:"customer"`
		Payments []struct {
			Method    string  `json:"method"`
			Amount    float64 `json:"amount"`
			VESAmount float64 `json:"ves_amount"`
			Reference string  `json:"reference"`
		} `json:"payments"`
		Discount     float64 `json:"discount"`
		ExchangeRate float64 `json:"exchange_rate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "datos inválidos", http.StatusBadRequest)
		return
	}
	if len(req.Items) == 0 {
		jsonError(w, "la venta no tiene líneas", http.StatusBadRequest)
		return
	}

	var subtotal, taxTotal float64
	items := make([]sqlite2.SaleItem, 0, len(req.Items))
	for _, it := range req.Items {
		if it.Quantity <= 0 || it.UnitPrice < 0 {
			continue
		}
		line := it.Quantity * it.UnitPrice
		lineTax := line * it.TaxRate / 100
		subtotal += line
		taxTotal += lineTax
		items = append(items, sqlite2.SaleItem{
			ProductCode: it.ProductCode,
			Description: it.Description,
			Quantity:    it.Quantity,
			UnitPrice:   it.UnitPrice,
			TaxRate:     it.TaxRate,
			Total:       line + lineTax,
		})
	}
	if len(items) == 0 {
		jsonError(w, "la venta no tiene líneas válidas", http.StatusBadRequest)
		return
	}

	discount := req.Discount
	if discount < 0 {
		discount = 0
	}
	total := subtotal + taxTotal - discount
	if total < 0 {
		total = 0
	}

	// Pagos. Un pago en USD se guarda en USD (para el cajón de divisas) y
	// cubre VES según el tipo de cambio declarado.
	payments := make([]sqlite2.SalePayment, 0, len(req.Payments))
	var coveredVES float64
	method := ""
	for _, pm := range req.Payments {
		m := normalizeMethod(pm.Method)
		if m == "" || pm.Amount <= 0 {
			continue
		}
		ves := pm.Amount
		if m == "cash_usd" {
			ves = pm.VESAmount
			if ves <= 0 && req.ExchangeRate > 0 {
				ves = pm.Amount * req.ExchangeRate
			}
		}
		coveredVES += ves
		payments = append(payments, sqlite2.SalePayment{
			Method:    m,
			Amount:    pm.Amount,
			Reference: pm.Reference,
		})
		if method == "" {
			method = m
		} else if method != m {
			method = "mixed"
		}
	}
	if len(payments) == 0 {
		payments = append(payments, sqlite2.SalePayment{Method: "cash", Amount: total})
		coveredVES = total
		method = "cash"
	}
	if coveredVES+0.01 < total {
		jsonError(w, fmt.Sprintf("los pagos cubren %.2f y el total es %.2f", coveredVES, total), http.StatusBadRequest)
		return
	}

	// Turno activo: la venta se ata a él para el arqueo. Si no hay turno, la
	// venta se registra igual (nunca se bloquea un cobro ya hecho).
	var turnID int64
	if id, err := p.db.GetCurrentTurnID(); err == nil {
		turnID = id
	}

	sale := sqlite2.Sale{
		TerminalID:    p.config.TerminalID,
		CustomerRIF:   req.Customer.RIF,
		CustomerName:  req.Customer.Name,
		Subtotal:      subtotal,
		Tax:           taxTotal,
		Total:         total,
		Discount:      discount,
		Status:        "pending",
		PaymentMethod: method,
	}
	if turnID > 0 {
		sale.TurnID = sql.NullInt64{Int64: turnID, Valid: true}
	}

	localID, err := p.db.CreateSale(sale, items, payments)
	if err != nil {
		jsonError(w, "error creando venta: "+err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("✅ Venta #%d registrada localmente (%.2f VES, %s)", localID, total, method)

	// Factura fiscal (no bloquea el registro).
	var fiscalNumber string
	if p.fiscal != nil {
		fiscalItems := make([]fiscal.SaleItem, len(items))
		for i, item := range items {
			fiscalItems[i] = fiscal.SaleItem{
				Description: item.Description,
				Quantity:    item.Quantity,
				UnitPrice:   item.UnitPrice,
				TaxType:     fiscal.TaxRateToType(item.TaxRate),
			}
		}
		fiscalPayments := make([]fiscal.SalePayment, len(payments))
		for i, payment := range payments {
			fiscalPayments[i] = fiscal.SalePayment{
				Method: payment.Method,
				Amount: payment.Amount,
			}
		}
		fiscalNumber, err = p.fiscal.PrintInvoice(fiscalItems, fiscalPayments, req.Customer.RIF, req.Customer.Name)
		if err != nil {
			log.Printf("⚠️  Error imprimiendo factura fiscal: %v", err)
			log.Println("   La venta se registró correctamente. Podrá reimprimirse más tarde.")
		} else {
			log.Printf("✅ Factura fiscal #%s impresa para venta #%d", fiscalNumber, localID)
			_ = p.db.UpdateFiscalNumber(localID, fiscalNumber)
		}
	}

	// Empujar la cola sin bloquear la respuesta.
	go p.sync.SyncNow()

	response := map[string]interface{}{
		"status":        "created",
		"local_id":      localID,
		"total":         total,
		"subtotal":      subtotal,
		"tax":           taxTotal,
		"change":        round2(coveredVES - total),
		"payment":       method,
		"fiscal_number": fiscalNumber,
		"message":       "Venta registrada. Se sincroniza sola.",
	}
	if turnID > 0 {
		response["turn_id"] = turnID
	}
	writeJSON(w, response)
}

// normalizeMethod unifica los nombres de pago que manda la UI y los que ya
// existen en cajas antiguas.
func normalizeMethod(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "cash", "efectivo", "ves", "bolivares":
		return "cash"
	case "cash_usd", "efectivo_usd", "usd", "divisa":
		return "cash_usd"
	case "card", "tarjeta", "debito", "credito", "tdd", "tcc", "pago_movil", "transferencia":
		return "card"
	default:
		return strings.ToLower(strings.TrimSpace(m))
	}
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// ---------------------------------------------------------------------------
// Turnos
// ---------------------------------------------------------------------------

// supervisorRequired indica si el turno exige supervisor. Por defecto NO se
// exige (una caja que arranca sola no debe quedar bloqueada), pero el POS
// registra siempre quién autorizó. Active POS_REQUIRE_SUPERVISOR=1 para exigirlo.
func supervisorRequired() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("POS_REQUIRE_SUPERVISOR")))
	return v == "1" || v == "true" || v == "yes"
}

func (p *POS) handleShiftOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		UserID           string  `json:"user_id"`
		UserName         string  `json:"user_name"`
		SupervisorID     string  `json:"supervisor_id"`
		SupervisorName   string  `json:"supervisor_name"`
		SupervisorCode   string  `json:"supervisor_code"`
		OpeningVES       float64 `json:"opening_ves"`
		OpeningUSD       float64 `json:"opening_usd"`
		OpeningAmount    float64 `json:"opening_amount"`
		OpeningAmountUSD float64 `json:"opening_amount_usd"`
		TillPurpose      string  `json:"till_purpose"`
		Notes            string  `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "datos inválidos", http.StatusBadRequest)
		return
	}

	// Compatibilidad con la UI/versiones anteriores.
	if req.OpeningVES == 0 {
		req.OpeningVES = req.OpeningAmount
	}
	if req.OpeningUSD == 0 {
		req.OpeningUSD = req.OpeningAmountUSD
	}
	if req.OpeningVES < 0 || req.OpeningUSD < 0 {
		jsonError(w, "el fondo inicial no puede ser negativo", http.StatusBadRequest)
		return
	}
	if req.UserID == "" {
		if info := p.auth.GetUserInfo(); info != nil {
			req.UserID, _ = info["user_id"].(string)
			if req.UserName == "" {
				req.UserName, _ = info["fullname"].(string)
			}
		}
	}
	if req.UserID == "" {
		jsonError(w, "se requiere un cajero identificado para abrir el turno", http.StatusBadRequest)
		return
	}
	if supervisorRequired() && strings.TrimSpace(req.SupervisorID) == "" {
		jsonError(w, "el turno requiere autorización de supervisor", http.StatusForbidden)
		return
	}

	turnID, err := p.db.OpenTurnFull(req.UserID, req.UserName, req.SupervisorID, req.SupervisorName,
		req.TillPurpose, req.OpeningVES, req.OpeningUSD)
	if err != nil {
		jsonError(w, err.Error(), http.StatusConflict)
		return
	}

	_, _ = p.db.CreateEvent(sqlite2.POSEvent{
		TerminalID:   p.config.TerminalID,
		UserID:       req.UserID,
		EventType:    "turn_open",
		EventData:    fmt.Sprintf("turn=%d ves=%.2f usd=%.2f sup=%s", turnID, req.OpeningVES, req.OpeningUSD, req.SupervisorID),
		EventTime:    time.Now(),
		SupervisorID: req.SupervisorID,
	})

	go p.sync.SyncNow()

	writeJSON(w, map[string]interface{}{
		"status":       "opened",
		"turn_id":      turnID,
		"opening_ves":  req.OpeningVES,
		"opening_usd":  req.OpeningUSD,
		"supervisor":   req.SupervisorName,
		"pending_sync": true,
		"message":      "Turno abierto. Se sincroniza solo con ERPGo.",
	})
}

func (p *POS) handleShiftClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TurnID          int64   `json:"turn_id"`
		DeclaredVES     float64 `json:"declared_ves"`
		DeclaredUSD     float64 `json:"declared_usd"`
		DeclaredCard    float64 `json:"declared_card"`
		DeclaredCash    float64 `json:"declared_cash"`
		DeclaredCashUSD float64 `json:"declared_cash_usd"`
		ClosureType     string  `json:"closure_type"`
		SupervisorID    string  `json:"supervisor_id"`
		SupervisorName  string  `json:"supervisor_name"`
		SupervisorCode  string  `json:"supervisor_code"`
		Notes           string  `json:"notes"`
		CloseNote       string  `json:"close_note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, "datos inválidos", http.StatusBadRequest)
		return
	}
	if req.DeclaredVES == 0 && req.DeclaredCash != 0 {
		req.DeclaredVES = req.DeclaredCash
	}
	if req.DeclaredUSD == 0 && req.DeclaredCashUSD != 0 {
		req.DeclaredUSD = req.DeclaredCashUSD
	}
	if req.Notes == "" {
		req.Notes = req.CloseNote
	}
	if req.TurnID == 0 {
		id, err := p.db.GetCurrentTurnID()
		if err != nil {
			jsonError(w, "no hay turno abierto", http.StatusConflict)
			return
		}
		req.TurnID = id
	}
	if supervisorRequired() && strings.TrimSpace(req.SupervisorID) == "" {
		jsonError(w, "el cierre requiere autorización de supervisor", http.StatusForbidden)
		return
	}

	turn, err := p.db.CloseTurnFull(req.TurnID, req.DeclaredVES, req.DeclaredUSD, req.DeclaredCard,
		req.ClosureType, req.SupervisorID, req.SupervisorName, req.Notes)
	if err != nil {
		jsonError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	_, _ = p.db.CreateEvent(sqlite2.POSEvent{
		TerminalID:   p.config.TerminalID,
		UserID:       turn.UserID,
		EventType:    "turn_close",
		EventData:    fmt.Sprintf("turn=%d tipo=%s dif_ves=%.2f dif_usd=%.2f", turn.ID, turn.ClosureType, turn.Difference, turn.DifferenceUSD),
		EventTime:    time.Now(),
		SupervisorID: req.SupervisorID,
	})

	go p.sync.SyncNow()

	writeJSON(w, map[string]interface{}{
		"status":         "closed",
		"turn_id":        turn.ID,
		"system_ves":     turn.SystemCash,
		"system_usd":     turn.SystemCashUSD,
		"declared_ves":   turn.DeclaredCash,
		"declared_usd":   turn.DeclaredCashUSD,
		"difference_ves": turn.Difference,
		"difference_usd": turn.DifferenceUSD,
		"sales_count":    turn.SalesCount,
		"total_sales":    turn.TotalSales,
		"closure_type":   turn.ClosureType,
		"pending_sync":   true,
		"message":        "Turno cerrado. Se sincroniza solo con ERPGo.",
	})
}

func (p *POS) handleShiftStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	turn, err := p.db.GetActiveTurn()
	if err != nil {
		writeJSON(w, map[string]interface{}{
			"status":  "no_turn",
			"message": "No hay turno abierto",
		})
		return
	}

	expectedVES, expectedUSD, expectedCard, _ := p.db.ExpectedDrawer(turn.ID)

	writeJSON(w, map[string]interface{}{
		"status":        "active",
		"turn":          turn,
		"expected_ves":  expectedVES,
		"expected_usd":  expectedUSD,
		"expected_card": expectedCard,
	})
}

// ---------------------------------------------------------------------------
// Estado
// ---------------------------------------------------------------------------

func (p *POS) handleStatus(w http.ResponseWriter, r *http.Request) {
	count, total, _ := p.db.GetSalesSummary(time.Now().Format("2006-01-02"))

	printerStatus := "disabled"
	if p.config.FiscalEnabled {
		if p.fiscal != nil {
			printerStatus = "ready"
		} else {
			printerStatus = "error"
		}
	}

	var activeTurn interface{}
	if turn, err := p.db.GetActiveTurn(); err == nil {
		activeTurn = turn
	}

	writeJSON(w, map[string]interface{}{
		"terminal_id":    p.config.TerminalID,
		"tenant":         p.config.Tenant,
		"branch_id":      p.config.BranchID,
		"branch_name":    p.config.BranchName,
		"server":         p.config.ServerURL,
		"printer_port":   p.config.PrinterPort,
		"printer_status": printerStatus,
		"started_at":     p.startedAt.Format(time.RFC3339),
		"uptime":         time.Since(p.startedAt).String(),
		"sales_today":    count,
		"total_today":    total,
		"pending_sales":  p.db.CountPendingSales(),
		"pending_turns":  p.db.CountPendingTurns(),
		"active_turn":    activeTurn,
		"sync":           p.sync.GetStatus(),
	})
}

func (p *POS) handleSyncNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}
	go p.sync.SyncNow()
	writeJSON(w, map[string]interface{}{"status": "sync_started"})
}

// handleConfig devuelve la configuración SIN la API key.
func (p *POS) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{
		"tenant":           p.config.Tenant,
		"terminal_id":      p.config.TerminalID,
		"branch_id":        p.config.BranchID,
		"branch_name":      p.config.BranchName,
		"server_url":       p.config.ServerURL,
		"printer_port":     p.config.PrinterPort,
		"printer_brand":    p.config.PrinterBrand,
		"printer_model":    p.config.PrinterModel,
		"fiscal_enabled":   p.config.FiscalEnabled,
		"offline_allowed":  p.config.OfflineAllowed,
		"sync_interval":    p.config.SyncInterval,
		"catalog_interval": p.config.CatalogInterval,
		"db_path":          p.config.DBPath,
		"env_file":         p.config.EnvFile,
	})
}

// ---------------------------------------------------------------------------
// Impresora fiscal
// ---------------------------------------------------------------------------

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

func (p *POS) handleXReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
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

func (p *POS) handleZReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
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

func (p *POS) handleDrawer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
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

// ---------------------------------------------------------------------------
// Utilidades
// ---------------------------------------------------------------------------

func findAvailablePort(startPort int) int {
	for port := startPort; port < startPort+100; port++ {
		l, err := net.Listen("tcp", fmt.Sprintf("localhost:%d", port))
		if err == nil {
			_ = l.Close()
			return port
		}
	}
	return startPort
}

func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(data)
}

func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// posHTMLTemplate es la interfaz principal del POS.
const posHTMLTemplate = `<!DOCTYPE html>
<html lang="es">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>ERP Go POS</title>
<style>
*,*::before,*::after{box-sizing:border-box;margin:0;padding:0}
:root{
  --bg:#0d1117;--surface:#161b22;--surface2:#1c2330;--border:#30363d;
  --text:#e6edf3;--muted:#8b949e;--accent:#3b82f6;--accent2:#2563eb;
  --ok:#22c55e;--danger:#ef4444;--warn:#f59e0b;--radius:6px;
}
body{font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;background:var(--bg);color:var(--text);font-size:14px;line-height:1.5}
.hidden{display:none!important}
button{font-family:inherit;cursor:pointer}
input,select{font-family:inherit}
/* Login */
#login{min-height:100vh;display:flex;align-items:center;justify-content:center;background:linear-gradient(135deg,#111827,#1f2937)}
.login-box{background:var(--surface);padding:36px;border-radius:12px;box-shadow:0 20px 60px rgba(0,0,0,.5);width:100%;max-width:380px;border:1px solid var(--border)}
.login-box h1{font-size:20px;text-align:center;margin-bottom:4px}
.login-box p.sub{text-align:center;color:var(--muted);font-size:13px;margin-bottom:24px}
.field{margin-bottom:14px}
.field label{display:block;font-size:11px;text-transform:uppercase;letter-spacing:.5px;color:var(--muted);margin-bottom:5px}
.field input,.field select{width:100%;padding:10px 12px;background:var(--bg);border:1px solid var(--border);border-radius:var(--radius);color:var(--text);font-size:14px}
.field input:focus,.field select:focus{outline:none;border-color:var(--accent)}
.btn{display:inline-block;padding:10px 16px;border:none;border-radius:var(--radius);font-weight:600;font-size:14px;background:var(--accent);color:#fff;transition:background .15s}
.btn:hover{background:var(--accent2)}
.btn:disabled{opacity:.5;cursor:not-allowed}
.btn-block{width:100%;padding:12px}
.btn-ghost{background:transparent;border:1px solid var(--border);color:var(--text)}
.btn-ghost:hover{background:var(--surface2)}
.btn-danger{background:var(--danger)}
.btn-ok{background:var(--ok);color:#06240f}
.btn-sm{padding:6px 10px;font-size:12px}
.error{background:rgba(239,68,68,.12);border:1px solid rgba(239,68,68,.5);color:#fca5a5;padding:9px 12px;border-radius:var(--radius);font-size:13px;margin-bottom:14px}
/* Layout */
header{display:flex;align-items:center;justify-content:space-between;padding:10px 18px;background:var(--surface);border-bottom:1px solid var(--border);gap:16px;flex-wrap:wrap}
.brand{font-weight:700;letter-spacing:-.3px;font-size:15px}
.brand span{color:var(--accent)}
.meta{display:flex;gap:14px;align-items:center;font-size:12px;color:var(--muted);flex-wrap:wrap}
.pill{display:inline-flex;align-items:center;gap:6px;padding:3px 9px;border-radius:20px;background:var(--surface2);border:1px solid var(--border);font-size:11px}
.dot{width:8px;height:8px;border-radius:50%;background:var(--muted)}
.dot.on{background:var(--ok);box-shadow:0 0 6px var(--ok)}
.dot.off{background:var(--danger)}
.wrap{display:grid;grid-template-columns:1fr 360px;height:calc(100vh - 53px)}
.left{padding:16px;overflow-y:auto}
.right{background:var(--surface);border-left:1px solid var(--border);display:flex;flex-direction:column}
.search{position:relative;margin-bottom:14px}
.search input{width:100%;padding:11px 14px;background:var(--surface);border:1px solid var(--border);border-radius:var(--radius);color:var(--text);font-size:14px}
.search input:focus{outline:none;border-color:var(--accent)}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(170px,1fr));gap:10px}
.card{background:var(--surface);border:1px solid var(--border);border-radius:var(--radius);padding:12px;cursor:pointer;transition:border-color .12s,transform .12s}
.card:hover{border-color:var(--accent);transform:translateY(-1px)}
.card .nm{font-weight:600;font-size:13px;margin-bottom:3px}
.card .cd{font-size:11px;color:var(--muted);margin-bottom:6px}
.card .pr{font-size:16px;font-weight:700;color:var(--ok)}
.empty{text-align:center;padding:50px 20px;color:var(--muted)}
.cart-head{padding:14px 16px;border-bottom:1px solid var(--border);display:flex;justify-content:space-between;align-items:center;font-weight:600}
.cart-items{flex:1;overflow-y:auto;padding:8px 16px}
.ci{display:flex;justify-content:space-between;align-items:center;gap:8px;padding:9px 0;border-bottom:1px solid var(--border);font-size:13px}
.ci .info{flex:1;min-width:0}
.ci .nm{font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.ci .sub{font-size:11px;color:var(--muted)}
.ci .amt{font-weight:700;white-space:nowrap}
.ci .del{color:var(--danger);background:transparent;border:none;font-size:16px;padding:2px 6px;border-radius:4px}
.ci .del:hover{background:rgba(239,68,68,.15)}
.qty{display:flex;align-items:center;gap:5px}
.qty button{width:22px;height:22px;border-radius:4px;border:1px solid var(--border);background:var(--surface2);color:var(--text);font-size:13px;line-height:1}
.cart-foot{padding:14px 16px;border-top:1px solid var(--border)}
.tot{display:flex;justify-content:space-between;align-items:baseline;margin-bottom:4px}
.tot .lbl{color:var(--muted);font-size:13px}
.tot .val{font-size:24px;font-weight:800}
.tot.small .val{font-size:14px;font-weight:600}
/* Shift bar */
#shiftbar{display:flex;align-items:center;justify-content:space-between;gap:12px;padding:8px 18px;background:var(--surface2);border-bottom:1px solid var(--border);font-size:12px;flex-wrap:wrap}
#shiftbar .info{display:flex;gap:14px;flex-wrap:wrap;color:var(--muted)}
#shiftbar b{color:var(--text)}
/* Modal */
.modal{position:fixed;inset:0;background:rgba(0,0,0,.7);display:flex;align-items:center;justify-content:center;padding:20px;z-index:50}
.modal-box{background:var(--surface);border:1px solid var(--border);border-radius:10px;padding:24px;width:100%;max-width:440px;max-height:90vh;overflow-y:auto}
.modal-box h2{font-size:17px;margin-bottom:4px}
.modal-box p.hint{color:var(--muted);font-size:12px;margin-bottom:16px}
.row{display:grid;grid-template-columns:1fr 1fr;gap:10px}
.actions{display:flex;gap:10px;margin-top:18px}
.actions .btn{flex:1}
table.rep{width:100%;font-size:12px;border-collapse:collapse;margin-top:10px}
table.rep td{padding:4px 0;border-bottom:1px solid var(--border)}
table.rep td:last-child{text-align:right;font-weight:600}
.dif{color:var(--warn)}
.dif.ok{color:var(--ok)}
.toast{position:fixed;right:18px;bottom:18px;background:var(--surface2);border:1px solid var(--border);border-left:4px solid var(--ok);padding:12px 16px;border-radius:var(--radius);font-size:13px;max-width:360px;z-index:100;box-shadow:0 10px 30px rgba(0,0,0,.4)}
.toast.err{border-left-color:var(--danger)}
</style>
</head>
<body>

<div id="login">
  <form class="login-box" id="loginForm">
    <h1>ERP Go POS</h1>
    <p class="sub" id="loginSub">Inicie sesión para abrir la caja</p>
    <div class="error hidden" id="loginErr"></div>
    <div class="field"><label>Usuario</label><input id="username" autocomplete="username" required></div>
    <div class="field"><label>Contraseña</label><input id="password" type="password" autocomplete="current-password" required></div>
    <button class="btn btn-block" id="loginBtn" type="submit">Entrar</button>
  </form>
</div>

<div id="app" class="hidden">
  <header>
    <div class="brand">ERP Go <span>POS</span></div>
    <div class="meta">
      <span class="pill" id="pillConn"><span class="dot" id="dotConn"></span><span id="txtConn">sin conexión</span></span>
      <span class="pill" id="pillPending">0 pendientes</span>
      <span id="txtTerminal">—</span>
      <span id="txtTenant">—</span>
      <span id="txtUser">—</span>
      <button class="btn btn-ghost btn-sm" id="btnLogout">Salir</button>
    </div>
  </header>

  <div id="shiftbar">
    <div class="info" id="shiftInfo"><span>Comprobando turno…</span></div>
    <div>
      <button class="btn btn-sm btn-ok hidden" id="btnOpenShift">Abrir turno</button>
      <button class="btn btn-sm btn-danger hidden" id="btnCloseShift">Cerrar turno</button>
      <button class="btn btn-sm btn-ghost" id="btnSyncNow">Sincronizar</button>
    </div>
  </div>

  <div class="wrap">
    <main class="left">
      <div class="search"><input id="search" placeholder="Buscar por nombre, código o barras…" autocomplete="off"></div>
      <div class="grid" id="grid"></div>
      <div class="empty" id="gridEmpty">No hay productos. Se descargan solos al conectar con ERPGo.</div>
    </main>

    <aside class="right">
      <div class="cart-head"><span>Venta</span><span id="cartCount">0 artículos</span></div>
      <div class="cart-items" id="cartItems"></div>
      <div class="cart-foot">
        <div class="tot small"><span class="lbl">Subtotal</span><span class="val" id="subtotal">0,00</span></div>
        <div class="tot small"><span class="lbl">IVA</span><span class="val" id="tax">0,00</span></div>
        <div class="tot"><span class="lbl">Total VES</span><span class="val" id="total">0,00</span></div>
        <button class="btn btn-block btn-ok" id="btnPay" disabled>Cobrar</button>
      </div>
    </aside>
  </div>
</div>

<!-- Modal: abrir turno -->
<div class="modal hidden" id="mOpen">
  <form class="modal-box" id="fOpen">
    <h2>Abrir turno</h2>
    <p class="hint">Cuente el fondo inicial en bolívares y divisas. El supervisor autoriza la apertura.</p>
    <div class="row">
      <div class="field"><label>Fondo VES</label><input id="openVes" type="number" step="0.01" min="0" value="0"></div>
      <div class="field"><label>Fondo USD</label><input id="openUsd" type="number" step="0.01" min="0" value="0"></div>
    </div>
    <div class="field"><label>Supervisor (usuario o cédula)</label><input id="openSup" placeholder="supervisor"></div>
    <div class="field"><label>Nombre del supervisor</label><input id="openSupName" placeholder="opcional"></div>
    <div class="field"><label>Motivo / propósito de la caja</label><input id="openPurpose" placeholder="nuevo, relevo, refuerzo…" value="nuevo"></div>
    <div class="error hidden" id="openErr"></div>
    <div class="actions">
      <button type="button" class="btn btn-ghost" data-close="mOpen">Cancelar</button>
      <button type="submit" class="btn btn-ok">Abrir turno</button>
    </div>
  </form>
</div>

<!-- Modal: cerrar turno -->
<div class="modal hidden" id="mClose">
  <form class="modal-box" id="fClose">
    <h2>Cerrar turno</h2>
    <p class="hint">Declare lo que hay físicamente en el cajón. El sistema compara con el esperado.</p>
    <table class="rep" id="closeExpected"></table>
    <div class="row" style="margin-top:14px">
      <div class="field"><label>Declarado VES</label><input id="closeVes" type="number" step="0.01" min="0" value="0"></div>
      <div class="field"><label>Declarado USD</label><input id="closeUsd" type="number" step="0.01" min="0" value="0"></div>
    </div>
    <div class="row">
      <div class="field"><label>Declarado tarjeta (VES)</label><input id="closeCard" type="number" step="0.01" min="0" value="0"></div>
      <div class="field"><label>Tipo de cierre</label><select id="closeType"><option value="X">X (parcial)</option><option value="Z">Z (final del día)</option></select></div>
    </div>
    <div class="field"><label>Supervisor (usuario o cédula)</label><input id="closeSup" placeholder="supervisor"></div>
    <div class="field"><label>Notas</label><input id="closeNotes" placeholder="opcional"></div>
    <div class="error hidden" id="closeErr"></div>
    <div class="actions">
      <button type="button" class="btn btn-ghost" data-close="mClose">Cancelar</button>
      <button type="submit" class="btn btn-danger">Cerrar turno</button>
    </div>
  </form>
</div>

<!-- Modal: cobrar -->
<div class="modal hidden" id="mPay">
  <form class="modal-box" id="fPay">
    <h2>Cobrar</h2>
    <p class="hint">Total a cobrar: <b id="payTotal">0,00</b> VES</p>
    <div class="field"><label>Tipo de cambio (VES por USD)</label><input id="payRate" type="number" step="0.01" min="0" value="0"></div>
    <div class="row">
      <div class="field"><label>Efectivo VES</label><input id="payVes" type="number" step="0.01" min="0" value="0"></div>
      <div class="field"><label>Efectivo USD</label><input id="payUsd" type="number" step="0.01" min="0" value="0"></div>
    </div>
    <div class="field"><label>Tarjeta / transferencia (VES)</label><input id="payCard" type="number" step="0.01" min="0" value="0"></div>
    <div class="field"><label>Referencia (opcional)</label><input id="payRef" placeholder="punto, transferencia…"></div>
    <table class="rep" id="paySummary"></table>
    <div class="error hidden" id="payErr"></div>
    <div class="actions">
      <button type="button" class="btn btn-ghost" data-close="mPay">Cancelar</button>
      <button type="submit" class="btn btn-ok">Registrar venta</button>
    </div>
  </form>
</div>

<script>
(function () {
  "use strict";

  var state = {
    user: null,
    products: [],
    cart: [],
    turn: null,
    expected: { ves: 0, usd: 0, card: 0 },
    status: null
  };

  function $(id) { return document.getElementById(id); }
  function money(n) {
    n = Number(n || 0);
    return n.toLocaleString("es-VE", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  }
  function show(id) { $(id).classList.remove("hidden"); }
  function hide(id) { $(id).classList.add("hidden"); }

  function api(path, options) {
    return fetch(path, options).then(function (r) {
      return r.text().then(function (txt) {
        var body = {};
        if (txt) {
          try { body = JSON.parse(txt); } catch (e) { body = { error: txt }; }
        }
        if (!r.ok) {
          var msg = body.error || body.message || ("HTTP " + r.status);
          throw new Error(msg);
        }
        return body;
      });
    });
  }

  var toastTimer = null;
  function toast(msg, isErr) {
    var el = $("toast");
    if (!el) {
      el = document.createElement("div");
      el.id = "toast";
      document.body.appendChild(el);
    }
    el.className = "toast" + (isErr ? " err" : "");
    el.textContent = msg;
    if (toastTimer) { clearTimeout(toastTimer); }
    toastTimer = setTimeout(function () { el.remove(); }, 4500);
  }

  function errBox(id, msg) {
    var el = $(id);
    el.textContent = msg;
    el.classList.remove("hidden");
  }
  function clearErr(id) { $(id).classList.add("hidden"); }

  // ---------------- Sesión ----------------
  function checkSession() {
    return api("/api/auth/session").then(function (data) {
      state.user = data.user;
      enterApp();
    }).catch(function () {
      show("login");
    });
  }

  function enterApp() {
    hide("login");
    show("app");
    var u = state.user || {};
    $("txtUser").textContent = (u.fullname || u.username || "cajero") + (u.level ? " (" + u.level + ")" : "");
    loadProducts();
    refreshStatus();
  }

  $("loginForm").addEventListener("submit", function (ev) {
    ev.preventDefault();
    clearErr("loginErr");
    var btn = $("loginBtn");
    btn.disabled = true;
    btn.textContent = "Entrando…";
    api("/api/auth/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ username: $("username").value, password: $("password").value })
    }).then(function (data) {
      state.user = data.user;
      $("password").value = "";
      enterApp();
    }).catch(function (e) {
      errBox("loginErr", e.message);
    }).then(function () {
      btn.disabled = false;
      btn.textContent = "Entrar";
    });
  });

  $("btnLogout").addEventListener("click", function () {
    api("/api/auth/logout", { method: "POST" }).catch(function () {}).then(function () {
      state.user = null;
      state.cart = [];
      show("login");
      hide("app");
    });
  });

  // ---------------- Catálogo ----------------
  function loadProducts(q) {
    var url = "/api/products";
    if (q) { url += "?q=" + encodeURIComponent(q); }
    return api(url).then(function (list) {
      state.products = list || [];
      renderProducts();
    }).catch(function (e) {
      toast("No se pudo cargar el catálogo: " + e.message, true);
    });
  }

  function renderProducts() {
    var grid = $("grid");
    grid.innerHTML = "";
    if (!state.products.length) {
      show("gridEmpty");
      return;
    }
    hide("gridEmpty");
    state.products.forEach(function (p) {
      var card = document.createElement("div");
      card.className = "card";
      var nm = document.createElement("div");
      nm.className = "nm";
      nm.textContent = p.name;
      var cd = document.createElement("div");
      cd.className = "cd";
      cd.textContent = p.code + (p.barcode ? " · " + p.barcode : "");
      var pr = document.createElement("div");
      pr.className = "pr";
      pr.textContent = money(p.price) + " VES";
      card.appendChild(nm);
      card.appendChild(cd);
      card.appendChild(pr);
      card.addEventListener("click", function () { addToCart(p); });
      grid.appendChild(card);
    });
  }

  var searchTimer = null;
  $("search").addEventListener("input", function () {
    var q = $("search").value.trim();
    if (searchTimer) { clearTimeout(searchTimer); }
    searchTimer = setTimeout(function () { loadProducts(q); }, 250);
  });

  // ---------------- Carrito ----------------
  function addToCart(p) {
    var found = null;
    for (var i = 0; i < state.cart.length; i++) {
      if (state.cart[i].code === p.code) { found = state.cart[i]; break; }
    }
    if (found) {
      found.qty += 1;
    } else {
      state.cart.push({ code: p.code, name: p.name, price: p.price, tax: p.tax_rate || 0, qty: 1 });
    }
    renderCart();
  }

  function renderCart() {
    var box = $("cartItems");
    box.innerHTML = "";
    var subtotal = 0, taxTotal = 0, units = 0;

    state.cart.forEach(function (line, idx) {
      var base = line.price * line.qty;
      var tax = base * line.tax / 100;
      subtotal += base;
      taxTotal += tax;
      units += line.qty;

      var row = document.createElement("div");
      row.className = "ci";

      var info = document.createElement("div");
      info.className = "info";
      var nm = document.createElement("div");
      nm.className = "nm";
      nm.textContent = line.name;
      var sub = document.createElement("div");
      sub.className = "sub";
      sub.textContent = money(line.price) + " × " + line.qty;
      info.appendChild(nm);
      info.appendChild(sub);

      var qty = document.createElement("div");
      qty.className = "qty";
      var minus = document.createElement("button");
      minus.type = "button";
      minus.textContent = "−";
      minus.addEventListener("click", function () {
        line.qty -= 1;
        if (line.qty <= 0) { state.cart.splice(idx, 1); }
        renderCart();
      });
      var n = document.createElement("span");
      n.textContent = line.qty;
      var plus = document.createElement("button");
      plus.type = "button";
      plus.textContent = "+";
      plus.addEventListener("click", function () { line.qty += 1; renderCart(); });
      qty.appendChild(minus);
      qty.appendChild(n);
      qty.appendChild(plus);

      var amt = document.createElement("div");
      amt.className = "amt";
      amt.textContent = money(base + tax);

      var del = document.createElement("button");
      del.type = "button";
      del.className = "del";
      del.textContent = "×";
      del.addEventListener("click", function () { state.cart.splice(idx, 1); renderCart(); });

      row.appendChild(info);
      row.appendChild(qty);
      row.appendChild(amt);
      row.appendChild(del);
      box.appendChild(row);
    });

    $("subtotal").textContent = money(subtotal);
    $("tax").textContent = money(taxTotal);
    $("total").textContent = money(subtotal + taxTotal);
    $("cartCount").textContent = units + (units === 1 ? " artículo" : " artículos");
    $("btnPay").disabled = state.cart.length === 0;
  }

  // ---------------- Estado y turno ----------------
  function refreshStatus() {
    return api("/api/status").then(function (st) {
      state.status = st;
      state.turn = st.active_turn || null;

      var online = st.sync && st.sync.online;
      $("dotConn").className = "dot " + (online ? "on" : "off");
      $("txtConn").textContent = online ? "en línea" : "sin conexión";
      var pend = (st.pending_sales || 0) + (st.pending_turns || 0);
      $("pillPending").textContent = pend + " pendiente" + (pend === 1 ? "" : "s");
      $("txtTerminal").textContent = st.terminal_id || "—";
      $("txtTenant").textContent = st.tenant || "—";

      renderShiftBar(st);
      return st;
    }).catch(function () {
      $("dotConn").className = "dot off";
      $("txtConn").textContent = "sin conexión";
    });
  }

  function renderShiftBar(st) {
    var info = $("shiftInfo");
    info.innerHTML = "";
    if (state.turn) {
      hide("btnOpenShift");
      show("btnCloseShift");
      var parts = [];
      parts.push("Turno <b>#" + state.turn.id + "</b>");
      parts.push("Cajero <b>" + (state.turn.user_name || state.turn.user_id || "—") + "</b>");
      parts.push("Fondo <b>" + money(state.turn.initial_fund) + " VES</b>");
      if (state.turn.initial_fund_usd) { parts.push("<b>" + money(state.turn.initial_fund_usd) + " USD</b>"); }
      if (state.turn.supervisor_name || state.turn.supervisor_id) {
        parts.push("Supervisor <b>" + (state.turn.supervisor_name || state.turn.supervisor_id) + "</b>");
      }
      parts.push("Abierto " + new Date(state.turn.opened_at).toLocaleTimeString("es-VE"));
      info.innerHTML = parts.map(function (s) { return "<span>" + s + "</span>"; }).join("");
    } else {
      show("btnOpenShift");
      hide("btnCloseShift");
      info.innerHTML = "<span>Sin turno abierto: abra un turno para cuadrar la caja.</span>";
    }
    if (st && st.sync && st.sync.last_error) {
      var err = document.createElement("span");
      err.textContent = "Último aviso: " + st.sync.last_error;
      err.style.color = "var(--warn)";
      info.appendChild(err);
    }
    if (st && st.sync && st.sync.manual_review_sales > 0) {
      var rev = document.createElement("span");
      rev.textContent = st.sync.manual_review_sales + " venta(s) en revisión manual (datos rechazados)";
      rev.style.color = "var(--danger)";
      info.appendChild(rev);
    }
  }

  $("btnSyncNow").addEventListener("click", function () {
    api("/api/sync/now", { method: "POST" }).then(function () {
      toast("Sincronización iniciada");
      setTimeout(refreshStatus, 1500);
    }).catch(function (e) { toast(e.message, true); });
  });

  // ---------------- Abrir turno ----------------
  $("btnOpenShift").addEventListener("click", function () {
    clearErr("openErr");
    var u = state.user || {};
    $("openSup").value = u.level === "supervisor" || u.level === "admin" || u.level === "master" ? (u.user_id || "") : "";
    $("openSupName").value = u.fullname || "";
    show("mOpen");
  });

  $("fOpen").addEventListener("submit", function (ev) {
    ev.preventDefault();
    clearErr("openErr");
    var u = state.user || {};
    var payload = {
      user_id: u.user_id || "",
      user_name: u.fullname || u.username || "",
      supervisor_id: $("openSup").value.trim(),
      supervisor_name: $("openSupName").value.trim(),
      opening_ves: Number($("openVes").value || 0),
      opening_usd: Number($("openUsd").value || 0),
      till_purpose: $("openPurpose").value.trim()
    };
    api("/api/shift/open", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    }).then(function () {
      hide("mOpen");
      toast("Turno abierto");
      refreshStatus();
    }).catch(function (e) { errBox("openErr", e.message); });
  });

  // ---------------- Cerrar turno ----------------
  $("btnCloseShift").addEventListener("click", function () {
    clearErr("closeErr");
    api("/api/shift/status").then(function (data) {
      if (data.status !== "active") { toast("No hay turno abierto", true); return; }
      state.turn = data.turn;
      state.expected = { ves: data.expected_ves, usd: data.expected_usd, card: data.expected_card };
      var tbl = $("closeExpected");
      tbl.innerHTML = "";
      addRepRow(tbl, "Efectivo esperado VES", money(data.expected_ves));
      addRepRow(tbl, "Efectivo esperado USD", money(data.expected_usd));
      addRepRow(tbl, "Tarjeta esperada VES", money(data.expected_card));
      addRepRow(tbl, "Ventas del turno", String(data.turn.sales_count || 0) + " (" + money(data.turn.total_sales) + ")");
      $("closeVes").value = Number(data.expected_ves || 0).toFixed(2);
      $("closeUsd").value = Number(data.expected_usd || 0).toFixed(2);
      $("closeCard").value = Number(data.expected_card || 0).toFixed(2);
      var u = state.user || {};
      $("closeSup").value = u.level === "supervisor" || u.level === "admin" || u.level === "master" ? (u.user_id || "") : "";
      show("mClose");
    }).catch(function (e) { toast(e.message, true); });
  });

  function addRepRow(tbl, label, value) {
    var tr = document.createElement("tr");
    var td1 = document.createElement("td");
    td1.textContent = label;
    var td2 = document.createElement("td");
    td2.textContent = value;
    tr.appendChild(td1);
    tr.appendChild(td2);
    tbl.appendChild(tr);
  }

  $("fClose").addEventListener("submit", function (ev) {
    ev.preventDefault();
    clearErr("closeErr");
    var u = state.user || {};
    var payload = {
      turn_id: state.turn ? state.turn.id : 0,
      declared_ves: Number($("closeVes").value || 0),
      declared_usd: Number($("closeUsd").value || 0),
      declared_card: Number($("closeCard").value || 0),
      closure_type: $("closeType").value,
      supervisor_id: $("closeSup").value.trim(),
      supervisor_name: u.fullname || "",
      notes: $("closeNotes").value.trim()
    };
    api("/api/shift/close", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    }).then(function (data) {
      hide("mClose");
      var dif = Number(data.difference_ves || 0);
      toast("Turno cerrado. Diferencia VES: " + money(dif) + (Math.abs(dif) < 0.01 ? " (cuadrado)" : ""), Math.abs(dif) >= 0.01);
      refreshStatus();
    }).catch(function (e) { errBox("closeErr", e.message); });
  });

  // ---------------- Cobrar ----------------
  $("btnPay").addEventListener("click", function () {
    clearErr("payErr");
    var total = 0;
    state.cart.forEach(function (l) {
      total += l.price * l.qty * (1 + (l.tax || 0) / 100);
    });
    $("payTotal").textContent = money(total);
    $("payVes").value = total.toFixed(2);
    $("payUsd").value = "0";
    $("payCard").value = "0";
    $("payRef").value = "";
    updatePaySummary();
    show("mPay");
  });

  function payCoverage() {
    var total = 0;
    state.cart.forEach(function (l) {
      total += l.price * l.qty * (1 + (l.tax || 0) / 100);
    });
    var rate = Number($("payRate").value || 0);
    var ves = Number($("payVes").value || 0);
    var usd = Number($("payUsd").value || 0);
    var card = Number($("payCard").value || 0);
    var covered = ves + card + (usd * rate);
    return { total: total, rate: rate, ves: ves, usd: usd, card: card, covered: covered };
  }

  function updatePaySummary() {
    var c = payCoverage();
    var tbl = $("paySummary");
    tbl.innerHTML = "";
    addRepRow(tbl, "Cubierto", money(c.covered));
    var diff = c.covered - c.total;
    var tr = document.createElement("tr");
    var td1 = document.createElement("td");
    td1.textContent = diff >= 0 ? "Vuelto" : "Falta";
    var td2 = document.createElement("td");
    td2.className = "dif" + (diff >= -0.009 ? " ok" : "");
    td2.textContent = money(Math.abs(diff));
    tr.appendChild(td1);
    tr.appendChild(td2);
    tbl.appendChild(tr);
  }

  ["payVes", "payUsd", "payCard", "payRate"].forEach(function (id) {
    $(id).addEventListener("input", updatePaySummary);
  });

  $("fPay").addEventListener("submit", function (ev) {
    ev.preventDefault();
    clearErr("payErr");
    var c = payCoverage();
    if (c.covered + 0.01 < c.total) {
      errBox("payErr", "Los pagos no cubren el total (" + money(c.covered) + " de " + money(c.total) + ")");
      return;
    }
    var payments = [];
    if (c.ves > 0) { payments.push({ method: "cash", amount: c.ves, reference: "" }); }
    if (c.card > 0) { payments.push({ method: "card", amount: c.card, reference: $("payRef").value.trim() }); }
    if (c.usd > 0) {
      payments.push({
        method: "cash_usd",
        amount: c.usd,
        ves_amount: c.rate > 0 ? c.usd * c.rate : 0,
        reference: "rate=" + c.rate
      });
    }
    if (!payments.length) {
      payments.push({ method: "cash", amount: c.total, reference: "" });
    }

    var items = state.cart.map(function (l) {
      return {
        product_code: l.code,
        description: l.name,
        quantity: l.qty,
        unit_price: l.price,
        tax_rate: l.tax
      };
    });

    api("/api/sale/create", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        items: items,
        customer: { rif: "", name: "" },
        payments: payments,
        exchange_rate: c.rate
      })
    }).then(function (data) {
      hide("mPay");
      state.cart = [];
      renderCart();
      toast("Venta #" + data.local_id + " registrada. Vuelto: " + money(data.change));
      refreshStatus();
    }).catch(function (e) { errBox("payErr", e.message); });
  });

  // ---------------- Modales ----------------
  document.querySelectorAll("[data-close]").forEach(function (btn) {
    btn.addEventListener("click", function () { hide(btn.getAttribute("data-close")); });
  });
  document.querySelectorAll(".modal").forEach(function (m) {
    m.addEventListener("click", function (ev) { if (ev.target === m) { m.classList.add("hidden"); } });
  });

  // ---------------- Arranque ----------------
  checkSession();
  setInterval(function () {
    if (!$("app").classList.contains("hidden")) { refreshStatus(); }
  }, 10000);
})();
</script>
</body>
</html>`
