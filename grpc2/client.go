// Package grpc2 implementa la comunicación entre la caja POS y el servidor
// central ERPGo.
//
// El transporte real es HTTP(S) REST. El nombre del paquete es histórico: el
// cliente gRPC (grpc_client.go) quedó sin uso porque el servidor exige la API
// key en cada llamada y sus métodos de catálogo responden Unauthenticated. La
// sincronización de ventas, turnos y catálogo va por /api/pos/*, que es la
// superficie que el ERP mantiene para terminales.
//
// Reglas de oro:
//   - Nada de red bloquea la venta: la caja escribe en SQLite y sale.
//   - Toda petición lleva X-API-Key, X-Terminal-ID y X-POS-Tenant.
//   - El latido es GET /api/pos/ping (barato), no una descarga de catálogo.
package grpc2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ---------------------------------------------------------------------------
// Tipos compartidos (contrato JSON con ERPGo)
// ---------------------------------------------------------------------------

// SaleData representa una venta terminada que hay que subir al central.
//
// Nombres JSON EXACTOS (F-12): currency, exchange_rate, igtf_amount y
// payments son los que el receptor del ERP espera; el integrador los escribió
// contra estos literales, así que renombrarlos rompe las cajas instaladas.
// SaleLocalID lleva el ULID persistente de la venta (F-14), no el
// autoincrement local.
type SaleData struct {
	TerminalID   string        `json:"terminal_id"`
	BranchID     int           `json:"branch_id"`
	SaleLocalID  string        `json:"sale_local_id"`
	Items        []SaleItem    `json:"items"`
	Payments     []SalePayment `json:"payments"`
	CustomerRIF  string        `json:"customer_rif"`
	CustomerName string        `json:"customer_name"`
	Subtotal     float64       `json:"subtotal"`
	Total        float64       `json:"total"`
	Tax          float64       `json:"tax"`
	FiscalNumber string        `json:"fiscal_number"`
	Currency     string        `json:"currency"`
	ExchangeRate float64       `json:"exchange_rate"`
	IgtfAmount   float64       `json:"igtf_amount"`
	// CreatedAt es un extra aditivo: el ERP aún no lo lee, pero la caja ya
	// envía la fecha LOCAL real de la venta, que es la que RRHH necesita para
	// no reclasificarla al día siguiente.
	CreatedAt string `json:"created_at"`
}

// SaleItem es una línea de la venta.
type SaleItem struct {
	ProductCode    string  `json:"product_code"`
	SKU            string  `json:"sku"`
	Description    string  `json:"description"`
	Quantity       float64 `json:"quantity"`
	UnitPrice      float64 `json:"unit_price"`
	DiscountPct    float64 `json:"discount_pct"`
	TaxRate        float64 `json:"tax_rate"`
	FiscalRequired bool    `json:"fiscal_required"`
}

// SalePayment es un pago de la venta.
//
// Amount es lo APLICADO a la factura (no lo entregado): el ERP concilia
// pagos contra el total, y mandar el cobro con vuelto inflaría lo cobrado
// (F-13). El vuelto se conserva en ChangeAmount para el arqueo del central.
type SalePayment struct {
	Method       string  `json:"method"`
	Amount       float64 `json:"amount"`
	Reference    string  `json:"reference"`
	ChangeAmount float64 `json:"change_amount,omitempty"`
	Delivered    float64 `json:"delivered_amount,omitempty"`
	Currency     string  `json:"currency,omitempty"`
	ExchangeRate float64 `json:"exchange_rate,omitempty"`
}

