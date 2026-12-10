// Package grpc2 — sincronización en segundo plano de la caja con ERPGo.
//
// Diseño offline-first:
//   - La venta se escribe primero en SQLite y se responde al cajero.
//   - La subida es asíncrona; si no hay red, la cola espera.
//   - Al reconectar se certifica la identidad (GET /api/pos/ping) y después se
//     vacía la cola: primero los TURNOS (apertura/cierre) y luego las ventas.
//     El orden importa: RRHH necesita el turno antes que las ventas del turno.
//   - Backoff exponencial por venta y por turno; nada se pierde.
//   - El catálogo se baja cada CatalogInterval, no en cada latido.
package grpc2

import (
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"erpgo-pos/config"
	sqlite2 "erpgo-pos/sqlite"
)

// retrySchedule define los intervalos de reintento con backoff exponencial.
var retrySchedule = []time.Duration{
	5 * time.Second,
	30 * time.Second,
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	time.Hour,
}

// SyncStatus es una foto del estado de sincronización para la UI local.
type SyncStatus struct {
	Online          bool      `json:"online"`
	Syncing         bool      `json:"syncing"`
	LastAttempt     time.Time `json:"last_attempt"`
	LastSuccess     time.Time `json:"last_success"`
	LastCatalogSync time.Time `json:"last_catalog_sync"`
	LastError       string    `json:"last_error"`
	PendingSales    int       `json:"pending_sales"`
	PendingTurns    int       `json:"pending_turns"`
	ManualReview    int       `json:"manual_review_sales"`
	SentSales       int       `json:"sent_sales"`
	FailedSales     int       `json:"failed_sales"`
	Tenant          string    `json:"tenant"`
	ServerTenant    string    `json:"server_tenant"`
	BranchID        int       `json:"branch_id"`
	BranchName      string    `json:"branch_name"`
	APIVersion      int       `json:"api_version"`
	ServerVersion   string    `json:"server_version"`
}

// SyncWorker orquesta la sincronización periódica.
type SyncWorker struct {
	db          *sqlite2.LocalDB
	config      *config.Config
	client      SyncClient
	fiscalBlock *FiscalBlockClient

	mu              sync.RWMutex
	running         bool
	interval        time.Duration
	catalogInterval time.Duration
	doneCh          chan struct{}
	stopOnce        sync.Once
	ticker          *time.Ticker

	// Estado de conexión y contadores (protegidos por mu).
	online      bool
	syncing     bool
	lastAttempt time.Time
	lastSuccess time.Time
	lastCatalog time.Time
	lastError   string
	totalSent   int
	totalFailed int
	ping        PingInfo
	hasPing     bool
}

// NewSyncWorker crea el worker. interval es el ritmo de la cola (ventas/turnos);
// el catálogo usa config.CatalogInterval.
func NewSyncWorker(db *sqlite2.LocalDB, cfg *config.Config, interval time.Duration) *SyncWorker {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	catalog := 15 * time.Minute
	if cfg != nil && cfg.CatalogInterval > 0 {
		catalog = time.Duration(cfg.CatalogInterval) * time.Second
	}
	return &SyncWorker{
		db:              db,
		config:          cfg,
		interval:        interval,
		catalogInterval: catalog,
		doneCh:          make(chan struct{}),
	}
}

// SetClient asigna el cliente de sincronización.
func (w *SyncWorker) SetClient(client SyncClient) {
	w.mu.Lock()
	w.client = client
	w.mu.Unlock()
}

// GetClient devuelve el cliente actual.
func (w *SyncWorker) GetClient() (SyncClient, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.client, w.client != nil
}

// SetFiscalBlockClient asigna el cliente de bloques fiscales offline.
func (w *SyncWorker) SetFiscalBlockClient(client *FiscalBlockClient) {
	w.mu.Lock()
	w.fiscalBlock = client
	w.mu.Unlock()
}

// Start lanza el goroutine de sincronización. Hace un primer intento inmediato
// para no esperar un intervalo completo tras un arranque con red.
func (w *SyncWorker) Start() {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	if w.client == nil {
		w.mu.Unlock()
		log.Println("SyncWorker: sin cliente configurado")
		return
	}
	w.running = true
	w.ticker = time.NewTicker(w.interval)
	w.mu.Unlock()

	go w.run()
	log.Printf("SyncWorker: iniciado (cola cada %v, catálogo cada %v)", w.interval, w.catalogInterval)
}

