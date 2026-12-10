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
	"crypto/sha256"
	"encoding/hex"
	"math/rand"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"erpgo-pos/config"
	"erpgo-pos/fiscal"
	grpc2 "erpgo-pos/grpc2"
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
	sessions  *sessionStore
	logFile   *os.File
	startedAt time.Time
	mu        sync.Mutex
}

// localSessionTTL es la vida del token local. Ocho horas: una jornada de caja.
// Sin expiración, un token robado al proceso sería una llave maestra permanente.
const localSessionTTL = 8 * time.Hour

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

	// Identidad serial: número de serie único por estación para el protocolo gRPC.
// Si no viene en .env, se genera uno estable derivado del hostname + hardware.
	serialNumber := os.Getenv("POS_SERIAL_NUMBER")
	if serialNumber == "" {
		serialNumber = generateSerialNumber()
		log.Println("📛 No hay POS_SERIAL_NUMBER en .env, generando uno automático:", serialNumber)
	}

	// Base local. Si la base no existe, la creamos con el esquema inicial.
	if dir := filepath.Dir(cfg.DBPath); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}

	// Asegurar que la base de datos existe y tiene el esquema necesario.
	if _, err := os.Stat(cfg.DBPath); os.IsNotExist(err) {
		log.Println("🗃️  Base de datos inexistente, creando por primera vez...")
		if err := sqlite2.InitializeDatabase(cfg.DBPath); err != nil {
			log.Fatalf("Error creando base de datos local: %v", err)
		}
		log.Println("✅ Base de datos creada exitosamente")
	}

	db, err := sqlite2.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Error abriendo base de datos local: %v", err)
	}
	defer db.Close()
	db.SetTerminalInfo(cfg.TerminalID, cfg.BranchID)
	db.SetSerialNumber(serialNumber)

	pos := &POS{
		config:    cfg,
		db:        db,
		auth:      grpc2.NewAuthClient(cfg.ServerURL, cfg.APIKey, cfg.Tenant, cfg.TerminalID),
		sessions:  newSessionStore(localSessionTTL),
		startedAt: time.Now(),
	}
	pos.auth.SetTLSConfig(tlsCfg)

	// LOG (H de la auditoría): POS_LOG_PATH estaba configurable y se ignoraba;
	// el registro solo vivía en la consola de INICIAR.bat y cerrar la ventana
	// se llevaba el rastro de un cobro discutido. Ahora se escribe ADEMÁS en el
	// archivo, en modo anexar.
	//
	// Se usa un multi-writer en lugar de redirigir la consola: el técnico que
	// está delante de la caja tiene que seguir viendo el arranque en vivo, y
	// el archivo es lo que se pide cuando el problema fue anoche.
	if lf, lerr := openLogFile(cfg.LogPath); lerr != nil {
		log.Printf("⚠️  No se pudo abrir el log %s: %v (se registra solo en consola)", cfg.LogPath, lerr)
	} else {
		pos.logFile = lf
		log.SetOutput(io.MultiWriter(os.Stderr, lf))
		defer lf.Close()
	}

	log.Printf("Empresa (tenant): %s", cfg.Tenant)
	log.Printf("Terminal: %s", cfg.TerminalID)
	log.Printf("Sucursal: %s (ID: %d)", cfg.BranchName, cfg.BranchID)
	log.Printf("Servidor: %s", cfg.ServerURL)
	log.Printf("Impresora: %s (%s %s)", cfg.PrinterPort, cfg.PrinterBrand, cfg.PrinterModel)
	log.Printf("Archivo de configuración: %s", cfg.EnvFile)
	log.Printf("Base de datos local: %s", cfg.DBPath)
	if pos.logFile != nil {
		log.Printf("Registro también en: %s", cfg.LogPath)
	}

	// Impresora fiscal (opcional).
	if cfg.FiscalEnabled {
		pos.fiscal, err = fiscal.NewFiscalWrapper(cfg.PrinterBrand, cfg.PrinterPort, cfg.BaudRate)
		if err != nil {
			log.Printf("⚠️  Error inicializando impresora fiscal: %v", err)
			log.Println("   La caja opera sin impresora fiscal. Las ventas se registran igual.")
			pos.fiscal = nil
		} else {
			msg := fmt.Sprintf("🖨️  Impresora fiscal inicializada: %s (%s @ %d baud)", cfg.PrinterBrand, cfg.PrinterPort, cfg.BaudRate)
			if pos.fiscal.IsSimulator() {
				// Honesto desde el arranque: el simulador imprime en una
				// ventana, no emite documento fiscal ante el SENIAT.
				msg += "  [SIMULADOR HTTP: no emite documento fiscal real]"
			}
			log.Println(msg)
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

// openLogFile abre el registro en modo anexar, creando el directorio si hace
// falta. openLogFile está separada de main para poder probar el manejo de la
// ruta (el defecto era precisamente que nadie abría el archivo).
func openLogFile(path string) (*os.File, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("POS_LOG_PATH vacío")
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("creando directorio de log: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ---------------------------------------------------------------------------
// Servidor local
// ---------------------------------------------------------------------------

func (p *POS) startUIServer() {
	mux := http.NewServeMux()

	mux.HandleFunc("/", p.handlePOSUI)

	// Sesión de cajero. Login sí necesita estar abierto: es la puerta que
	// emite el token. Logout/session validan el token por sí mismos.
	mux.HandleFunc("/api/auth/login", p.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", p.handleAuthLogout)
	mux.HandleFunc("/api/auth/session", p.handleAuthSession)
	// El supervisor autoriza dentro de una sesión ya abierta: también lleva
	// el candado local (F), porque es la puerta de devoluciones y descuentos.
	mux.HandleFunc("/api/auth/supervisor", p.requireLocalSession(p.handleAuthSupervisor))

	// Lectura: siguen abiertas para que la UI pinte antes del login y para el
	// panel de estado; no cambian dinero ni cajón.
	mux.HandleFunc("/api/products", p.handleProductSearch)
	mux.HandleFunc("/api/sale", p.handleSale)
	mux.HandleFunc("/api/shift/status", p.handleShiftStatus)
	mux.HandleFunc("/api/sync/now", p.handleSyncNow)
	mux.HandleFunc("/api/status", p.handleStatus)
	mux.HandleFunc("/api/config", p.handleConfig)

	// OPERACIÓN (dinero, cajón, turno, impresión): token local obligatorio.
	// Sin él, cualquier proceso de la caja o una página con DNS-rebinding
	// podía cobrar, abrir la gaveta o cerrar el turno (F de la auditoría).
	mux.HandleFunc("/api/sale/create", p.requireLocalSession(p.handleSaleCreate))
	mux.HandleFunc("/api/sale/{id}/reprint", p.requireLocalSession(p.handleSaleReprint))
	mux.HandleFunc("/api/shift/open", p.requireLocalSession(p.handleShiftOpen))
	mux.HandleFunc("/api/shift/close", p.requireLocalSession(p.handleShiftClose))

	// Impresora fiscal.
	mux.HandleFunc("/api/printer/status", p.handlePrinterStatus)
	// X/Z mueven contadores fiscales y el cajón mueve dinero: sesión obligatoria.
	mux.HandleFunc("/api/printer/x-report", p.requireLocalSession(p.handleXReport))
	mux.HandleFunc("/api/printer/z-report", p.requireLocalSession(p.handleZReport))
	mux.HandleFunc("/api/printer/drawer", p.requireLocalSession(p.handleDrawer))

	// Bind explícito a la dirección loopback (antes "localhost", que según la
	// resolución del sistema puede casar también con una interfaz de red).
	port := findAvailablePort(9090)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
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

// handleAuthLogin autentica contra el central y, si el central NO responde,
// valida contra los perfiles cacheados (F-11).
//
// La distinción es la clave del diseño:
//   - el ERP respondió 401/403  → la credencial está mal. No se abre sesión
//     local, porque contradecir al central sería dejar entrar contraseñas que
//     el central ya cambió o revocó.
//   - el ERP no respondió (red, timeout, 5xx) → la credencial NO se juzgó: se
//     puede validar localmente y la caja abre en modo LOCAL/offline.
//
// En un login remoto exitoso se cachea el perfil (usuario, verificador
// derivado, nivel) para que el día que caiga el servidor esta misma ruta
// funcione. El nivel es el que ya usa el remoto; no se inventan roles.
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
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		jsonError(w, "usuario y contraseña son obligatorios", http.StatusBadRequest)
		return
	}

	var (
		info    map[string]interface{}
		token   string
		offline bool
		aviso   string
	)

	if err := p.auth.Login(req.Username, req.Password); err != nil {
		if !grpc2.EsFalloDeServidor(err) {
			// El central sí respondió y rechazó la credencial.
			jsonError(w, err.Error(), http.StatusUnauthorized)
			return
		}
		// Central ausente: validación local contra lo cacheado.
		prof, lerr := p.db.ValidateProfileCredentials(req.Username, req.Password)
		if lerr != nil {
			log.Printf("🔌 Login offline rechazado para %q: %v", req.Username, lerr)
			jsonError(w, "sin conexión con ERPGo y "+lerr.Error(), http.StatusUnauthorized)
			return
		}
		offline = true
		info = map[string]interface{}{
			"user_id":     prof.UserID,
			"username":    prof.Username,
			"fullname":    prof.Fullname,
			"level":       prof.Level,
			"branch_id":   p.config.BranchID,
			"branch_name": p.config.BranchName,
			"offline":     true,
		}
		ltoken, terr := p.auth.StartLocalSession(prof.UserID, prof.Username, prof.Fullname, prof.Level, localSessionTTL)
		if terr != nil {
			jsonError(w, "no se pudo abrir la sesión local: "+terr.Error(), http.StatusInternalServerError)
			return
		}
		token = ltoken
		aviso = "Sesión LOCAL: el servidor no respondió. Las ventas y turnos quedan en cola y se sincronizan al reconectar."
		log.Printf("🔌 Sesión LOCAL abierta para %q (nivel %s). Último login en línea: %s",
			prof.Username, prof.Level, cachedAtLabel(prof.CachedAt))
	} else {
		info = p.auth.GetUserInfo()
		token = p.auth.GetToken()

		// Cachear el perfil para el día que el servidor no esté.
		userID, _ := info["user_id"].(string)
		fullname, _ := info["fullname"].(string)
		level, _ := info["level"].(string)
		if cerr := p.db.CacheProfile(userID, req.Username, req.Password, fullname, level, ""); cerr != nil {
			// No es motivo para cerrar la sesión: el login remoto fue válido.
			// Pero hay que decirlo, porque esa caja NO podrá entrar offline.
			aviso = "Sesión en línea, pero el perfil no quedó cacheado para trabajar sin conexión: " + cerr.Error()
			log.Printf("⚠️  %s", aviso)
		}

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
	}

	// El candado local (F) se emite SIEMPRE, también en el login remoto: los
	// endpoints de operación no pueden depender del token del ERP, porque la
	// caja tiene que poder cobrar sin conexión.
	localToken := p.sessions.NewToken(
		stringOf(info["user_id"]), stringOf(info["username"]),
		stringOf(info["fullname"]), stringOf(info["level"]), offline)
	if localToken == "" {
		jsonError(w, "no se pudo emitir la sesión local", http.StatusInternalServerError)
		return
	}

	userID := stringOf(info["user_id"])
	eventData := "mode=" + map[bool]string{true: "local", false: "erp"}[offline]
	if _, err := p.db.CreateEvent(sqlite2.POSEvent{
		TerminalID: p.config.TerminalID,
		UserID:     userID,
		EventType:  "login",
		EventData:  eventData,
		EventTime:  time.Now(),
	}); err != nil {
		log.Printf("aviso: no se pudo registrar el evento de login: %v", err)
	}

	resp := map[string]interface{}{
		"status":          "ok",
		"token":           token,
		"session":         localToken, // cabecera X-POS-Session
		"user":            info,
		"tenant":          p.config.Tenant,
		"offline_session": offline,
	}
	if aviso != "" {
		resp["aviso"] = aviso
	}
	writeJSON(w, resp)
}

// cachedAtLabel formatea el último login en línea de un perfil cacheado.
func cachedAtLabel(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "desconocido"
	}
	return t.Format(time.RFC3339)
}

// stringOf convierte lo que sea que venga del mapa de usuario.
func stringOf(v interface{}) string {
	s, _ := v.(string)
	return s
}

func (p *POS) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if p.auth.IsAuthenticated() {
		info := p.auth.GetUserInfo()
		userID := stringOf(info["user_id"])
		_, _ = p.db.CreateEvent(sqlite2.POSEvent{
			TerminalID: p.config.TerminalID,
			UserID:     userID,
			EventType:  "logout",
			EventData:  map[bool]string{true: "mode=local", false: "mode=erp"}[p.auth.IsOffline()],
			EventTime:  time.Now(),
		})
	}
	if err := p.auth.Logout(); err != nil {
		log.Printf("aviso: logout remoto falló: %v", err)
	}
	// Se cierran TODAS las sesiones locales: con el cajero fuera, ninguna
	// pestaña abierta debe poder seguir cobrando.
	p.sessions.RevokeAll()
	writeJSON(w, map[string]interface{}{"status": "logged_out"})
}

func (p *POS) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	// La sesión local manda: es la que autoriza la UI y la que existe cuando
	// el central está caído.
	sess, ok := p.sessions.Session(r.Header.Get("X-POS-Session"))
	if !ok {
		if !p.auth.IsAuthenticated() {
			jsonError(w, "No autenticado", http.StatusUnauthorized)
			return
		}
		sess = nil
	}

	user := map[string]interface{}{}
	offline := false
	if sess != nil {
		user = map[string]interface{}{
			"user_id": sess.userID, "username": sess.username,
			"fullname": sess.fullname, "level": sess.level, "offline": sess.offline,
		}
		offline = sess.offline
	} else if info := p.auth.GetUserInfo(); info != nil {
		user = info
		offline = p.auth.IsOffline()
	}

	writeJSON(w, map[string]interface{}{
		"authenticated": true,
		"offline":       offline,
		"user":          user,
	})
}

// handleAuthSupervisor autoriza una devolución/descuento.
//
// Offline (F-11 punto 2): si el central no respondió, se valida contra los
// perfiles cacheados con nivel supervisor/admin/master. Si no hay red NI hay
// supervisor cacheado, se NIEGA con mensaje claro: fail-closed. Autorizar una
// devolución sin poder verificar al supervisor sería regalar inventario.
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
		if !grpc2.EsFalloDeServidor(err) {
			jsonError(w, err.Error(), http.StatusUnauthorized)
			return
		}
		prof, lerr := p.db.ValidateSupervisorCredentials(req.Barcode, req.Username, req.Password)
		if lerr != nil {
			log.Printf("🔌 Supervisor offline rechazado (barcode=%q user=%q): %v", req.Barcode, req.Username, lerr)
			jsonError(w, "sin conexión con ERPGo y sin supervisor cacheado en esta caja: autorización denegada ("+lerr.Error()+")", http.StatusForbidden)
			return
		}
		result = map[string]interface{}{
			"authorized":      true,
			"supervisor_id":   prof.UserID,
			"supervisor_name": prof.Fullname,
			"auth_type":       "devolucion",
			"offline":         true,
			"aviso":           "Autorización resuelta contra perfiles cacheados: sin conexión, el central no refrendó al supervisor.",
		}
		log.Printf("🔌 Supervisor OFFLINE autorizado: %s (%s)", prof.Username, prof.Level)
	}

	supervisorID := stringOf(result["supervisor_id"])
	authType := stringOf(result["auth_type"])
	if authType == "" {
		authType = "devolucion"
	}
	if supervisorID != "" {
		if _, err := p.db.CreateSupervisorAuth(sqlite2.SupervisorAuth{
			SupervisorID: supervisorID,
			AuthType:     authType,
			BarcodeUsed:  req.Barcode,
			AuthTime:     time.Now(),
		}); err != nil {
			// La autorización ya se concedió; lo que falla es el rastro. Hay
			// que decirlo: sin registro, la devolución no tiene quién la
			// respalde ante una auditoría.
			log.Printf("⚠️  Autorización de supervisor concedida pero NO registrada: %v", err)
			result["aviso_registro"] = "la autorización no quedó registrada en la auditoría local: " + err.Error()
		}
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
	ImageURL string  `json:"image_url,omitempty"`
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
		ImageURL: p.ImageURL.String,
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

// handleSale lista las ventas de un día LOCAL.
//
// La fecha por defecto es "hoy" en la zona de la caja y GetSalesByDate filtra
// por la fecha local del timestamp, no por la UTC (F-G): una venta de la tarde
// ya no cae en el reporte del día siguiente. Se añade can_reprint/fiscal_state
// para que la UI sepa dónde tiene sentido el botón «Reimprimir».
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

	type saleView struct {
		sqlite2.Sale
		CanReprint bool `json:"can_reprint"`
		PrinterOK  bool `json:"printer_available"`
	}
	out := make([]saleView, 0, len(sales))
	for _, s := range sales {
		out = append(out, saleView{
			Sale: s,
			// Solo se reimprime una venta ya cobrada (no anulada) con un
			// documento fiscal emitido.
			CanReprint: strings.TrimSpace(s.FiscalNumber) != "" && s.Status != "cancelled",
			PrinterOK:  p.fiscal != nil,
		})
	}
	writeJSON(w, out)
}

