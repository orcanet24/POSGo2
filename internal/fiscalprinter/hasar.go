package fiscalprinter

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Hasar Fiscal Printer Driver — IxBatch Protocol
// ============================================================================
// Implements the BixolonVE/HasarVE SDK command set for Hasar fiscal printers
// communicating over RS-232 serial using the IxBatch text protocol.
//
// IxBatch protocol:
//   Command:  @Command|param1|param2|...\r\n
//   Response: @Response|OK/Error|code|message|data\r\n
// ============================================================================

// Tax type constants for Hasar IxBatch (integer-based, per Hasar SDK)
const (
	HasarTaxExempt     = 0 // Exento
	HasarTaxGeneral    = 1 // Tasa General
	HasarTaxReduced    = 2 // Tasa Reducida
	HasarTaxAdditional = 3 // Tasa Adicional
)

// Item qualifier constants
const (
	QualifierAdd      = "M" // Add item
	QualifierSubtract = "m" // Subtract item (discount)
)

// Payment method constants
const (
	PaymentCash       = "E" // Efectivo
	PaymentCard       = "T" // Tarjeta
	PaymentCheck      = "C" // Cheque
	PaymentCredit     = "R" // Credito
	PaymentElectronic = "e" // Electronico
)

// Document type constants
const (
	DocFiscalReceipt = "F"
	DocCreditNote    = "C"
	DocDebitNote     = "D"
	DocNonFiscal     = "N"
)

// HasarPrinter represents a connection to a Hasar fiscal printer via IxBatch protocol
type HasarPrinter struct {
	port     PortConn
	mu       sync.Mutex
	config   HasarConfig
	isOpen   bool

	// Internal state tracking
	stateMu         sync.Mutex
	documentOpen    bool
	documentType    string
	itemCount       int
	subtotal        float64
	totalTax        float64
	payments        []PaymentEntry
	fiscalCounter   int
	lastReceiptNum  int
}

// HasarConfig holds configuration for the Hasar printer connection
type HasarConfig struct {
	PortName string
	BaudRate int
	Timeout  time.Duration
}

// DefaultHasarConfig returns default configuration for Hasar printers
func DefaultHasarConfig(portName string) HasarConfig {
	return HasarConfig{
		PortName: portName,
		BaudRate: 9600,
		Timeout:  800 * time.Millisecond,
	}
}

// PaymentEntry tracks a payment applied during a fiscal document
type PaymentEntry struct {
	Method string
	Amount float64
}

// HasarResponse represents a parsed IxBatch response
type HasarResponse struct {
	Command  string // Original command name
	Status   string // "OK" or "Error"
	Code     int    // Response code
	Message  string // Human-readable message
	Data     string // Additional data payload
	Raw      string // Raw response string
	IsError  bool
}

// HasarStatus represents the printer status response
type HasarStatus struct {
	StatusCode    int
	StatusMessage string
	ErrorCode     int
	ErrorMessage  string
	FiscalState   string
	DocumentOpen  bool
	ItemsCount    int
	MemoryFree    int
	IsError       bool
}

// Open initializes the serial connection to the Hasar printer
func (h *HasarPrinter) Open(portName string, baudRate int) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.isOpen {
		return fmt.Errorf("ya existe una conexión activa con la impresora Hasar")
	}

	port, err := OpenPort(Config{
		PortName: portName,
		BaudRate: baudRate,
		Timeout:  800 * time.Millisecond,
	})
	if err != nil {
		return fmt.Errorf("error abriendo puerto %s: %w", portName, err)
	}

	h.port = port
	h.config = HasarConfig{
		PortName: portName,
		BaudRate: baudRate,
		Timeout:  800 * time.Millisecond,
	}
	h.isOpen = true
	h.documentOpen = false
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil

	return nil
}

// Close terminates the serial connection
func (h *HasarPrinter) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.isOpen {
		return nil
	}

	h.isOpen = false
	h.documentOpen = false
	return h.port.Close()
}

// IsOpen returns whether the printer connection is active
func (h *HasarPrinter) IsOpen() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isOpen
}