// Stop detiene el goroutine.
func (w *SyncWorker) Stop() {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return
	}
	w.running = false
	if w.ticker != nil {
		w.ticker.Stop()
	}
	w.mu.Unlock()

	w.stopOnce.Do(func() { close(w.doneCh) })
	log.Println("SyncWorker: detenido")
}

func (w *SyncWorker) run() {
	// Backfill de identidad (F-14) ANTES del primer ciclo y una sola vez por
	// proceso: las ventas anteriores a esta reparación no tienen sale_uuid.
	// Hacerlo aquí (y no en cada reintento) es lo que garantiza que el número
	// que se envía al ERP sea siempre el mismo.
	if n, err := w.db.EnsureSaleUUIDs(); err != nil {
		log.Printf("SyncWorker: no se completó el backfill de sale_uuid: %v", err)
	} else if n > 0 {
		log.Printf("SyncWorker: %d venta(s) antigua(s) recibieron identificador persistente", n)
	}

	w.SyncNow()

	w.mu.RLock()
	ticker := w.ticker
	w.mu.RUnlock()
	if ticker == nil {
		return
	}
	for {
		select {
		case <-w.doneCh:
			return
		case <-ticker.C:
			if err := w.SyncNow(); err != nil {
				log.Printf("SyncWorker: error en sync periódico: %v", err)
			}
		}
	}
}

// SyncNow fuerza un ciclo completo: latido → turnos → ventas → catálogo.
// Nunca mantiene el mutex durante una llamada de red.
func (w *SyncWorker) SyncNow() error {
	w.mu.Lock()
	if w.syncing {
		w.mu.Unlock()
		return nil // ya hay un ciclo en curso
	}
	client := w.client
	w.syncing = true
	w.lastAttempt = time.Now()
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		w.syncing = false
		w.mu.Unlock()
	}()

	if client == nil {
		return nil
	}

	// 1. Latido. Si falla, la caja sigue vendiendo; no es un error fatal.
	info, err := client.Ping()
	if err != nil {
		w.setOffline(err)
		return nil
	}
	w.setOnline(info)

	// 2. Turnos pendientes (apertura y cierre) antes que las ventas.
	w.syncPendingTurns(client)

	// 3. Ventas pendientes.
	if err := w.syncPendingSales(client); err != nil {
		return err
	}

	// 4. Catálogo/clientes, solo cuando toca.
	w.maybeDownloadCatalog(client)
	return nil
}

// setOnline registra el latido y aprende la sucursal/empresa del servidor.
func (w *SyncWorker) setOnline(info PingInfo) {
	w.mu.Lock()
	wasOnline := w.online
	w.online = true
	w.ping = info
	w.hasPing = true
	w.lastSuccess = time.Now()
	w.lastError = ""
	w.mu.Unlock()

	if !wasOnline {
		log.Printf("SyncWorker: en línea con %s (sucursal %d %q, api v%d)",
			info.ServerVersion, info.BranchID, info.BranchName, info.APIVersion)
	}

	if w.config == nil {
		return
	}
	changed := false
	if info.BranchID > 0 && w.config.BranchID != info.BranchID {
		w.config.BranchID = info.BranchID
		changed = true
	}
	if info.BranchName != "" && w.config.BranchName != info.BranchName {
		w.config.BranchName = info.BranchName
		changed = true
	}
	if changed {
		// Se persiste para que un reinicio sin red ya conozca su sucursal.
		if err := w.config.SaveEnv(); err != nil {
			log.Printf("SyncWorker: no se pudo guardar la sucursal en .env: %v", err)
		} else {
			log.Printf("SyncWorker: sucursal %d %q guardada en .env", w.config.BranchID, w.config.BranchName)
		}
	}

	if info.Tenant != "" && w.config.Tenant != "" && info.Tenant != w.config.Tenant {
		log.Printf("SyncWorker: AVISO la API key pertenece a la empresa %q pero POS_TENANT=%q; "+
			"los datos se guardarán en %q. Corrija POS_TENANT en el .env si no es lo esperado.",
			info.Tenant, w.config.Tenant, info.Tenant)
	}
}

// setOffline marca la caja sin conexión, sin inundar el log.
func (w *SyncWorker) setOffline(err error) {
	w.mu.Lock()
	wasOnline := w.online
	w.online = false
	w.lastError = err.Error()
	w.mu.Unlock()

	if wasOnline {
		log.Printf("SyncWorker: sin conexión con ERPGo: %v (la caja sigue vendiendo)", err)
	}
}