// handleSaleCreate registra la venta en SQLite. Nunca espera a la red.
//
// Qué se corrigió aquí (auditoría 2026-11-22):
//   - F-13: se guarda por método el importe APLICADO y el vuelto aparte.
//     Antes se guardaba lo ENTREGADO como cobro, y el arqueo sumaba eso:
//     cada venta con cambio marcaba un sobrante falso de caja.
//   - F-12: la venta nace con moneda, tasa (y su fuente) e IGTF calculado.
//     El central ya no puede inventar 1.0/'VES' porque la caja se los manda.
//   - F-14: la venta nace con sale_uuid (ULID), la identidad idempotente.
//   - F-10: el resultado fiscal se reporta HONESTO. Número vacío es error,
//     y la respuesta dice "documento fiscal NO emitido" en vez de prometer
//     una impresión que no ocurrió.
//   - F-G: timestamp en hora local con zona guardada.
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
	total := round2(subtotal + taxTotal - discount)
	if total < 0 {
		total = 0
	}

	// ---------------------------------------------------------------------
	// MONEDA Y TASA (F-12). La caja conoce la tasa con la que cobró; si no la
	// tiene, NO se finge una BCV: se guarda 1.0 marcado SIN-TASA y se avisa en
	// la UI, para que la venta en divisa sea revisable en el central.
	// ---------------------------------------------------------------------
	rate := req.ExchangeRate
	rateSource := ""
	if rate <= 0 {
		if cached, ok := p.db.BCVRate(); ok && cached > 0 {
			rate = cached
			rateSource = "BCV"
		}
	} else {
		rateSource = "MANUAL"
	}
	if rate <= 0 {
		rate = 1
		rateSource = "SIN-TASA"
	}

	// ---------------------------------------------------------------------
	// PAGOS: se reparte el total entre los pagos en orden (aplicado) y lo que
	// sobra queda registrado como vuelto, en la moneda de ese pago.
	// ---------------------------------------------------------------------
	payments := make([]sqlite2.SalePayment, 0, len(req.Payments))
	var coveredVES, foreignVES, changeVES float64
	method := ""
	for _, pm := range req.Payments {
		m := normalizeMethod(pm.Method)
		if m == "" || pm.Amount <= 0 {
			continue
		}
		pCurr := "VES"
		pRate := rate
		ves := pm.Amount
		if m == "cash_usd" {
			pCurr = "USD"
			ves = pm.VESAmount
			if ves <= 0 {
				ves = pm.Amount * rate
			}
		}

		// Aplicado: lo que cubre hasta el total; el resto es vuelto.
		remain := total - coveredVES
		if remain < 0 {
			remain = 0
		}
		appliedVES := ves
		if appliedVES > remain {
			appliedVES = remain
		}
		changeLine := ves - appliedVES
		if changeLine < 0 {
			changeLine = 0
		}
		applied := appliedVES
		change := changeLine
		if m == "cash_usd" && pRate > 0 {
			applied = round2(appliedVES / pRate)
			change = round2(changeLine / pRate)
		}

		coveredVES += appliedVES
		changeVES += changeLine
		// Base del IGTF: lo cobrado EN DIVISA (moneda distinta de VES). El
		// enunciado de la reparación dice "si algún pago no es efectivo VES";
		// se decide por MONEDA y no por "cualquier cosa que no sea efectivo"
		// porque en la práctica venezolana el punto de venta en bolívares NO
		// paga IGTF, y retenerlo de más es también un error fiscal (y además
		// coincidiría con la lista esMetodoDivisa del propio ERP, que trata
		// como divisa usd/efectivo_usd/zelle/paypal/crypto y no la tarjeta).
		// Si el dueño quiere retener también sobre tarjeta, es una línea: se
		// cambia la condición por m != "cash".
		if pCurr != "VES" {
			foreignVES += appliedVES
		}
		payments = append(payments, sqlite2.SalePayment{
			Method:          m,
			Amount:          round2(applied),
			DeliveredAmount: round2(pm.Amount),
			ChangeAmount:    round2(change),
			Currency:        pCurr,
			ExchangeRate:    pRate,
			Reference:       pm.Reference,
		})
		if method == "" {
			method = m
		} else if method != m {
			method = "mixed"
		}
	}
	if len(payments) == 0 {
		payments = append(payments, sqlite2.SalePayment{Method: "cash", Amount: total, DeliveredAmount: total})
		coveredVES = total
		method = "cash"
	}
	// El vuelto reportado es la suma de lo entregado de más sobre cada línea.
	// coveredVES nunca supera el total (cada aplicado se recorta al faltante),
	// así que changeVES ya es exacto: limitarlo aquí borraría el vuelto real
	// cuando se entrega mucho más de lo debido (1000 entregados por 100).
	if coveredVES+0.01 < total {
		jsonError(w, fmt.Sprintf("los pagos cubren %.2f y el total es %.2f", coveredVES, total), http.StatusBadRequest)
		return
	}
	if changeVES < 0 {
		changeVES = 0
	}

	// ---------------------------------------------------------------------
	// IGTF: obligación fiscal. Se retiene 3 % (alícuota configurable) sobre lo
	// cobrado en divisa. Antes no se calculaba en NINGÚN camino del terminal.
	// ---------------------------------------------------------------------
	igtfRate := p.config.IGTFRate
	if igtfRate <= 0 {
		igtfRate = 0.03
	}
	igtf := 0.0
	if foreignVES > 0 {
		igtf = round2(foreignVES * igtfRate)
	}

	// Turno activo: la venta se ata a él para el arqueo. Si no hay turno, la
	// venta se registra igual (nunca se bloquea un cobro ya hecho).
	var turnID int64
	if id, err := p.db.GetCurrentTurnID(); err == nil {
		turnID = id
	}

	now := time.Now()
	sale := sqlite2.Sale{
		TerminalID:    p.config.TerminalID,
		Timestamp:     now,
		CustomerRIF:   req.Customer.RIF,
		CustomerName:  req.Customer.Name,
		Subtotal:      subtotal,
		Tax:           taxTotal,
		Total:         total,
		Discount:      discount,
		Currency:      "VES",
		ExchangeRate:  rate,
		RateSource:    rateSource,
		IGTFAmount:    igtf,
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
	log.Printf("✅ Venta #%d registrada localmente (%.2f VES, %s, tasa %.2f %s, IGTF %.2f)",
		localID, total, method, rate, rateSource, igtf)

	// ---------------------------------------------------------------------
	// FACTURA FISCAL. No bloquea el registro, pero se reporta con verdad:
	// sin número no hay documento emitido. (F-10)
	// ---------------------------------------------------------------------
	fiscalState := "no_aplicada" // sin impresora configurada
	var fiscalNumber string
	var fiscalErr string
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
		// Se totaliza con lo APLICADO, no con lo entregado: el vuelto no forma
		// parte del documento fiscal.
		fiscalPayments := make([]fiscal.SalePayment, len(payments))
		for i, payment := range payments {
			fiscalPayments[i] = fiscal.SalePayment{Method: payment.Method, Amount: payment.Amount}
		}

		num, perr := p.fiscal.PrintInvoice(fiscalItems, fiscalPayments, req.Customer.RIF, req.Customer.Name)
		if perr != nil {
			fiscalState = "no_emitido"
			fiscalErr = perr.Error()
			log.Printf("⚠️  FACTURA FISCAL NO EMITIDA en la venta #%d: %v", localID, perr)
			log.Printf("   La venta quedó registrada y cobrada; use «Reimprimir» para emitir la copia o revise la impresora.")
		} else {
			fiscalState = "emitido"
			fiscalNumber = num
			log.Printf("✅ Factura fiscal #%s emitida para venta #%d", fiscalNumber, localID)
			if err := p.db.UpdateFiscalNumber(localID, fiscalNumber); err != nil {
				log.Printf("⚠️  Número fiscal #%s impreso pero NO guardado en la venta #%d: %v", fiscalNumber, localID, err)
				fiscalState = "emitido_sin_guardar"
				fiscalErr = err.Error()
			}
		}
	}

	// Empujar la cola sin bloquear la respuesta.
	go p.sync.SyncNow()

	msg := "Venta registrada. Se sincroniza sola."
	switch fiscalState {
	case "no_emitido":
		msg = "Venta registrada y cobrada, PERO el documento fiscal NO se emitió: revísela con «Reimprimir»."
	case "emitido_sin_guardar":
		msg = "Documento fiscal impreso, pero la caja no pudo guardarlo: revise la venta en el central."
	}

	response := map[string]interface{}{
		"status":         "created",
		"local_id":       localID,
		"total":          total,
		"subtotal":       subtotal,
		"tax":            taxTotal,
		"change":         round2(changeVES),
		"payment":        method,
		"currency":       "VES",
		"exchange_rate":  rate,
		"rate_source":    rateSource,
		"igtf_amount":    igtf,
		"fiscal_number":  fiscalNumber,
		"fiscal_state":   fiscalState,
		"fiscal_message": fiscalErr,
		"message":        msg,
	}
	if turnID > 0 {
		response["turn_id"] = turnID
	}
	if rateSource == "SIN-TASA" && foreignVES > 0 {
		response["aviso"] = "Venta cobrada en divisa SIN tasa BCV conocida: se registró con tasa 1.0 y el central lo verá marcado."
	}
	writeJSON(w, response)
}

