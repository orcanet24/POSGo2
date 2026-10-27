// Package grpc2 provides background synchronization of local sales to the
// central ERPGo server.
//
// Principios de diseño (resiliencia offline-first):
// - El POS registra ventas 100% en SQLite local primero
// - La sincronización al central es asíncrona y no bloquea
// - Si no hay conexión, el POS sigue operando con su correlativo local
// - Al restaurar conexión, las ventas se transmiten en orden FIFO (timestamp)
// - Backoff exponencial: 5s, 30s, 2m, 5m, 15m, 30m, 1h
// - El central procesa en orden de llegada, no de correlativo local
package grpc2

import (
	"fmt"
	"log"
	"sync"
	"time"

	"erpgo-pos/config"
	sqlite2 "erpgo-pos/sqlite"
)

// retrySchedule define los intervalos de reintento con backoff exponencial.
var retrySchedule = []time.Duration{
	5 * time.Second,  // 1er reintento
	30 * time.Second, // 2do reintento
	2 * time.Minute,  // 3er reintento
	5 * time.Minute,  // 4to reintento
	15 * time.Minute, // 5to reintento
	30 * time.Minute, // 6to reintento
	time.Hour,        // 7mo reintento+
}

const maxRetries = 7

// SyncWorker orquesta la sincronización periódica de ventas locales con el servidor central.
type SyncWorker struct {
	db     *sqlite2.LocalDB
	config *config.Config
	client SyncClient
	fiscalBlock *FiscalBlockClient

	mu       sync.Mutex
	running  bool
	interval time.Duration
	doneCh   chan struct{}
	ticker   *time.Ticker

	// Estado de conexión
	connected    bool
	lastAttempt  time.Time
	lastError    string
	totalSent    int
	totalFailed  int
}

// NewSyncWorker crea una nueva instancia del worker.
func NewSyncWorker(db *sqlite2.LocalDB, cfg *config.Config, interval time.Duration) *SyncWorker {
	return &SyncWorker{
		db:       db,
		config:   cfg,
		interval: interval,
		doneCh:   make(chan struct{}),
	}
}

// SetClient asigna el cliente de sincronización.
func (w *SyncWorker) SetClient(client SyncClient) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.client = client
}

// GetClient retorna el cliente actual.
func (w *SyncWorker) GetClient() (SyncClient, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.client, w.client != nil
}

// SetFiscalBlockClient asigna el cliente de bloques fiscales offline.
func (w *SyncWorker) SetFiscalBlockClient(client *FiscalBlockClient) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fiscalBlock = client
}

// Start inicia el goroutine de sincronización.
func (w *SyncWorker) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running {
		return
	}

	if w.client == nil {
		log.Println("SyncWorker: sin cliente configurado")
		return
	}

	w.running = true
	w.ticker = time.NewTicker(w.interval)
	go w.run()
	log.Printf("SyncWorker: iniciado (cada %v)", w.interval)
}

// Stop detiene el goroutine.
func (w *SyncWorker) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.running {
		return
	}

	w.running = false
	if w.ticker != nil {
		w.ticker.Stop()
	}
	close(w.doneCh)
	log.Println("SyncWorker: detenido")
}

// run es el loop principal.
func (w *SyncWorker) run() {
	for {
		select {
		case <-w.doneCh:
			return
		case <-w.ticker.C:
			if err := w.SyncNow(); err != nil {
				log.Printf("SyncWorker: error en sync periódico: %v", err)
			}
		}
	}
}

// SyncNow fuerza una sincronización inmediata.
func (w *SyncWorker) SyncNow() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.client == nil {
		return nil
	}

	// Verificar conexión
	connected, err := w.client.CheckConnection()
	if err != nil || !connected {
		w.connected = false
		return nil
	}

	w.connected = true

	// Obtener ventas pendientes en orden de timestamp
	sales, err := w.db.GetPendingSales()
	if err != nil {
		return fmt.Errorf("obteniendo ventas pendientes: %w", err)
	}

	if len(sales) == 0 {
		return nil
	}

	log.Printf("SyncWorker: sincronizando %d venta(s)", len(sales))

	for _, sale := range sales {
		if err := w.syncOneSale(sale.LocalID); err != nil {
			log.Printf("SyncWorker: error en venta #%d: %v", sale.LocalID, err)
			if handlerErr := w.handleSyncError(sale.LocalID, err); handlerErr != nil {
				log.Printf("SyncWorker: error programando reintento: %v", handlerErr)
			}
		}
	}

	return nil
}