// SendCommand sends a raw IxBatch command string to the printer and returns the parsed response
func (h *HasarPrinter) SendCommand(cmd string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.isOpen {
		return "", fmt.Errorf("impresora Hasar no está conectada")
	}

	_ = h.port.ResetInputBuffer()

	// IxBatch commands use \r\n terminator
	command := cmd + "\r\n"
	if _, err := h.port.Write([]byte(command)); err != nil {
		return "", fmt.Errorf("error enviando comando a impresora Hasar: %w", err)
	}

	return h.readResponse()
}

// sendCommandParsed sends a command and parses the IxBatch response
func (h *HasarPrinter) sendCommandParsed(cmd string) (*HasarResponse, error) {
	raw, err := h.SendCommand(cmd)
	if err != nil {
		return nil, err
	}

	resp := ParseHasarResponse(raw)
	if resp.IsError {
		return resp, fmt.Errorf("error de impresora Hasar: código %d — %s", resp.Code, resp.Message)
	}

	return resp, nil
}

// readResponse reads the serial response until newline or timeout
func (h *HasarPrinter) readResponse() (string, error) {
	buf := make([]byte, 256)
	var result []byte
	deadline := time.Now().Add(h.config.Timeout * 2)

	for time.Now().Before(deadline) {
		n, err := h.port.Read(buf)
		if err != nil {
			if len(result) > 0 {
				return strings.TrimSpace(string(result)), nil
			}
			return "", fmt.Errorf("error leyendo respuesta serial: %w", err)
		}
		if n > 0 {
			result = append(result, buf[:n]...)
			if strings.Contains(string(result), "\n") {
				return strings.TrimSpace(string(result)), nil
			}
		}
		time.Sleep(5 * time.Millisecond)
	}

	return strings.TrimSpace(string(result)), nil
}

// ============================================================================
// IxBatch Command Helpers
// ============================================================================

// ixCommand builds an IxBatch command string: @Command|param1|param2|...
func ixCommand(name string, params ...string) string {
	parts := append([]string{name}, params...)
	return "@" + strings.Join(parts, "|")
}

// ============================================================================
// Fiscal Document Operations
// ============================================================================

// OpenInvoice opens a fiscal receipt (factura fiscal)
func (h *HasarPrinter) OpenInvoice() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if h.documentOpen {
		return fmt.Errorf("ya existe un documento fiscal abierto; ciérrelo antes de abrir uno nuevo")
	}

	cmd := ixCommand("OpenFiscalReceipt")
	if _, err := h.sendCommandParsed(cmd); err != nil {
		return fmt.Errorf("error abriendo factura fiscal: %w", err)
	}

	h.documentOpen = true
	h.documentType = DocFiscalReceipt
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil
	return nil
}

// OpenCreditNote opens a credit note (nota de crédito)
func (h *HasarPrinter) OpenCreditNote() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if h.documentOpen {
		return fmt.Errorf("ya existe un documento fiscal abierto; ciérrelo antes de abrir uno nuevo")
	}

	cmd := ixCommand("OpenCreditNote")
	if _, err := h.sendCommandParsed(cmd); err != nil {
		return fmt.Errorf("error abriendo nota de crédito: %w", err)
	}

	h.documentOpen = true
	h.documentType = DocCreditNote
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil
	return nil
}

// OpenDebitNote opens a debit note (nota de débito)
func (h *HasarPrinter) OpenDebitNote() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if h.documentOpen {
		return fmt.Errorf("ya existe un documento fiscal abierto; ciérrelo antes de abrir uno nuevo")
	}

	cmd := ixCommand("OpenDebitNote")
	if _, err := h.sendCommandParsed(cmd); err != nil {
		return fmt.Errorf("error abriendo nota de débito: %w", err)
	}

	h.documentOpen = true
	h.documentType = DocDebitNote
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil
	return nil
}

// OpenNonFiscalDoc opens a non-fiscal document
func (h *HasarPrinter) OpenNonFiscalDoc() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if h.documentOpen {
		return fmt.Errorf("ya existe un documento abierto; ciérrelo antes de abrir uno nuevo")
	}

	cmd := ixCommand("OpenNonFiscalDoc")
	if _, err := h.sendCommandParsed(cmd); err != nil {
		return fmt.Errorf("error abriendo documento no fiscal: %w", err)
	}

	h.documentOpen = true
	h.documentType = DocNonFiscal
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil
	return nil
}