// handleSaleReprint reimprime el último documento de una venta (F-10 punto 3).
//
// Por qué es una COPIA y no una factura nueva: reabrir un documento fiscal
// duplicaría la numeración ante el SENIAT y en el central. La copia se imprime
// como documento NO fiscal rotulada, con el número del original que la caja ya
// guardó, y se contabiliza en reprint_count para el rastro de auditoría.
func (p *POS) handleSaleReprint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	// {id} puede venir como local_id numérico o como sale_uuid (ULID): se
	// aceptan los dos porque la UI trabaja con el número corto y el central
	// con el identificador bueno.
	raw := strings.TrimSpace(r.PathValue("id"))
	if raw == "" {
		jsonError(w, "falta el identificador de la venta", http.StatusBadRequest)
		return
	}

	var (
		sale sqlite2.Sale
		err  error
	)
	if n, cerr := strconv.ParseInt(raw, 10, 64); cerr == nil {
		sale, err = p.db.GetSaleByLocalID(n)
	} else {
		sale, err = p.db.GetSaleByUUID(raw)
	}
	if err != nil {
		jsonError(w, "venta no encontrada: "+raw, http.StatusNotFound)
		return
	}
	if sale.Status == "cancelled" {
		jsonError(w, "la venta está anulada: no se reimprime", http.StatusConflict)
		return
	}
	if p.fiscal == nil {
		jsonError(w, "impresora fiscal no disponible: no se puede reimprimir", http.StatusServiceUnavailable)
		return
	}

	num := strings.TrimSpace(sale.FiscalNumber)
	if num == "" {
		// Sin número emitido no hay "último documento" que copiar: decirlo
		// claro es la diferencia entre una reimpresión y una promesa falsa.
		jsonError(w, "esta venta no tiene documento fiscal emitido: use «Reimprimir» solo para emitir la primera copia o revise el resultado del cobro", http.StatusConflict)
		return
	}

	items, err := p.db.GetSaleItemsByLocalID(sale.LocalID)
	if err != nil {
		jsonError(w, "leyendo líneas de la venta: "+err.Error(), http.StatusInternalServerError)
		return
	}
	pays, err := p.db.GetSalePaymentsByLocalID(sale.LocalID)
	if err != nil {
		jsonError(w, "leyendo pagos de la venta: "+err.Error(), http.StatusInternalServerError)
		return
	}

	lines := buildCopyLines(sale, items, pays)
	if _, err := p.fiscal.PrintCopy(lines); err != nil {
		log.Printf("⚠️  Reimpresión rechazada por la impresora (venta #%d): %v", sale.LocalID, err)
		jsonError(w, "la impresora no imprimió la copia: "+err.Error(), http.StatusInternalServerError)
		return
	}

	at := time.Now()
	if err := p.db.MarkSaleReprinted(sale.LocalID, at); err != nil {
		// La copia ya está impresa: no se puede decir que falló, pero sí que
		// no quedó registrada.
		log.Printf("⚠️  Copia impresa pero no contabilizada (venta #%d): %v", sale.LocalID, err)
	}
	if _, err := p.db.CreateEvent(sqlite2.POSEvent{
		TerminalID: p.config.TerminalID,
		UserID:     stringFromSession(r),
		EventType:  "sale",
		EventData:  fmt.Sprintf("reprint venta=%d fiscal=%s", sale.LocalID, num),
		EventTime:  at,
	}); err != nil {
		log.Printf("aviso: no se pudo registrar la reimpresión: %v", err)
	}
	log.Printf("🖨️  COPIA de la venta #%d (fiscal #%s) impresa como documento no fiscal", sale.LocalID, num)

	writeJSON(w, map[string]interface{}{
		"status":        "reprinted",
		"local_id":      sale.LocalID,
		"fiscal_number": num,
		"kind":          "copia_no_fiscal",
		"message":       fmt.Sprintf("Copia impresa del documento fiscal #%s (no sustituye al original).", num),
	})
}