// ---------------------------------------------------------------------------
// Turnos
// ---------------------------------------------------------------------------

// syncPendingTurns sube aperturas y cierres pendientes.
func (w *SyncWorker) syncPendingTurns(client SyncClient) {
	turns, err := w.db.GetPendingTurns()
	if err != nil {
		log.Printf("SyncWorker: no se pudieron leer turnos pendientes: %v", err)
		return
	}
	for _, t := range turns {
		if !t.OpenSynced {
			res, err := client.SyncShiftOpen(w.openPayload(t))
			if err != nil {
				w.retryTurn(t, err)
				continue
			}
			if err := w.db.MarkTurnOpenSynced(t.ID, res.RemoteID); err != nil {
				log.Printf("SyncWorker: turno #%d subido pero no marcado: %v", t.ID, err)
			} else {
				log.Printf("SyncWorker: apertura del turno #%d confirmada (remoto %s)", t.ID, res.RemoteID)
			}
			t.OpenSynced = true
			t.RemoteID = res.RemoteID
		}

		if t.Status == "closed" && !t.CloseSynced {
			res, err := client.SyncShiftClose(w.closePayload(t))
			if err != nil {
				w.retryTurn(t, err)
				continue
			}
			if err := w.db.MarkTurnCloseSynced(t.ID, res.RemoteID); err != nil {
				log.Printf("SyncWorker: cierre del turno #%d subido pero no marcado: %v", t.ID, err)
			} else {
				log.Printf("SyncWorker: cierre del turno #%d confirmado (remoto %s)", t.ID, res.RemoteID)
			}
		}
	}
}

func (w *SyncWorker) openPayload(t sqlite2.Turn) ShiftOpenData {
	return ShiftOpenData{
		TerminalID:     t.TerminalID,
		LocalTurnID:    t.ID,
		LocalTurnUUID:  t.LocalUUID,
		BranchID:       w.branchID(t.BranchID),
		UserID:         t.UserID,
		UserName:       t.UserName,
		SupervisorID:   t.SupervisorID,
		SupervisorName: t.SupervisorName,
		OpeningVES:     t.InitialFund,
		OpeningUSD:     t.InitialFundUSD,
		OpenedAt:       t.OpenedAt.Format(time.RFC3339),
		TillPurpose:    t.TillPurpose,
		Notes:          t.Notes,
	}
}

func (w *SyncWorker) closePayload(t sqlite2.Turn) ShiftCloseData {
	closedAt := time.Now()
	if t.ClosedAt != nil {
		closedAt = *t.ClosedAt
	}
	return ShiftCloseData{
		TerminalID:     t.TerminalID,
		LocalTurnID:    t.ID,
		LocalTurnUUID:  t.LocalUUID,
		BranchID:       w.branchID(t.BranchID),
		UserID:         t.UserID,
		UserName:       t.UserName,
		SupervisorID:   t.SupervisorID,
		SupervisorName: t.SupervisorName,
		OpeningVES:     t.InitialFund,
		OpeningUSD:     t.InitialFundUSD,
		DeclaredVES:    t.DeclaredCash,
		DeclaredUSD:    t.DeclaredCashUSD,
		DeclaredCard:   t.DeclaredCard,
		SystemVES:      t.SystemCash,
		SystemUSD:      t.SystemCashUSD,
		SystemCard:     t.SystemCard,
		DifferenceVES:  t.Difference,
		DifferenceUSD:  t.DifferenceUSD,
		// DifferenceCard (F-13): el central solo veía las diferencias de
		// efectivo; la tarjeta cuadrada ahora viaja con ellas.
		DifferenceCard: t.DifferenceCard,
		TotalSales:     t.TotalSales,
		TotalRefunds:   t.TotalRefunds,
		SalesCount:     t.SalesCount,
		ClosureType:    t.ClosureType,
		Notes:          t.Notes,
		ClosedAt:       closedAt.Format(time.RFC3339),
	}
}

func (w *SyncWorker) branchID(fallback int) int {
	if fallback > 0 {
		return fallback
	}
	if w.config != nil && w.config.BranchID > 0 {
		return w.config.BranchID
	}
	return fallback
}