// PrintItem prints a line item on the current fiscal document
// taxType: 0=exempt, 1=general, 2=reduced, 3=additional
func (h *HasarPrinter) PrintItem(description string, qty, price float64, taxType int) error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para imprimir ítem")
	}

	if description == "" {
		return fmt.Errorf("descripción del ítem no puede estar vacía")
	}
	if qty <= 0 {
		return fmt.Errorf("cantidad debe ser mayor que cero")
	}
	if price < 0 {
		return fmt.Errorf("precio no puede ser negativo")
	}
	if taxType < 0 || taxType > 3 {
		return fmt.Errorf("tipo de impuesto inválido: %d (0=exento, 1=general, 2=reducido, 3=adicional)", taxType)
	}

	cmd := ixCommand("PrintLineItem",
		description,
		fmt.Sprintf("%.3f", qty),
		fmt.Sprintf("%.2f", price),
		strconv.Itoa(taxType),
		QualifierAdd,
	)

	resp, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error imprimiendo ítem: %w", err)
	}

	h.itemCount++
	h.subtotal += qty * price
	_ = resp // Data may contain additional info

	return nil
}

// RefundItem prints a refund/discount line item
func (h *HasarPrinter) RefundItem(description string, qty, price float64, taxType int) error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para imprimir devolución")
	}

	if description == "" {
		return fmt.Errorf("descripción de devolución no puede estar vacía")
	}
	if qty <= 0 {
		return fmt.Errorf("cantidad debe ser mayor que cero")
	}
	if price < 0 {
		return fmt.Errorf("precio no puede ser negativo")
	}
	if taxType < 0 || taxType > 3 {
		return fmt.Errorf("tipo de impuesto inválido: %d", taxType)
	}

	cmd := ixCommand("RefundItem",
		description,
		fmt.Sprintf("%.3f", qty),
		fmt.Sprintf("%.2f", price),
		strconv.Itoa(taxType),
	)

	resp, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error imprimiendo devolución: %w", err)
	}

	h.itemCount--
	h.subtotal -= qty * price
	_ = resp

	return nil
}

// SetCustomerData sets customer information on the current document
// line: line number on receipt (1-4 for header lines)
// name: customer name to print
func (h *HasarPrinter) SetCustomerData(line int, name string) error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para datos del cliente")
	}

	if line < 1 || line > 8 {
		return fmt.Errorf("número de línea inválido: %d (1-8 permitido)", line)
	}
	if name == "" {
		return fmt.Errorf("nombre del cliente no puede estar vacío")
	}

	cmd := ixCommand("SetCustomerData", strconv.Itoa(line), name)
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error estableciendo datos del cliente: %w", err)
	}

	return nil
}

// SetCustomerTIN sets the customer Tax Identification Number (RIF)
func (h *HasarPrinter) SetCustomerTIN(rif string) error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para RIF del cliente")
	}

	if rif == "" {
		return fmt.Errorf("RIF no puede estar vacío")
	}

	cmd := ixCommand("SetCustomerTIN", rif)
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error estableciendo RIF del cliente: %w", err)
	}

	return nil
}

// Subtotal prints the subtotal of the current document
func (h *HasarPrinter) Subtotal() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para subtotal")
	}

	cmd := ixCommand("Subtotal")
	resp, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error imprimiendo subtotal: %w", err)
	}

	// Parse subtotal from response data if available
	if resp.Data != "" {
		h.subtotal, _ = strconv.ParseFloat(resp.Data, 64)
	}

	return nil
}

// TotalTender applies a payment and totalizes the document
// method: "E"=cash, "T"=card, "C"=check, "R"=credit, "e"=electronic
// amount: payment amount
func (h *HasarPrinter) TotalTender(method string, amount float64) error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para pago")
	}

	if amount <= 0 {
		return fmt.Errorf("monto de pago debe ser mayor que cero")
	}
	if method == "" {
		method = PaymentCash
	}

	cmd := ixCommand("TotalTender", method, fmt.Sprintf("%.2f", amount))
	resp, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error aplicando pago: %w", err)
	}

	h.payments = append(h.payments, PaymentEntry{Method: method, Amount: amount})
	_ = resp

	return nil
}

// DirectPayment applies a direct payment without totalization
func (h *HasarPrinter) DirectPayment(method string) error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para pago directo")
	}

	if method == "" {
		method = PaymentCash
	}

	cmd := ixCommand("DirectPayment", method)
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error aplicando pago directo: %w", err)
	}

	return nil
}