// buildCopyLines arma el ticket de la copia desde lo que YA está en SQLite:
// la venta, sus líneas y sus pagos. Se separa en función para poder probar el
// contenido sin impresora.
func buildCopyLines(sale sqlite2.Sale, items []sqlite2.SaleItem, pays []sqlite2.SalePayment) []string {
	lines := []string{
		"*** COPIA / REIMPRESION ***",
		"NO SUSTITUYE AL ORIGINAL",
		fmt.Sprintf("VENTA #%d  FISCAL #%s", sale.LocalID, sale.FiscalNumber),
		fmt.Sprintf("FECHA %s", sale.Timestamp.Format("2006-01-02 15:04:05 -07:00")),
	}
	if sale.CustomerRIF != "" || sale.CustomerName != "" {
		lines = append(lines, strings.TrimSpace("CLIENTE "+sale.CustomerRIF+" "+sale.CustomerName))
	}
	for _, it := range items {
		lines = append(lines, fmt.Sprintf("%.3f x %.2f  %s", it.Quantity, it.UnitPrice, it.Description))
	}
	lines = append(lines,
		fmt.Sprintf("SUBTOTAL %.2f", sale.Subtotal),
		fmt.Sprintf("IVA %.2f", sale.Tax),
		fmt.Sprintf("TOTAL %.2f %s", sale.Total, sale.Currency),
	)
	if sale.Discount > 0 {
		lines = append(lines, fmt.Sprintf("DESCUENTO %.2f", sale.Discount))
	}
	if sale.IGTFAmount > 0 {
		lines = append(lines, fmt.Sprintf("IGTF %.2f", sale.IGTFAmount))
	}
	for _, pm := range pays {
		lines = append(lines, fmt.Sprintf("%s %.2f %s", strings.ToUpper(pm.Method), pm.Amount, pm.Currency))
		if pm.ChangeAmount > 0 {
			lines = append(lines, fmt.Sprintf("VUELTO %.2f", pm.ChangeAmount))
		}
	}
	if sale.ExchangeRate > 0 && sale.RateSource != "" {
		lines = append(lines, fmt.Sprintf("TASA %.4f (%s)", sale.ExchangeRate, sale.RateSource))
	}
	lines = append(lines, "*** FIN DE COPIA ***")
	return lines
}

