package grpc2

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"erpgo-pos/config"
	sqlite2 "erpgo-pos/sqlite"
)

// fakeSync registra los payloads que el worker manda. Sirve para probar la
// identidad idempotente y el dinero real de la caja sin levantar un ERP.
type fakeSync struct {
	mu        sync.Mutex
	sales     []SaleData
	opens     []ShiftOpenData
	closes    []ShiftCloseData
	ping      PingInfo
	failSales bool
}

func (f *fakeSync) Connect(ctx context.Context) error { return nil }
func (f *fakeSync) Close() error                      { return nil }
func (f *fakeSync) CheckConnection() (bool, error)    { return true, nil }

func (f *fakeSync) Ping() (PingInfo, error) {
	if f.ping.BranchID == 0 {
		f.ping = PingInfo{Success: true, BranchID: 3, BranchName: "Centro", Tenant: "default", APIVersion: 1}
	}
	return f.ping, nil
}

func (f *fakeSync) ValidateAPIKey() (bool, BranchInfo, error) {
	return true, BranchInfo{BranchID: f.ping.BranchID}, nil
}

func (f *fakeSync) SyncSale(sale SaleData) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSales {
		return "", "", &HTTPError{Op: "sync/sale", Code: 503, Body: "maintenance"}
	}
	f.sales = append(f.sales, sale)
	return "5001", sale.FiscalNumber, nil
}

func (f *fakeSync) DownloadProducts() ([]ProductData, error) { return nil, nil }
func (f *fakeSync) DownloadCustomers() ([]CustomerData, error) {
	return nil, nil
}

func (f *fakeSync) SyncShiftOpen(p ShiftOpenData) (ShiftSyncResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens = append(f.opens, p)
	return ShiftSyncResult{Success: true, RemoteID: "77"}, nil
}

func (f *fakeSync) SyncShiftClose(p ShiftCloseData) (ShiftSyncResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes = append(f.closes, p)
	return ShiftSyncResult{Success: true, RemoteID: "78"}, nil
}

func (f *fakeSync) ShiftStatus(terminalID string) ([]map[string]interface{}, error) {
	return nil, nil
}

var _ SyncClient = (*fakeSync)(nil)