// syncOneSale sincroniza una sola venta con el servidor.
func (w *SyncWorker) syncOneSale(localID int64) error {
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

	saleData := SaleData{
		TerminalID:   sale.TerminalID,
		BranchID:     w.config.BranchID,
		SaleLocalID:  fmt.Sprintf("local-%d", sale.LocalID),
		CustomerRIF:  sale.CustomerRIF,
		CustomerName: sale.CustomerName,
		Subtotal:     sale.Subtotal,
		Total:        sale.Total,
		Tax:          sale.Tax,
		FiscalNumber: sale.FiscalNumber,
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

	for _, payment := range payments {
		saleData.Payments = append(saleData.Payments, SalePayment{
			Method:    payment.Method,
			Amount:    payment.Amount,
			Reference: payment.Reference,
		})
	}

	remoteID, fiscalNumber, err := w.client.SyncSale(saleData)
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

	w.totalSent++
	log.Printf("SyncWorker: venta #%d sincronizada (remoto: %s)", localID, remoteID)
	return nil
}

// handleSyncError maneja un error de sincronización con backoff exponencial.
func (w *SyncWorker) handleSyncError(localID int64, err error) error {
	attempts, getErr := w.db.GetSyncAttempts(localID)
	if getErr != nil {
		return fmt.Errorf("obteniendo intentos: %w", getErr)
	}

	attempts++

	if attempts >= maxRetries {
		if markErr := w.db.MarkSaleManualReview(localID, err.Error()); markErr != nil {
			return fmt.Errorf("marcando para revisión manual: %w", markErr)
		}
		log.Printf("SyncWorker: venta #%d marcada para revisión manual tras %d intentos", localID, attempts)
		return nil
	}

	if updateErr := w.db.MarkSaleRetry(localID, attempts, err.Error()); updateErr != nil {
		return fmt.Errorf("actualizando reintento: %w", updateErr)
	}

	backoffIdx := attempts
	if backoffIdx >= len(retrySchedule) {
		backoffIdx = len(retrySchedule) - 1
	}
	backoff := retrySchedule[backoffIdx]
	nextAttempt := time.Now().Add(backoff)

	if scheduleErr := w.db.ScheduleNextSync(localID, nextAttempt, err.Error()); scheduleErr != nil {
		return fmt.Errorf("programando reintento: %w", scheduleErr)
	}

	log.Printf("SyncWorker: venta #%d reintento %d programado en %v", localID, attempts, backoff)
	return nil
}

// DownloadInventory descarga productos del servidor central.
func (w *SyncWorker) DownloadInventory() error {
	w.mu.Lock()
	client := w.client
	w.mu.Unlock()

	if client == nil {
		return nil
	}

	connected, err := client.CheckConnection()
	if err != nil || !connected {
		return nil
	}

	products, err := client.DownloadProducts()
	if err != nil {
		return fmt.Errorf("descargando productos: %w", err)
	}

	now := time.Now()
	for _, pd := range products {
		if pd.Code == "" {
			continue
		}
		p := sqlite2.Product{
			Code:     pd.Code,
			Name:     pd.Name,
			Price:    pd.Price,
			TaxRate:  pd.TaxRate,
			Stock:    pd.Stock,
			LastSync: &now,
		}
		if err := w.db.UpsertProduct(p); err != nil {
			log.Printf("SyncWorker: error guardando producto %s: %v", pd.Code, err)
		}
	}

	log.Printf("SyncWorker: %d productos descargados", len(products))
	return nil
}

// ReserveFiscalBlock reserva un bloque de números fiscales para esta caja.
// Se llama al iniciar el POS y cuando el bloque actual se agota.
func (w *SyncWorker) ReserveFiscalBlock() error {
	w.mu.Lock()
	client := w.fiscalBlock
	w.mu.Unlock()

	if client == nil {
		return fmt.Errorf("fiscal block client not initialized")
	}

	block, err := client.ReserveBlock(w.config.BranchID, "FACT", 100)
	if err != nil {
		return fmt.Errorf("reserving fiscal block: %w", err)
	}

	log.Printf("SyncWorker: bloque fiscal reservado [%d-%d] (block_id=%d)", block.BlockStart, block.BlockEnd, block.BlockID)
	return nil
}

// DownloadCustomersList descarga clientes del servidor central.
func (w *SyncWorker) DownloadCustomersList() error {
	w.mu.Lock()
	client := w.client
	w.mu.Unlock()

	if client == nil {
		return nil
	}

	connected, err := client.CheckConnection()
	if err != nil || !connected {
		return nil
	}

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