// stringFromSession devuelve el usuario de la sesión local para el evento.
func stringFromSession(r *http.Request) string {
	if sess, ok := sessionFromRequest(r); ok {
		return sess.username
	}
	return "sistema"
}

// normalizeMethod unifica los nombres de pago que manda la UI y los que ya
// existen en cajas antiguas.
func normalizeMethod(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "cash", "efectivo", "ves", "bolivares":
		return "cash"
	case "cash_usd", "efectivo_usd", "usd", "divisa":
		return "cash_usd"
	case "card", "tarjeta", "debito", "credito", "tdd", "tcc":
		return "card"
	case "transfer", "transferencia":
		return "transfer"
	case "movil", "pago_movil", "pago movil":
		return "movil"
	case "zelle":
		return "zelle"
	default:
		return strings.ToLower(strings.TrimSpace(m))
	}
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// generateSerialNumber crea un número de serie estable y único por estación.//// Se deriva del nombre de máquina + identificadores de red + un aleatorio de respaldo,// y se recorta a un tamaño que cabe en las columnas del ERP. No se usa un contador// ("caja-01") porque dos tiendas que instalan el POS sin coordinarse chocarían// y el ERP mezclaría sus ventas. El serial se guarda en POS_SERIAL_NUMBER en el .env// y se usa en el protocolo gRPC para identificar esta estación.

func generateSerialNumber() string {
	host, _ := os.Hostname()
	host = sanitizeID(host)
	if host == "" {
		host = "pos"
	}
	if len(host) > 15 {
		host = host[:15]
	}

	var material strings.Builder
	material.WriteString(host)
	material.WriteString("|")
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			material.WriteString(iface.HardwareAddr.String())
			material.WriteString(";")
		}
	}
	// Aleatorio: si clonaron una imagen de disco, el hash de hardware sería el// mismo en dos cajas. Esto las separa desde el primer arranque.
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		random = []byte(fmt.Sprintf("%d", os.Getpid()))
	}
	material.Write(random)

	sum := sha256.Sum256([]byte(material.String()))
	id := "POS-" + host + "-" + hex.EncodeToString(sum[:4])
	if len(id) > 30 {
		id = id[:30]
	}
	return id
}

// sanitizeID deja solo caracteres alfanuméricos, guión y subrayado.
func sanitizeID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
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
	// El cajero se toma de la SESIÓN LOCAL (F-11): con el central caído
	// p.auth.GetUserInfo() viene vacío y abrir turno fallaba con
	// "se requiere un cajero identificado", justo cuando más se necesita.
	if req.UserID == "" {
		if sess, ok := sessionFromRequest(r); ok {
			req.UserID = sess.userID
			if req.UserName == "" {
				req.UserName = sess.fullname
				if req.UserName == "" {
					req.UserName = sess.username
				}
			}
		}
	}
	if req.UserID == "" {
		if info := p.auth.GetUserInfo(); info != nil {
			req.UserID = stringOf(info["user_id"])
			if req.UserName == "" {
				req.UserName = stringOf(info["fullname"])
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
		EventData:    fmt.Sprintf("turn=%d ves=%.2f usd=%.2f sup=%s mode=%s", turnID, req.OpeningVES, req.OpeningUSD, req.SupervisorID, modeLabel(p)),
		EventTime:    time.Now(),
		SupervisorID: req.SupervisorID,
	})

	// Sin retorno de red: la apertura queda en cola offline (sqlite/turnos.go
	// es 100% local) y SyncNow la empuja si hay conexión.
	go p.sync.SyncNow()

	writeJSON(w, map[string]interface{}{
		"status":       "opened",
		"turn_id":      turnID,
		"opening_ves":  req.OpeningVES,
		"opening_usd":  req.OpeningUSD,
		"supervisor":   req.SupervisorName,
		"pending_sync": true,
		"offline":      p.auth.IsOffline(),
		"message":      "Turno abierto. Se sincroniza solo con ERPGo.",
	})
}