func newTestWorker(t *testing.T) (*SyncWorker, *sqlite2.LocalDB, *fakeSync) {
	t.Helper()
	db, err := sqlite2.Open(filepath.Join(t.TempDir(), "pos_test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetTerminalInfo("caja-01", 3)

	cfg := &config.Config{TerminalID: "caja-01", BranchID: 3, Tenant: "default"}
	client := &fakeSync{}
	w := NewSyncWorker(db, cfg, time.Minute)
	w.SetClient(client)
	return w, db, client
}

// TestSaleLocalIDEsULIDYEstable protege F-14: el worker no puede seguir
// mandando "local-<autoincrement>", y el identificador de una venta reintentada
// no puede cambiar entre intentos.
func TestSaleLocalIDEsULIDYEstable(t *testing.T) {
	w, db, client := newTestWorker(t)

	id, err := db.CreateSale(
		sqlite2.Sale{TerminalID: "caja-01", Total: 25, Subtotal: 25, Currency: "VES", ExchangeRate: 1, IGTFAmount: 0, Status: "pending"},
		[]sqlite2.SaleItem{{ProductCode: "A1", Description: "Cafe", Quantity: 1, UnitPrice: 25, Total: 25}},
		[]sqlite2.SalePayment{{Method: "cash", Amount: 25, DeliveredAmount: 30, ChangeAmount: 5}},
	)
	if err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	sale, err := db.GetSaleByLocalID(id)
	if err != nil {
		t.Fatalf("GetSaleByLocalID: %v", err)
	}

	if err := w.SyncNow(); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	if len(client.sales) != 1 {
		t.Fatalf("ventas subidas = %d, want 1", len(client.sales))
	}
	got := client.sales[0]
	if got.SaleLocalID != sale.SaleUUID {
		t.Errorf("sale_local_id = %q, want el ULID %q", got.SaleLocalID, sale.SaleUUID)
	}
	if strings.HasPrefix(got.SaleLocalID, "local-") {
		t.Errorf("sigue mandando el autoincrement: %q", got.SaleLocalID)
	}
	if len(got.SaleLocalID) != 26 {
		t.Errorf("sale_local_id = %q (%d chars), want ULID de 26", got.SaleLocalID, len(got.SaleLocalID))
	}

	// Pagos y dinero real (F-12/F-13).
	if len(got.Payments) != 1 {
		t.Fatalf("payments = %+v, want 1 pago", got.Payments)
	}
	if got.Payments[0].Amount != 25 {
		t.Errorf("amount enviado = %.2f, want el APLICADO 25.00 (no los 30 entregados)", got.Payments[0].Amount)
	}
	if got.Payments[0].ChangeAmount != 5 || got.Payments[0].Delivered != 30 {
		t.Errorf("vuelto/entregado enviados = %.2f/%.2f, want 5/30", got.Payments[0].ChangeAmount, got.Payments[0].Delivered)
	}
	if got.Currency != "VES" || got.ExchangeRate != 1 || got.IgtfAmount != 0 {
		t.Errorf("dinero enviado = %q/%.2f/%.2f, want VES/1/0", got.Currency, got.ExchangeRate, got.IgtfAmount)
	}
	if got.CreatedAt == "" {
		t.Error("no viaja la fecha local de la venta")
	}
}

// TestVentaAntiguaRecibeUnUUIDPersistente: las filas anteriores a la reparación
// reciben identificador en la primera pasada y lo conservan para siempre.
func TestVentaAntiguaRecibeUnUUIDPersistente(t *testing.T) {
	w, db, client := newTestWorker(t)

	// Fila "heredada": insertada sin sale_uuid, como la haría la caja vieja.
	res, err := db.GetDB().Exec(
		`INSERT INTO sales (terminal_id, total, status) VALUES ('caja-01', 10, 'pending')`)
	if err != nil {
		t.Fatalf("insert heredado: %v", err)
	}
	id, _ := res.LastInsertId()

	if n, err := db.EnsureSaleUUIDs(); err != nil || n != 1 {
		t.Fatalf("EnsureSaleUUIDs = %d (%v), want 1", n, err)
	}
	if err := w.SyncNow(); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	first := client.sales[0].SaleLocalID
	if len(first) != 26 {
		t.Fatalf("identificador = %q, want ULID", first)
	}

	// Segunda pasada con backfill otra vez: no debe cambiar nada.
	if n, err := db.EnsureSaleUUIDs(); err != nil || n != 0 {
		t.Errorf("backfill repitió: %d (%v), want 0", n, err)
	}
	sale, err := db.GetSaleByLocalID(id)
	if err != nil {
		t.Fatalf("GetSaleByLocalID: %v", err)
	}
	if sale.SaleUUID != first {
		t.Errorf("el identificador cambió entre pasadas: %q -> %q", first, sale.SaleUUID)
	}
}

// TestTurnoViajaConLocalUUID protege la parte de turnos de F-14.
func TestTurnoViajaConLocalUUID(t *testing.T) {
	w, db, client := newTestWorker(t)

	turnID, err := db.OpenTurnFull("u1", "Cajera", "sup1", "Supervisor", "nuevo", 20, 5)
	if err != nil {
		t.Fatalf("OpenTurnFull: %v", err)
	}
	turn, err := db.GetTurnByID(turnID)
	if err != nil {
		t.Fatalf("GetTurnByID: %v", err)
	}
	if turn.LocalUUID == "" {
		t.Fatal("el turno no nació con local_uuid")
	}

	// Se declara tarjeta: el cierre debe llevar declared_card y difference_card.
	if _, err := db.CloseTurnFull(turnID, 20, 5, 0, "Z", "sup1", "Supervisor", ""); err != nil {
		t.Fatalf("CloseTurnFull: %v", err)
	}

	if err := w.SyncNow(); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	if len(client.opens) != 1 || len(client.closes) != 1 {
		t.Fatalf("turnos subidos = %d/%d, want 1/1", len(client.opens), len(client.closes))
	}
	if client.opens[0].LocalTurnUUID != turn.LocalUUID {
		t.Errorf("apertura envió local_turn_uuid = %q, want %q", client.opens[0].LocalTurnUUID, turn.LocalUUID)
	}
	if client.closes[0].LocalTurnUUID != turn.LocalUUID {
		t.Errorf("cierre envió local_turn_uuid = %q, want %q", client.closes[0].LocalTurnUUID, turn.LocalUUID)
	}
	// El contrato vivo del central sigue recibiendo el numérico: sin él,
	// /api/pos/sync/shift/* responde 400 y el turno se perdería.
	if client.opens[0].LocalTurnID != turnID {
		t.Errorf("local_turn_id = %d, want %d", client.opens[0].LocalTurnID, turnID)
	}
	if client.closes[0].DeclaredCard != 0 || client.closes[0].DifferenceCard != 0 {
		t.Errorf("tarjeta declarada/diferencia = %.2f/%.2f", client.closes[0].DeclaredCard, client.closes[0].DifferenceCard)
	}
}

// TestCierreCuadraTarjetaEnPayload: la diferencia de tarjeta tiene que viajar.
func TestCierreCuadraTarjetaEnPayload(t *testing.T) {
	w, db, client := newTestWorker(t)

	turnID, err := db.OpenTurnFull("u1", "Cajera", "", "", "nuevo", 0, 0)
	if err != nil {
		t.Fatalf("OpenTurnFull: %v", err)
	}
	if _, err := db.CreateSale(
		sqlite2.Sale{TerminalID: "caja-01", Total: 100, Status: "pending", PaymentMethod: "card"},
		[]sqlite2.SaleItem{{Description: "x", Quantity: 1, UnitPrice: 100, Total: 100}},
		[]sqlite2.SalePayment{{Method: "card", Amount: 100}},
	); err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	if _, err := db.CloseTurnFull(turnID, 0, 0, 90, "Z", "", "", ""); err != nil {
		t.Fatalf("CloseTurnFull: %v", err)
	}
	if err := w.SyncNow(); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	got := client.closes[0]
	if got.DeclaredCard != 90 {
		t.Errorf("declared_card = %.2f, want 90", got.DeclaredCard)
	}
	if got.DifferenceCard != -10 {
		t.Errorf("difference_card = %.2f, want -10 (faltan 10 de tarjeta)", got.DifferenceCard)
	}
	if got.SystemCard != 100 {
		t.Errorf("system_card = %.2f, want 100", got.SystemCard)
	}
}

// TestFalloTransitorioConservaElMismoIdentificador: si el ERP da 503, el
// reintento debe mandar el MISMO sale_local_id (si no, la idempotencia es
// decorativa).
func TestFalloTransitorioConservaElMismoIdentificador(t *testing.T) {
	w, db, client := newTestWorker(t)

	if _, err := db.CreateSale(
		sqlite2.Sale{TerminalID: "caja-01", Total: 8, Status: "pending"},
		[]sqlite2.SaleItem{{Description: "x", Quantity: 1, UnitPrice: 8, Total: 8}},
		nil,
	); err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	sale, _ := db.GetSaleByLocalID(1)

	client.failSales = true
	if err := w.SyncNow(); err != nil {
		t.Fatalf("SyncNow con 503: %v", err)
	}
	// El backoff pone la venta en espera; para reintentar ya sin espera:
	if err := db.MarkSaleRetry(1, 1, "503"); err != nil {
		t.Fatalf("MarkSaleRetry: %v", err)
	}
	if _, err := db.GetDB().Exec(`UPDATE sales SET next_attempt = NULL WHERE local_id = 1`); err != nil {
		t.Fatalf("limpiando backoff: %v", err)
	}

	client.failSales = false
	if err := w.SyncNow(); err != nil {
		t.Fatalf("SyncNow reintento: %v", err)
	}
	if len(client.sales) != 1 {
		t.Fatalf("ventas recibidas = %d, want 1", len(client.sales))
	}
	if client.sales[0].SaleLocalID != sale.SaleUUID {
		t.Errorf("el reintento cambió el identificador: %q vs %q", client.sales[0].SaleLocalID, sale.SaleUUID)
	}
}

// TestTasaAprendidaDelCatalogo: si el ERP manda la tasa, la caja la cachea y
// así una venta en divisa puede llevarla aunque el central caiga después.
func TestTasaAprendidaDelCatalogo(t *testing.T) {
	w, db, _ := newTestWorker(t)

	client := &rateClient{rate: 36.5}
	w.SetClient(client)
	if err := w.DownloadInventory(); err != nil {
		t.Fatalf("DownloadInventory: %v", err)
	}
	rate, ok := db.BCVRate()
	if !ok || rate != 36.5 {
		t.Errorf("tasa cacheada = %.2f (ok=%v), want 36.50", rate, ok)
	}
}

type rateClient struct {
	fakeSync
	rate float64
}

func (r *rateClient) DownloadProducts() ([]ProductData, error) {
	return []ProductData{{Code: "A1", Name: "Harina", Price: 10, TaxRate: 16, Stock: 5, ExchangeRate: r.rate}}, nil
}