// CustomerData es un cliente del catálogo del ERP.
type CustomerData struct {
	RIF     string `json:"rif"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Phone   string `json:"phone"`
}

// ProductData es un producto del catálogo del ERP.
//
// ExchangeRate es opcional y aditivo: si el ERP manda la tasa BCV junto al
// catálogo, la caja la cachea y cobra en divisa con la tasa que el central
// publicó, no con la que el cajero recuerde (F-12). Si el campo no viene,
// simplemente no se aprende nada y la venta queda marcada SIN-TASA.
type ProductData struct {
	Code         string  `json:"code"`
	Name         string  `json:"name"`
	Price        float64 `json:"price"`
	TaxRate      float64 `json:"tax_rate"`
	Stock        float64 `json:"stock"`
	ExchangeRate float64 `json:"exchange_rate,omitempty"`
	ImageURL     string  `json:"image_url,omitempty"`
}

// SyncResponse es la respuesta de /api/pos/sync/sale.
type SyncResponse struct {
	Success      bool   `json:"success"`
	RemoteID     string `json:"remote_id"`
	Status       string `json:"status"`
	FiscalNumber string `json:"fiscal_number"`
	Message      string `json:"message"`
	Error        string `json:"error,omitempty"`
}

// BranchInfo es la sucursal que el servidor reconoce para una API key.
type BranchInfo struct {
	BranchID   int    `json:"branch_id"`
	BranchName string `json:"branch_name"`
	TerminalID string `json:"terminal_id"`
	ServerTime int64  `json:"server_time"`
}

// PingInfo es la respuesta de GET /api/pos/ping. Certifica en una sola llamada
// barata que la caja habla con la empresa/sucursal correcta.
type PingInfo struct {
	Success       bool   `json:"success"`
	APIVersion    int    `json:"api_version"`
	Tenant        string `json:"tenant"`
	BranchID      int    `json:"branch_id"`
	BranchName    string `json:"branch_name"`
	TerminalID    string `json:"terminal_id"`
	ServerTime    string `json:"server_time"`
	ServerUnix    int64  `json:"server_unix"`
	ServerVersion string `json:"server_version"`
}

// ShiftOpenData es la apertura de turno tal como quedó en SQLite, sin red.
//
// LocalTurnUUID (F-14): el turno ya nace con un identificador persistente en
// la caja; se envía para que el central pueda deduplicar por una identidad que
// sobrevive a restaurar la base. Se conserva además local_turn_id numérico:
// el receptor vivo (interfaces/web/pos_shift_sync.go) lo declara int64 y lo
// exige >0, y mandarle un string ahí rebotaría cada turno con un 400
// permanente. Cuando el central migre su clave UNIQUE, local_turn_uuid es el
// sucesor natural.
type ShiftOpenData struct {
	TerminalID     string  `json:"terminal_id"`
	LocalTurnID    int64   `json:"local_turn_id"`
	LocalTurnUUID  string  `json:"local_turn_uuid"`
	BranchID       int     `json:"branch_id"`
	UserID         string  `json:"user_id"`
	UserName       string  `json:"user_name"`
	SupervisorID   string  `json:"supervisor_id"`
	SupervisorName string  `json:"supervisor_name"`
	OpeningVES     float64 `json:"opening_ves"`
	OpeningUSD     float64 `json:"opening_usd"`
	OpenedAt       string  `json:"opened_at"`
	TillPurpose    string  `json:"till_purpose"`
	Notes          string  `json:"notes"`
}

// ShiftCloseData es el cierre de turno calculado por la caja.
//
// DeclaredCard/DifferenceCard (F-13): el arqueo ahora también cuadra la
// tarjeta, y esa diferencia tiene que llegar al central; sin ella el panel
// solo veía las diferencias de efectivo.
type ShiftCloseData struct {
	TerminalID     string  `json:"terminal_id"`
	LocalTurnID    int64   `json:"local_turn_id"`
	LocalTurnUUID  string  `json:"local_turn_uuid"`
	BranchID       int     `json:"branch_id"`
	UserID         string  `json:"user_id"`
	UserName       string  `json:"user_name"`
	SupervisorID   string  `json:"supervisor_id"`
	SupervisorName string  `json:"supervisor_name"`
	OpeningVES     float64 `json:"opening_ves"`
	OpeningUSD     float64 `json:"opening_usd"`
	DeclaredVES    float64 `json:"declared_ves"`
	DeclaredUSD    float64 `json:"declared_usd"`
	DeclaredCard   float64 `json:"declared_card"`
	SystemVES      float64 `json:"system_ves"`
	SystemUSD      float64 `json:"system_usd"`
	SystemCard     float64 `json:"system_card"`
	DifferenceVES  float64 `json:"difference_ves"`
	DifferenceUSD  float64 `json:"difference_usd"`
	DifferenceCard float64 `json:"difference_card"`
	TotalSales     float64 `json:"total_sales"`
	TotalRefunds   float64 `json:"total_refunds"`
	SalesCount     int     `json:"sales_count"`
	ClosureType    string  `json:"closure_type"`
	Notes          string  `json:"notes"`
	ClosedAt       string  `json:"closed_at"`
	RemoteSession  int     `json:"remote_session_id"`
}

// ShiftSyncResult confirma que el servidor guardó la apertura/cierre. La caja
// solo borra el turno de su cola con Success=true.
type ShiftSyncResult struct {
	Success       bool   `json:"success"`
	RemoteID      string `json:"remote_id"`
	SessionID     int    `json:"session_id,omitempty"`
	AlreadyExists bool   `json:"already_exists"`
	Message       string `json:"message,omitempty"`
}

// ---------------------------------------------------------------------------
// Contrato del cliente
// ---------------------------------------------------------------------------

// SyncClient define lo que el SyncWorker necesita del servidor.
type SyncClient interface {
	Connect(ctx context.Context) error
	Close() error
	CheckConnection() (bool, error)
	Ping() (PingInfo, error)
	ValidateAPIKey() (bool, BranchInfo, error)
	SyncSale(sale SaleData) (remoteID string, fiscalNumber string, err error)
	DownloadProducts() ([]ProductData, error)
	DownloadCustomers() ([]CustomerData, error)
	SyncShiftOpen(p ShiftOpenData) (ShiftSyncResult, error)
	SyncShiftClose(p ShiftCloseData) (ShiftSyncResult, error)
	ShiftStatus(terminalID string) ([]map[string]interface{}, error)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// apiURL construye una URL del API a partir de serverURL. Acepta tanto una base
// con scheme (http://host) como una autoridad suelta (host:port); en el segundo
// caso asume http:// porque NormalizeServerURL ya decidió el scheme antes.
func apiURL(serverURL, path string) string {
	base := strings.TrimRight(serverURL, "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	return base + path
}

// drainBody lee y descarta el body para poder reutilizar la conexión.
func drainBody(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 8*1024))
	_ = body.Close()
}

// decodeJSONNumber convierte un valor JSON numérico o de texto en string.
//
// ERPGo devuelve user_id como número; versiones antiguas lo devolvían como
// texto. Un struct con `UserID string` fallaba con "cannot unmarshal number".
// Decodificar a json.RawMessage acepta ambas formas.
func decodeJSONNumber(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	s = strings.Trim(s, `"`)
	return s
}