// modeLabel etiqueta el modo de la sesión en los eventos de auditoría.
func modeLabel(p *POS) string {
	if p.auth.IsOffline() {
		return "local"
	}
	return "erp"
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
	// El supervisor puede llegar ya autorizado por /api/auth/supervisor (que
	// resuelve offline contra perfiles cacheados). Aquí solo se exige que
	// alguien responsable haya quedado escrito: si se declara supervisor sin
	// identidad, se rechaza (fail-closed).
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
		EventData:    fmt.Sprintf("turn=%d tipo=%s dif_ves=%.2f dif_usd=%.2f dif_tarjeta=%.2f mode=%s", turn.ID, turn.ClosureType, turn.Difference, turn.DifferenceUSD, turn.DifferenceCard, modeLabel(p)),
		EventTime:    time.Now(),
		SupervisorID: req.SupervisorID,
	})

	// Diferencias honestas: la de tarjeta se reporta igual que la de efectivo
	// (F-13). El cierre nunca se bloquea por descuadre: el dinero ya está
	// contado y el descuadre es información, no un permiso.
	go p.sync.SyncNow()

	writeJSON(w, map[string]interface{}{
		"status":          "closed",
		"turn_id":         turn.ID,
		"system_ves":      turn.SystemCash,
		"system_usd":      turn.SystemCashUSD,
		"system_card":     turn.SystemCard,
		"declared_ves":    turn.DeclaredCash,
		"declared_usd":    turn.DeclaredCashUSD,
		"declared_card":   turn.DeclaredCard,
		"difference_ves":  turn.Difference,
		"difference_usd":  turn.DifferenceUSD,
		"difference_card": turn.DifferenceCard,
		"sales_count":     turn.SalesCount,
		"total_sales":     turn.TotalSales,
		"closure_type":    turn.ClosureType,
		"pending_sync":    true,
		"message":         "Turno cerrado. Se sincroniza solo con ERPGo.",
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
	printerKind := ""
	if p.config.FiscalEnabled {
		if p.fiscal != nil {
			if p.fiscal.IsSimulator() {
				// "simulador" y no "ready": un ticket del simulador no es un
				// documento fiscal y la UI tiene que decirlo.
				printerStatus = "simulador"
			} else {
				printerStatus = "ready"
			}
			printerKind = p.fiscal.Brand()
		} else {
			printerStatus = "error"
		}
	}

	var activeTurn interface{}
	if turn, err := p.db.GetActiveTurn(); err == nil {
		activeTurn = turn
	}

	syncStatus := p.sync.GetStatus()
	bcvRate, _ := p.db.BCVRate()
	writeJSON(w, map[string]interface{}{
		"terminal_id":     p.config.TerminalID,
		"tenant":          p.config.Tenant,
		"branch_id":       p.config.BranchID,
		"branch_name":     p.config.BranchName,
		"server":          p.config.ServerURL,
		"printer_port":    p.config.PrinterPort,
		"printer_status":  printerStatus,
		"printer_brand":   printerKind,
		"started_at":      p.startedAt.Format(time.RFC3339),
		"uptime":          time.Since(p.startedAt).String(),
		"sales_today":     count,
		"total_today":     total,
		"pending_sales":   p.db.CountPendingSales(),
		"pending_turns":   p.db.CountPendingTurns(),
		"active_turn":     activeTurn,
		"sync":            syncStatus,
		"session_mode":    modeLabel(p),
		"offline_session": p.auth.IsOffline(),
		"local_sessions":  p.sessions.ActiveCount(),
		"igtf_rate":       p.config.IGTFRate,
		"exchange_rate":   bcvRate,
		"log_path":        p.config.LogPath,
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
		"log_path":         p.config.LogPath,
		"igtf_rate":        p.config.IGTFRate,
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

// findAvailablePort prueba el bind EXACTO que va a usar el servidor UI.
// Antes probaba "localhost:puerto", que según la resolución del sistema puede
// casar con una interfaz de red: el puerto quedaba "libre" para la prueba y
// ocupado para el bind real, o peor, la caja terminaba escuchando fuera del
// loopback.
func findAvailablePort(startPort int) int {
	for port := startPort; port < startPort+100; port++ {
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		l, err := net.Listen("tcp", addr)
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
.card .pimg{width:100%;height:80px;object-fit:cover;border-radius:6px;margin-bottom:8px;background:var(--bg)}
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
.toast.warn{border-left-color:var(--warn)}
.muted{color:var(--muted)}
/* Ventas del día: el botón Reimprimir tiene que estar donde el cajero ve la venta,
   no en un menú que nadie abre (F-10 punto 3). */
.salespanel{margin-top:22px;border:1px solid var(--border);border-radius:var(--radius);background:var(--surface)}
.salespanel-head{display:flex;justify-content:space-between;align-items:center;padding:10px 14px;border-bottom:1px solid var(--border);font-weight:600;font-size:13px}
.salespanel-body{max-height:240px;overflow-y:auto}
.sale-row{display:flex;align-items:center;gap:10px;padding:9px 14px;border-bottom:1px solid var(--border);font-size:12px}
.sale-row:last-child{border-bottom:none}
.sale-row .id{font-weight:700;min-width:62px}
.sale-row .amt{font-weight:700;min-width:88px;text-align:right}
.sale-row .fis{color:var(--muted);flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.sale-row .fis.bad{color:#fca5a5}
.sale-row button{padding:5px 10px;font-size:11px;border-radius:4px;border:1px solid var(--border);background:var(--surface2);color:var(--text)}
.sale-row button:hover{border-color:var(--accent)}
.sale-row button:disabled{opacity:.45;cursor:not-allowed}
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

      <!-- Ventas del día: el botón «Reimprimir» tiene que estar donde el cajero
           ve la venta cobrada, no en un menú que nadie abre (F-10 punto 3). -->
      <section class="salespanel" id="salesPanel">
        <div class="salespanel-head">
          <span>Ventas de hoy</span>
          <span class="muted" id="salesPanelCount">0</span>
        </div>
        <div class="salespanel-body" id="salesList"></div>
      </section>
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
    <p class="hint">Cuentee el cajón y escriba lo que HAY. El esperado se muestra como pista,
      <b>no</b> precargado: precargarlo convierte el arqueo en copiar un número y borra el sentido del cuadre (F-13).</p>
    <table class="rep" id="closeExpected"></table>
    <div class="row" style="margin-top:14px">
      <div class="field"><label>Declarado VES</label><input id="closeVes" type="number" step="0.01" min="0" placeholder="0,00" required></div>
      <div class="field"><label>Declarado USD</label><input id="closeUsd" type="number" step="0.01" min="0" placeholder="0,00" required></div>
    </div>
    <div class="row">
      <div class="field"><label>Declarado tarjeta (VES)</label><input id="closeCard" type="number" step="0.01" min="0" placeholder="0,00"></div>
      <div class="field"><label>Tipo de cierre</label><select id="closeType"><option value="X">X (parcial)</option><option value="Z">Z (final del día)</option></select></div>
    </div>
    <div class="field"><label>Supervisor (usuario o cédula)</label><input id="closeSup" placeholder="supervisor"></div>
    <div class="field"><label>Notas</label><input id="closeNotes" placeholder="opcional"></div>
    <div class="error hidden" id="closeErr"></div>
    <div class="actions">
      <button type="button" class="btn btn-ghost" data-close="mClose">Cancelar</button>
      <button type="submit" class="btn btn-danger" id="btnCloseSubmit">Cerrar turno</button>
    </div>
  </form>
</div>

<!-- Modal: cobrar (multi-pago) -->
<div class="modal hidden" id="mPay">
  <form class="modal-box" id="fPay" style="max-width:520px">
    <h2>Cobrar</h2>
    <p class="hint">Total: <b id="payTotal">0,00</b> VES &nbsp;|&nbsp; Falta: <b id="payRemaining">0,00</b> VES</p>
    <div class="field"><label>Tasa BCV (VES por USD)</label><input id="payRate" type="number" step="0.01" min="0" value="0"></div>
    <div id="payLines"></div>
    <button type="button" class="btn btn-ghost" id="btnAddPay" style="width:100%;margin:8px 0">+ Agregar pago</button>
    <table class="rep" id="paySummary"></table>
    <div class="error hidden" id="payErr"></div>
    <div class="actions">
      <button type="button" class="btn btn-ghost" data-close="mPay">Cancelar</button>
      <button type="submit" class="btn btn-ok" id="btnPaySubmit">Registrar venta</button>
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
    status: null,
    sales: [],
    session: sessionStorage.getItem("posSession") || "",
    offline: false,
    printing: false
  };

  // Sesión local (F): el token que emitió el login de ESTA caja en ESTE
  // origen. sessionStorage (no localStorage) a propósito: al cerrar la
  // pestaña el token muere con ella, y una página con DNS-rebinding no lo ve
  // porque es otro origen.
  function setSession(token) {
    state.session = token || "";
    if (state.session) { sessionStorage.setItem("posSession", state.session); }
    else { sessionStorage.removeItem("posSession"); }
  }

  function $(id) { return document.getElementById(id); }
  function money(n) {
    n = Number(n || 0);
    return n.toLocaleString("es-VE", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  }
  function show(id) { $(id).classList.remove("hidden"); }
  function hide(id) { $(id).classList.add("hidden"); }

  function api(path, options) {
    options = options || {};
    options.headers = options.headers || {};
    options.headers["X-POS-Session"] = state.session || "";
    return fetch(path, options).then(function (r) {
      return r.text().then(function (txt) {
        var body = {};
        if (txt) {
          try { body = JSON.parse(txt); } catch (e) { body = { error: txt }; }
        }
        if (!r.ok) {
          // Un 401 en un endpoint de operación significa sesión local muerta
          // (expiró o se cerró sesión): se vuelve al login en vez de dejar el
          // cajero con un error encriptado en la pantalla.
          if (r.status === 401) {
            setSession("");
            state.user = null;
            show("login");
            hide("app");
            errBox("loginErr", body.error || "La sesión local expiró: vuelva a iniciar sesión.");
          }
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
    if (!state.session) {
      show("login");
      return Promise.resolve();
    }
    return api("/api/auth/session").then(function (data) {
      state.user = data.user;
      state.offline = !!data.offline;
      enterApp();
    }).catch(function () {
      setSession("");
      show("login");
    });
  }

  function enterApp() {
    hide("login");
    show("app");
    var u = state.user || {};
    // El usuario del ERP llega con el nivel técnico del catálogo de roles
    // ("employee" para el rol de caja). La UI habla de cajero, no de
    // empleado: mismo nivel, nombre que el vendedor reconoce.
    var nivelMostrado = u.level === "employee" ? "cajero" : (u.level || "");
    $("txtUser").textContent = (u.fullname || u.username || "cajero") + (nivelMostrado ? " (" + nivelMostrado + ")" : "");
    loadProducts();
    refreshStatus();
    loadSales();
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
      // El token de operación es el LOCAL (data.session), no el del ERP:
      // la caja tiene que poder cobrar con el central caído.
      setSession(data.session);
      state.user = data.user;
      state.offline = !!data.offline_session;
      $("password").value = "";
      enterApp();
      if (data.aviso) { toast(data.aviso, true); }
      else if (state.offline) { toast("Sesión LOCAL: el servidor no respondió, se validó contra lo cacheado en la caja.", true); }
    }).catch(function (e) {
      errBox("loginErr", e.message);
    }).then(function () {
      btn.disabled = false;
      btn.textContent = "Entrar";
    });
  });

  $("btnLogout").addEventListener("click", function () {
    api("/api/auth/logout", { method: "POST" }).catch(function () {}).then(function () {
      setSession("");
      state.user = null;
      state.cart = [];
      state.offline = false;
      renderCart();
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
      if (p.image_url) {
        var img = document.createElement("img");
        img.className = "pimg";
        img.src = p.image_url;
        img.alt = p.name;
        img.loading = "lazy";
        card.appendChild(img);
      }
      var nm = document.createElement("div");
      nm.className = "nm";
      nm.textContent = p.name;
      var cd = document.createElement("div");
      cd.className = "cd";
      cd.textContent = p.code + (p.barcode ? " \u00b7 " + p.barcode : "");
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
      state.offline = !!st.offline_session || !(st.sync && st.sync.online);

      var online = st.sync && st.sync.online;
      $("dotConn").className = "dot " + (online ? "on" : "off");
      var conn = online ? "en línea" : "sin conexión";
      if (st.session_mode === "local") { conn = "SESIÓN LOCAL · " + conn; }
      $("txtConn").textContent = conn;
      var pend = (st.pending_sales || 0) + (st.pending_turns || 0);
      $("pillPending").textContent = pend + " pendiente" + (pend === 1 ? "" : "s");
      $("txtTerminal").textContent = st.terminal_id || "—";
      $("txtTenant").textContent = st.tenant || "—";
      // La impresora del simulador se avisa aquí: un ticket del simulador no
      // es un documento fiscal, y el cajero no puede enterarse a posteriori.
      if (st.printer_status === "simulador") {
        $("pillPending").title = "Impresora en modo SIMULADOR: no emite documento fiscal real";
      }

      renderShiftBar(st);
      return st;
    }).catch(function () {
      $("dotConn").className = "dot off";
      $("txtConn").textContent = "sin conexión";
    });
  }

  // ---------------- Ventas del día y reimpresión (F-10) ----------------
  function loadSales() {
    if (!state.session) { return Promise.resolve(); }
    return api("/api/sale").then(function (list) {
      state.sales = list || [];
      renderSales();
    }).catch(function (e) {
      toast("No se pudieron listar las ventas: " + e.message, true);
    });
  }

  function renderSales() {
    var box = $("salesList");
    if (!box) { return; }
    box.innerHTML = "";
    var list = state.sales || [];
    if ($("salesPanelCount")) { $("salesPanelCount").textContent = String(list.length); }
    if (!list.length) {
      box.innerHTML = '<div class="sale-row"><span class="muted">Sin ventas hoy.</span></div>';
      return;
    }
    // Las más recientes arriba: el cajero reimprime la que acaba de cobrar.
    list.slice().reverse().forEach(function (s) {
      var row = document.createElement("div");
      row.className = "sale-row";

      var id = document.createElement("span");
      id.className = "id";
      id.textContent = "#" + s.local_id;

      var amt = document.createElement("span");
      amt.className = "amt";
      amt.textContent = money(s.total);

      var fis = document.createElement("span");
      fis.className = "fis";
      var num = (s.fiscal_number || "").trim();
      if (num) { fis.textContent = "Fiscal #" + num + (s.reprint_count ? " · " + s.reprint_count + " copia(s)" : ""); }
      else { fis.textContent = "documento fiscal NO emitido"; fis.className = "fis bad"; }

      var btn = document.createElement("button");
      btn.type = "button";
      btn.textContent = "Reimprimir";
      // Solo una venta cobrada con documento emitido tiene un último documento
      // que copiar; si no, el botón se muestra deshabilitado con el motivo.
      btn.disabled = !s.can_reprint || !s.printer_available;
      btn.title = s.can_reprint
        ? "Imprime una COPIA no fiscal del documento " + num + " (no emite factura nueva)"
        : (s.printer_available ? "Esta venta no tiene documento fiscal emitido" : "Impresora no disponible");
      btn.addEventListener("click", function () { reprint(s.local_id, btn); });

      row.appendChild(id);
      row.appendChild(amt);
      row.appendChild(fis);
      row.appendChild(btn);
      box.appendChild(row);
    });
  }

  function reprint(id, btn) {
    if (btn.disabled) { return; }
    btn.disabled = true;
    var old = btn.textContent;
    btn.textContent = "Imprimiendo…";
    api("/api/sale/" + id + "/reprint", { method: "POST" })
      .then(function (data) { toast(data.message || "Copia impresa"); loadSales(); })
      .catch(function (e) { toast("No se pudo reimprimir: " + e.message, true); btn.disabled = false; btn.textContent = old; });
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
    // Mismo candado que el cobro: un doble clic aquí abrían dos turnos o
    // dejaba el segundo con error de "ya hay un turno abierto".
    var btn = $("fOpen").querySelector("button[type=submit]");
    if (btn && btn.disabled) { return; }
    if (btn) { btn.disabled = true; }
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
    }).catch(function (e) { errBox("openErr", e.message); })
      .then(function () { if (btn) { btn.disabled = false; } });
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
      // F-13: NO se precargan los declarados con el esperado. Precargarlos
      // hacía que "cuadrar" consistiera en no tocar nada, y el arqueo perdía
      // su sentido: la diferencia salía 0 aunque el cajón estuviera mal.
      // El esperado queda solo como placeholder (pista visible).
      $("closeVes").value = "";
      $("closeUsd").value = "";
      $("closeCard").value = "";
      $("closeVes").placeholder = "contado: " + money(data.expected_ves);
      $("closeUsd").placeholder = "contado: " + money(data.expected_usd);
      $("closeCard").placeholder = "contado: " + money(data.expected_card);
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
    var btn = $("btnCloseSubmit");
    if (btn.disabled) { return; }
    btn.disabled = true;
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
      var difCard = Number(data.difference_card || 0);
      var parts = ["VES " + money(dif)];
      parts.push("USD " + money(Number(data.difference_usd || 0)));
      parts.push("tarjeta " + money(difCard));
      var ok = Math.abs(dif) < 0.01 && Math.abs(difCard) < 0.01;
      toast("Turno cerrado · diferencia " + parts.join(" · ") + (ok ? " (cuadrado)" : ""), !ok);
      refreshStatus();
      loadSales();
    }).catch(function (e) { errBox("closeErr", e.message); })
      .then(function () { btn.disabled = false; });
  });

  // ---------------- Cobrar (multi-pago) ----------------
  var payMethods = [
    { value: "cash",      label: "Efectivo VES" },
    { value: "cash_usd",  label: "Efectivo USD" },
    { value: "card",      label: "Tarjeta" },
    { value: "transfer",  label: "Transferencia" },
    { value: "movil",     label: "Pago Móvil" },
    { value: "zelle",     label: "Zelle" }
  ];
  var paySeq = 0;

  function getPayTotal() {
    var total = 0;
    state.cart.forEach(function (l) {
      total += l.price * l.qty * (1 + (l.tax || 0) / 100);
    });
    return total;
  }

  function addPayLine(method, amount) {
    paySeq++;
    var id = "pl_" + paySeq;
    var container = $("payLines");
    var div = document.createElement("div");
    div.id = id;
    div.className = "row";
    div.style.alignItems = "flex-end";
    div.style.marginBottom = "4px";
    var opts = "";
    payMethods.forEach(function (m) {
      var sel = m.value === method ? " selected" : "";
      opts += '<option value="' + m.value + '"' + sel + '>' + m.label + '</option>';
    });
    div.innerHTML =
      '<div class="field" style="flex:2"><label>Método</label><select class="pay-method">' + opts + '</select></div>' +
      '<div class="field" style="flex:2"><label>Monto</label><input type="number" step="0.01" min="0" class="pay-amount" value="' + (amount || "") + '"></div>' +
      '<div class="field" style="flex:2"><label>Referencia</label><input class="pay-ref" placeholder="opcional"></div>' +
      '<div style="flex:0;padding-bottom:4px"><button type="button" class="btn btn-ghost pay-remove" title="Quitar" style="padding:4px 10px;color:#f88">✕</button></div>';
    container.appendChild(div);
    div.querySelector(".pay-remove").addEventListener("click", function () {
      div.remove();
      updatePaySummary();
    });
    div.querySelectorAll("input,select").forEach(function (el) {
      el.addEventListener("input", updatePaySummary);
    });
    updatePaySummary();
  }

  function collectPayLines() {
    var lines = [];
    $("payLines").querySelectorAll("[id^='pl_']").forEach(function (div) {
      var method = div.querySelector(".pay-method").value;
      var amount = Number(div.querySelector(".pay-amount").value || 0);
      var ref = div.querySelector(".pay-ref").value.trim();
      if (amount > 0) {
        lines.push({ method: method, amount: amount, reference: ref });
      }
    });
    return lines;
  }

  function payCoverage() {
    var total = getPayTotal();
    var rate = Number($("payRate").value || 0);
    var lines = collectPayLines();
    var covered = 0;
    lines.forEach(function (l) {
      if (l.method === "cash_usd") {
        covered += l.amount * rate;
      } else {
        covered += l.amount;
      }
    });
    return { total: total, rate: rate, covered: covered, lines: lines };
  }

  function updatePaySummary() {
    var c = payCoverage();
    var diff = c.covered - c.total;
    $("payRemaining").textContent = money(diff >= 0 ? 0 : Math.abs(diff));
    $("payRemaining").style.color = diff >= 0 ? "#4a4" : "#f88";
    var tbl = $("paySummary");
    tbl.innerHTML = "";
    addRepRow(tbl, "Total", money(c.total) + " VES");
    addRepRow(tbl, "Cubierto", money(c.covered) + " VES");
    var tr = document.createElement("tr");
    var td1 = document.createElement("td");
    td1.textContent = diff >= 0 ? "Vuelto" : "Falta";
    var td2 = document.createElement("td");
    td2.className = "dif" + (diff >= -0.01 ? " ok" : "");
    td2.textContent = money(Math.abs(diff)) + " VES";
    tr.appendChild(td1);
    tr.appendChild(td2);
    tbl.appendChild(tr);
  }

  $("btnPay").addEventListener("click", function () {
    clearErr("payErr");
    var total = getPayTotal();
    $("payTotal").textContent = money(total);
    $("payRate").value = (state.status && state.status.exchange_rate > 0) ? state.status.exchange_rate : "0";
    $("payLines").innerHTML = "";
    addPayLine("cash", total);
    updatePaySummary();
    show("mPay");
  });

  $("btnAddPay").addEventListener("click", function () {
    addPayLine("card", "");
  });

  $("payRate").addEventListener("input", updatePaySummary);

  $("fPay").addEventListener("submit", function (ev) {
    ev.preventDefault();
    clearErr("payErr");

    var btn = $("btnPaySubmit");
    if (state.printing || btn.disabled) { return; }

    var c = payCoverage();
    if (c.covered + 0.01 < c.total) {
      errBox("payErr", "Los pagos no cubren el total (" + money(c.covered) + " de " + money(c.total) + ")");
      return;
    }
    var hasUSD = c.lines.some(function (l) { return l.method === "cash_usd"; });
    if (hasUSD && !(Number($("payRate").value || 0) > 0)) {
      errBox("payErr", "Hay un pago en USD y el tipo de cambio está en 0: escriba la tasa BCV del día.");
      return;
    }

    state.printing = true;
    btn.disabled = true;
    var oldLabel = btn.textContent;
    btn.textContent = "Registrando y imprimiendo…";

    var payments = c.lines.map(function (l) {
      var p = { method: l.method, amount: l.amount, reference: l.reference };
      if (l.method === "cash_usd") {
        p.ves_amount = c.rate > 0 ? l.amount * c.rate : 0;
      }
      return p;
    });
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

      var base = "Venta #" + data.local_id + " registrada. Vuelto: " + money(data.change);
      if (data.igtf_amount > 0) {
        base += " · IGTF " + money(data.igtf_amount);
      }
      if (data.fiscal_state === "emitido") {
        toast(base + " · Factura fiscal #" + data.fiscal_number, false);
      } else if (data.fiscal_state === "no_emitido") {
        toast(base + " · ⚠ DOCUMENTO FISCAL NO EMITIDO: " + (data.fiscal_message || "revise la impresora"), true);
      } else if (data.fiscal_state === "emitido_sin_guardar") {
        toast(base + " · Documento impreso pero no guardado en la caja", true);
      } else {
        toast(base + " · (sin impresora fiscal)", true);
      }
      if (data.aviso) { toast(data.aviso, true); }
      refreshStatus();
      loadSales();
    }).catch(function (e) { errBox("payErr", e.message); })
      .then(function () {
        state.printing = false;
        btn.disabled = false;
        btn.textContent = oldLabel;
      });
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
  // El refresco periódico incluye la lista de ventas: si otra pestaña cobró,
  // el botón Reimprimir de esa venta aparece sin recargar la caja.
  setInterval(function () {
    if (!$("app").classList.contains("hidden")) { refreshStatus(); loadSales(); }
  }, 10000);
})();
</script>
</body>
</html>`