// CloseInvoice closes the current fiscal receipt and finalizes it
func (h *HasarPrinter) CloseInvoice() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para cerrar")
	}

	cmd := ixCommand("CloseFiscalReceipt")
	resp, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error cerrando factura fiscal: %w", err)
	}

	// Extract receipt number from response data
	if resp.Data != "" {
		h.lastReceiptNum, _ = strconv.Atoi(resp.Data)
		h.fiscalCounter++
	}

	h.documentOpen = false
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil

	return nil
}

// CloseNonFiscalDoc closes the current non-fiscal document
func (h *HasarPrinter) CloseNonFiscalDoc() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para cerrar")
	}

	cmd := ixCommand("CloseNonFiscalDoc")
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error cerrando documento no fiscal: %w", err)
	}

	h.documentOpen = false
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil

	return nil
}

// Cancel cancels the current document
func (h *HasarPrinter) Cancel() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para cancelar")
	}

	cmd := ixCommand("Cancel")
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error cancelando documento: %w", err)
	}

	h.documentOpen = false
	h.itemCount = 0
	h.subtotal = 0
	h.totalTax = 0
	h.payments = nil

	return nil
}

// LastItemCancel cancels the last printed item
func (h *HasarPrinter) LastItemCancel() error {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()

	if !h.documentOpen {
		return fmt.Errorf("no hay documento abierto para cancelar ítem")
	}

	cmd := ixCommand("LastItemCancel")
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error cancelando último ítem: %w", err)
	}

	if h.itemCount > 0 {
		h.itemCount--
	}

	return nil
}

// ============================================================================
// Reports
// ============================================================================

// PrintXReport prints an X report (report without resetting accumulators)
func (h *HasarPrinter) PrintXReport() error {
	cmd := ixCommand("PrintXReport")
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error imprimiendo reporte X: %w", err)
	}
	return nil
}

// PrintZReport prints a Z report (daily closure, resets accumulators)
func (h *HasarPrinter) PrintZReport() error {
	cmd := ixCommand("PrintZReport")
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error imprimiendo reporte Z: %w", err)
	}
	return nil
}

// DailyClose performs a daily closure
// type: "X" for X closure, "Z" for Z closure
func (h *HasarPrinter) DailyClose(closeType string) error {
	closeType = strings.ToUpper(closeType)
	if closeType != "X" && closeType != "Z" {
		return fmt.Errorf("tipo de cierre diario inválido: %s (use X o Z)", closeType)
	}

	cmd := ixCommand("DailyClose", closeType)
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error realizando cierre diario %s: %w", closeType, err)
	}
	return nil
}

// ============================================================================
// Status and Utility
// ============================================================================

// StatusRequest requests printer status
// mode: status mode character (e.g., "1" for general status, "2" for document status)
func (h *HasarPrinter) StatusRequest(mode string) (*HasarResponse, error) {
	if mode == "" {
		mode = "1"
	}

	cmd := ixCommand("StatusRequest", mode)
	resp, err := h.sendCommandParsed(cmd)
	if err != nil {
		return nil, fmt.Errorf("error solicitando estado: %w", err)
	}

	h.stateMu.Lock()
	h.fiscalCounter, _ = strconv.Atoi(resp.Data)
	h.stateMu.Unlock()

	return resp, nil
}

// Status returns the current printer status as a structured struct
func (h *HasarPrinter) Status() (*HasarStatus, error) {
	cmd := ixCommand("StatusRequest", "1")
	raw, err := h.SendCommand(cmd)
	if err != nil {
		return nil, fmt.Errorf("error consultando estado de impresora: %w", err)
	}

	resp := ParseHasarResponse(raw)
	status := &HasarStatus{
		StatusCode:    resp.Code,
		StatusMessage: resp.Message,
		IsError:       resp.IsError,
	}

	// Parse additional data if present
	if resp.Data != "" {
		parts := strings.Split(resp.Data, "|")
		if len(parts) >= 1 {
			status.FiscalState = parts[0]
		}
		if len(parts) >= 2 {
			status.ItemsCount, _ = strconv.Atoi(parts[1])
		}
		if len(parts) >= 3 {
			status.MemoryFree, _ = strconv.Atoi(parts[2])
		}
	}

	h.stateMu.Lock()
	status.DocumentOpen = h.documentOpen
	h.stateMu.Unlock()

	return status, nil
}