// retryTurn programa el siguiente intento con backoff.
func (w *SyncWorker) retryTurn(t sqlite2.Turn, err error) {
	attempts := t.SyncAttempts + 1
	idx := attempts - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(retrySchedule) {
		idx = len(retrySchedule) - 1
	}
	next := time.Now().Add(retrySchedule[idx])
	if markErr := w.db.MarkTurnRetry(t.ID, attempts, err.Error(), next); markErr != nil {
		log.Printf("SyncWorker: no se pudo programar reintento del turno #%d: %v", t.ID, markErr)
		return
	}
	log.Printf("SyncWorker: turno #%d reintento %d en %v: %v", t.ID, attempts, retrySchedule[idx], err)
}

// ---------------------------------------------------------------------------
// Ventas
// ---------------------------------------------------------------------------

func (w *SyncWorker) syncPendingSales(client SyncClient) error {
	branchID := 0
	if w.config != nil {
		branchID = w.config.BranchID
	}
	if branchID == 0 {
		// Sin sucursal el ERP rechaza la venta (branch_id obligatorio). No se
		// marca error: se reintenta cuando el latido la descubra.
		w.mu.Lock()
		if w.lastError == "" {
			w.lastError = "sucursal desconocida; esperando latido con /api/pos/ping"
		}
		w.mu.Unlock()
		return nil
	}

	sales, err := w.db.GetPendingSales()
	if err != nil {
		return fmt.Errorf("obteniendo ventas pendientes: %w", err)
	}
	if len(sales) == 0 {
		return nil
	}

	log.Printf("SyncWorker: sincronizando %d venta(s)", len(sales))
	for _, sale := range sales {
		if err := w.syncOneSale(client, sale.LocalID, branchID); err != nil {
			log.Printf("SyncWorker: error en venta #%d: %v", sale.LocalID, err)
			if handlerErr := w.handleSyncError(sale.LocalID, err); handlerErr != nil {
				log.Printf("SyncWorker: error programando reintento: %v", handlerErr)
			}
		}
	}
	return nil
}

// syncOneSale sincroniza una sola venta con el servidor.
func (w *SyncWorker) syncOneSale(client SyncClient, localID int64, branchID int) error {
	sale, err := w.db.GetSaleByLocalID(localID)
	if err != nil {
		return fmt.Errorf("obteniendo venta %d: %w", localID, err)
	}
	if sale.Status == "synced" {
		return nil
	}

	items, err := w.db.GetSaleItemsByLocalID(localID)
	if err != nil {
		return fmt.Errorf("obteniendo items de venta %d: %w", localID, err)
	}
	payments, err := w.db.GetSalePaymentsByLocalID(localID)
	if err != nil {
		return fmt.Errorf("obteniendo pagos de venta %d: %w", localID, err)
	}

	terminalID := sale.TerminalID
	if terminalID == "" && w.config != nil {
		terminalID = w.config.TerminalID
	}

	// IDENTIDAD IDEMPOTENTE (F-14). Se envía el ULID persistente de la venta,
	// nunca "local-<autoincrement>": al restaurar o reinstalar la base el
	// autoincrement vuelve a empezar y el ERP, que deduplica por
	// (terminal_id, sale_local_id), respondía "already_exists" a una venta que
	// jamás había facturado. EnsureSaleUUID asigna y PERSISTE el
	// identificador de las ventas antiguas en la primera pasada, de modo que
	// los reintentos sucesivos mandan siempre el mismo número.
	saleUUID, err := w.db.EnsureSaleUUID(sale.LocalID)
	if err != nil {
		return fmt.Errorf("asegurando identificador de venta %d: %w", sale.LocalID, err)
	}

	saleData := SaleData{
		TerminalID:   terminalID,
		BranchID:     branchID,
		SaleLocalID:  saleUUID,
		CustomerRIF:  sale.CustomerRIF,
		CustomerName: sale.CustomerName,
		Subtotal:     sale.Subtotal,
		Total:        sale.Total,
		Tax:          sale.Tax,
		FiscalNumber: sale.FiscalNumber,
		// DINERO REAL DE LA CAJA (F-12): la caja conoce la moneda, la tasa con
		// la que cobró y el IGTF que retuvo. El ERP ya no fija 'VES'/1.0/0.0
		// a ciegas.
		Currency:     sale.Currency,
		ExchangeRate: sale.ExchangeRate,
		IgtfAmount:   sale.IGTFAmount,
		CreatedAt:    sale.Timestamp.Format(time.RFC3339),
	}

	for _, item := range items {
		saleData.Items = append(saleData.Items, SaleItem{
			ProductCode: item.ProductCode,
			Description: item.Description,
			Quantity:    item.Quantity,
			UnitPrice:   item.UnitPrice,
			TaxRate:     item.TaxRate,
		})
	}
	// payments = desglose APLICADO (F-12/F-13). Sin él el arqueo central es
	// imposible; el receptor del ERP lo espera con estos nombres exactos.
	for _, payment := range payments {
		saleData.Payments = append(saleData.Payments, SalePayment{
			Method:       payment.Method,
			Amount:       payment.Amount,
			Reference:    payment.Reference,
			ChangeAmount: payment.ChangeAmount,
			Delivered:    payment.DeliveredAmount,
			Currency:     payment.Currency,
			ExchangeRate: payment.ExchangeRate,
		})
	}

	remoteID, fiscalNumber, err := client.SyncSale(saleData)
	if err != nil {
		return fmt.Errorf("enviando al servidor: %w", err)
	}
	if err := w.db.MarkSaleSynced(localID, remoteID); err != nil {
		return fmt.Errorf("marcando como sincronizada: %w", err)
	}
	if fiscalNumber != "" && fiscalNumber != sale.FiscalNumber {
		if err := w.db.UpdateFiscalNumber(localID, fiscalNumber); err != nil {
			log.Printf("SyncWorker: error actualizando fiscal number: %v", err)
		}
	}

	w.mu.Lock()
	w.totalSent++
	w.mu.Unlock()
	log.Printf("SyncWorker: venta #%d sincronizada (remoto: %s)", localID, remoteID)
	return nil
}