// ---------------------------------------------------------------------------
// Errores centinela
// ---------------------------------------------------------------------------

var (
	ErrClientClosed = errors.New("grpc2: cliente cerrado")
	ErrTimeout      = errors.New("grpc2: tiempo de espera agotado")
	ErrUnauthorized = errors.New("grpc2: API key inválida")
	ErrTenant       = errors.New("grpc2: la empresa declarada no coincide con la del servidor")
)

// HTTPError conserva el código de estado del ERP. El worker lo usa para
// distinguir un rechazo definitivo (4xx: reintentar no arregla el dato) de un
// fallo transitorio (5xx, timeout, red): una venta nunca se abandona por un
// error temporal, aunque el servidor esté caído horas.
type HTTPError struct {
	Op   string
	Code int
	Body string
}

func (e *HTTPError) Error() string {
	text := strings.TrimSpace(e.Body)
	if len(text) > 300 {
		text = text[:300] + "…"
	}
	if text == "" {
		return fmt.Sprintf("%s: HTTP %d", e.Op, e.Code)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Op, e.Code, text)
}

// Permanent indica que reintentar la misma petición no cambiará el resultado
// (datos inválidos, recurso inexistente). 408 y 429 son transitorios: la caja
// debe esperar y reintentar.
func (e *HTTPError) Permanent() bool {
	if e.Code < 400 || e.Code >= 500 {
		return false
	}
	return e.Code != 408 && e.Code != 429
}

// IsPermanent clasifica un error de sincronización.
//
// Un 401/403 NO es permanente: la API key puede corregirse en el .env y la
// cola debe seguir esperando. Solo un 4xx de validación (400, 404, 409, 422…)
// deja la venta en revisión manual.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrTenant) {
		return false
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Permanent()
	}
	return false
}

// errStatus construye un error legible con el cuerpo del servidor.
func errStatus(op string, code int, body []byte) error {
	return &HTTPError{Op: op, Code: code, Body: string(body)}
}