// OpenDrawer opens the cash drawer
// drawer_num: 0 for drawer 1, 1 for drawer 2
func (h *HasarPrinter) OpenDrawer(drawerNum int) error {
	if drawerNum < 0 || drawerNum > 1 {
		return fmt.Errorf("número de gaveta inválido: %d (0 o 1 permitido)", drawerNum)
	}

	cmd := ixCommand("OpenDrawer", strconv.Itoa(drawerNum))
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error abriendo gaveta: %w", err)
	}
	return nil
}

// ============================================================================
// Authentication / Mode Operations
// ============================================================================

// Login authenticates with the printer
// n: operator number or authentication code
func (h *HasarPrinter) Login(n string) error {
	if n == "" {
		return fmt.Errorf("número de operador no puede estar vacío")
	}

	cmd := ixCommand("Login", n)
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error en autenticación: %w", err)
	}
	return nil
}

// Logoff logs off from the printer
func (h *HasarPrinter) Logoff() error {
	cmd := ixCommand("Logoff")
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error en desconexión: %w", err)
	}
	return nil
}

// TrainingMode sets the printer to training mode
// mode: "1" to activate, "0" to deactivate
func (h *HasarPrinter) TrainingMode(mode string) error {
	if mode != "0" && mode != "1" {
		return fmt.Errorf("modo entrenamiento inválido: %s (0=desactivar, 1=activar)", mode)
	}

	cmd := ixCommand("TrainingMode", mode)
	_, err := h.sendCommandParsed(cmd)
	if err != nil {
		return fmt.Errorf("error estableciendo modo entrenamiento: %w", err)
	}
	return nil
}

// ============================================================================
// State Accessors
// ============================================================================

// DocumentOpen returns whether a document is currently open
func (h *HasarPrinter) DocumentOpen() bool {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.documentOpen
}

// ItemCount returns the current number of items in the document
func (h *HasarPrinter) ItemCount() int {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.itemCount
}

// SubtotalAmount returns the current subtotal
func (h *HasarPrinter) SubtotalAmount() float64 {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.subtotal
}

// DocumentType returns the current document type
func (h *HasarPrinter) DocumentType() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.documentType
}

// FiscalCounter returns the fiscal receipt counter
func (h *HasarPrinter) FiscalCounter() int {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.fiscalCounter
}

// LastReceiptNum returns the last receipt number
func (h *HasarPrinter) LastReceiptNum() int {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.lastReceiptNum
}

// ============================================================================
// Response Parsing
// ============================================================================

// ParseHasarResponse parses an IxBatch response string
// Format: @Response|OK/Error|code|message|data
func ParseHasarResponse(raw string) *HasarResponse {
	resp := &HasarResponse{
		Raw:     raw,
		IsError: false,
	}

	if raw == "" {
		resp.IsError = true
		resp.Message = "respuesta vacía de impresora"
		return resp
	}

	// Remove leading @ if present
	raw = strings.TrimPrefix(raw, "@")

	// Split by pipe separator
	parts := strings.Split(raw, "|")
	if len(parts) < 3 {
		resp.IsError = true
		resp.Message = "formato de respuesta inválido: " + raw
		return resp
	}

	resp.Command = parts[0]
	resp.Status = parts[1]

	if code, err := strconv.Atoi(parts[2]); err == nil {
		resp.Code = code
	} else {
		resp.IsError = true
		resp.Message = parts[2]
		return resp
	}

	if len(parts) > 3 {
		resp.Message = parts[3]
	}
	if len(parts) > 4 {
		// Join remaining parts as data
		resp.Data = strings.Join(parts[4:], "|")
	}

	resp.IsError = resp.Status == "Error"
	return resp
}

// ============================================================================
// Factory / Constructor
// ============================================================================

// NewHasarPrinter creates a new HasarPrinter instance (not yet connected)
func NewHasarPrinter() *HasarPrinter {
	return &HasarPrinter{
		isOpen: false,
	}
}

// NewHasarPrinterWithConfig creates and opens a HasarPrinter with the given config
func NewHasarPrinterWithConfig(cfg HasarConfig) (*HasarPrinter, error) {
	h := NewHasarPrinter()
	if err := h.Open(cfg.PortName, cfg.BaudRate); err != nil {
		return nil, err
	}
	return h, nil
}