// handleSyncError programa el siguiente intento de una venta.
//
// Regla de oro: un fallo TRANSITORIO (red, timeout, 5xx, 401, 429) nunca saca
// la venta de la cola. La caja puede estar días sin servidor y al volver debe
// subir todo. Solo un rechazo DEFINITIVO del servidor (4xx de validación: el
// dato está mal) pasa a revisión manual, porque reintentarlo daría el mismo
// error para siempre.
func (w *SyncWorker) handleSyncError(localID int64, err error) error {
	attempts, getErr := w.db.GetSyncAttempts(localID)
	if getErr != nil {
		return fmt.Errorf("obteniendo intentos: %w", getErr)
	}
	attempts++

	if IsPermanent(err) {
		if markErr := w.db.MarkSaleManualReview(localID, err.Error()); markErr != nil {
			return fmt.Errorf("marcando para revisión manual: %w", markErr)
		}
		w.mu.Lock()
		w.totalFailed++
		w.mu.Unlock()
		log.Printf("SyncWorker: venta #%d rechazada por el servidor (%v); queda en revisión manual", localID, err)
		return nil
	}

	if updateErr := w.db.MarkSaleRetry(localID, attempts, err.Error()); updateErr != nil {
		return fmt.Errorf("actualizando reintento: %w", updateErr)
	}

	idx := attempts
	if idx >= len(retrySchedule) {
		idx = len(retrySchedule) - 1
	}
	backoff := retrySchedule[idx]
	if scheduleErr := w.db.ScheduleNextSync(localID, time.Now().Add(backoff), err.Error()); scheduleErr != nil {
		return fmt.Errorf("programando reintento: %w", scheduleErr)
	}
	log.Printf("SyncWorker: venta #%d reintento %d en %v (se conserva en la cola): %v",
		localID, attempts, backoff, err)
	return nil
}

// ---------------------------------------------------------------------------
// Catálogo
// ---------------------------------------------------------------------------

// maybeDownloadCatalog baja catálogo y clientes si venció el intervalo.
func (w *SyncWorker) maybeDownloadCatalog(client SyncClient) {
	w.mu.RLock()
	due := w.lastCatalog.IsZero() || time.Since(w.lastCatalog) >= w.catalogInterval
	w.mu.RUnlock()
	if !due {
		return
	}

	if err := w.downloadInventory(client); err != nil {
		log.Printf("SyncWorker: catálogo no actualizado: %v", err)
		return
	}
	if err := w.downloadCustomers(client); err != nil {
		log.Printf("SyncWorker: clientes no actualizados: %v", err)
		return
	}

	w.mu.Lock()
	w.lastCatalog = time.Now()
	w.mu.Unlock()
}

// DownloadInventory fuerza la descarga de productos.
func (w *SyncWorker) DownloadInventory() error {
	client, ok := w.GetClient()
	if !ok {
		return nil
	}
	return w.downloadInventory(client)
}

// DownloadCustomersList fuerza la descarga de clientes.
func (w *SyncWorker) DownloadCustomersList() error {
	client, ok := w.GetClient()
	if !ok {
		return nil
	}
	return w.downloadCustomers(client)
}

func (w *SyncWorker) downloadInventory(client SyncClient) error {
	products, err := client.DownloadProducts()
	if err != nil {
		return fmt.Errorf("descargando productos: %w", err)
	}
	now := time.Now()
	// Tasa aprendida del catálogo (F-12): se cachea la última vista para que
	// una venta en divisa cobrada sin red lleve la tasa que el central publicó,
	// no un 1.0 inventado.
	var learnedRate float64
	for _, pd := range products {
		if pd.Code == "" {
			continue
		}
		if pd.ExchangeRate > 0 {
			learnedRate = pd.ExchangeRate
		}
		p := sqlite2.Product{
			Code:     pd.Code,
			Name:     pd.Name,
			Price:    pd.Price,
			TaxRate:  pd.TaxRate,
			Stock:    pd.Stock,
			LastSync: &now,
		}
		if pd.ImageURL != "" {
			p.ImageURL = sql.NullString{String: pd.ImageURL, Valid: true}
		}
		if err := w.db.UpsertProduct(p); err != nil {
			log.Printf("SyncWorker: error guardando producto %s: %v", pd.Code, err)
		}
	}
	if learnedRate > 0 {
		if err := w.db.SetBCVRate(learnedRate); err != nil {
			log.Printf("SyncWorker: tasa del catálogo no cacheada: %v", err)
		} else {
			log.Printf("SyncWorker: tasa BCV aprendida del catálogo: %.4f", learnedRate)
		}
	}
	log.Printf("SyncWorker: %d productos descargados", len(products))
	return nil
}

func (w *SyncWorker) downloadCustomers(client SyncClient) error {
	customers, err := client.DownloadCustomers()
	if err != nil {
		return fmt.Errorf("descargando clientes: %w", err)
	}
	now := time.Now()
	for _, cd := range customers {
		if cd.RIF == "" {
			continue
		}
		c := sqlite2.Customer{
			RIF:      cd.RIF,
			Name:     cd.Name,
			Address:  cd.Address,
			Phone:    cd.Phone,
			LastSync: &now,
		}
		if err := w.db.UpsertCustomer(c); err != nil {
			log.Printf("SyncWorker: error guardando cliente %s: %v", cd.RIF, err)
		}
	}
	log.Printf("SyncWorker: %d clientes descargados", len(customers))
	return nil
}

// ---------------------------------------------------------------------------
// Estado y fiscal
// ---------------------------------------------------------------------------

// GetStatus devuelve la foto que pinta la barra de estado de la UI.
func (w *SyncWorker) GetStatus() SyncStatus {
	w.mu.RLock()
	st := SyncStatus{
		Online:          w.online,
		Syncing:         w.syncing,
		LastAttempt:     w.lastAttempt,
		LastSuccess:     w.lastSuccess,
		LastCatalogSync: w.lastCatalog,
		LastError:       w.lastError,
		SentSales:       w.totalSent,
		FailedSales:     w.totalFailed,
	}
	if w.hasPing {
		st.ServerTenant = w.ping.Tenant
		st.APIVersion = w.ping.APIVersion
		st.ServerVersion = w.ping.ServerVersion
	}
	if w.config != nil {
		st.Tenant = w.config.Tenant
		st.BranchID = w.config.BranchID
		st.BranchName = w.config.BranchName
	}
	w.mu.RUnlock()

	if w.db != nil {
		st.PendingSales = w.db.CountPendingSales()
		st.PendingTurns = w.db.CountPendingTurns()
		st.ManualReview = w.db.CountManualReviewSales()
	}
	return st
}

// ReserveFiscalBlock reserva un bloque de números fiscales para esta caja.
func (w *SyncWorker) ReserveFiscalBlock() error {
	w.mu.RLock()
	client := w.fiscalBlock
	w.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("fiscal block client not initialized")
	}
	branchID := 0
	if w.config != nil {
		branchID = w.config.BranchID
	}
	block, err := client.ReserveBlock(branchID, "FACT", 100)
	if err != nil {
		return fmt.Errorf("reserving fiscal block: %w", err)
	}
	log.Printf("SyncWorker: bloque fiscal reservado [%d-%d] (block_id=%d)", block.BlockStart, block.BlockEnd, block.BlockID)
	return nil
}
