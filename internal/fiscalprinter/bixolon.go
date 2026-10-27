package fiscalprinter

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Bixolon IxBatch Protocol Constants
// ============================================================================

// IxBatch command prefixes
const (
	IxBatchSeparator = "|"
	IxBatchPrefix    = "@"
)

// IxBatch response status
const (
	IxBatchOK    = "OK"
	IxBatchError = "Error"
)

// Bixolon status codes (IxBatch protocol)
const (
	BixStatusReady          = 0x05 // Printer ready
	BixStatusDocOpen        = 0x04 // Document open
	BixStatusFiscalFull     = 0x0A // Fiscal memory full
	BixStatusError          = 0x50 // Command error
	BixStatusPaperEnd       = 0x01 // Paper end
	BixStatusPaperError     = 0x02 // Paper mechanism error
	BixStatusInvalidTax     = 0x54 // Invalid tax rate
	BixStatusNoDirectives   = 0x58 // No directives
	BixStatusFiscalError    = 0x60 // Fiscal error
	BixStatusMemFiscalError = 0x64 // Fiscal memory error
	BixStatusMemFiscalFull  = 0x6C // Fiscal memory full
	BixStatusBufferFull     = 0x70 // Buffer full
	BixStatusCommError      = 0x80 // Communication error
	BixStatusNoResponse     = 0x89 // No response
	BixStatusLRCError       = 0x90 // LRC error
	BixStatusInternalError  = 0x91 // Internal API error
	BixStatusFileError      = 0x99 // File open error
)

// Payment methods
const (
	PayMethodCash     = "cash"
	PayMethodCard     = "card"
	PayMethodCheck    = "check"
	PayMethodCredit   = "credit"
	PayMethodVoucher  = "voucher"
	PayMethodTransfer = "transfer"
	PayMethodOther    = "other"
)

// Document types
const (
	DocTypeFiscalReceipt = "fiscal_receipt"
	DocTypeCreditNote    = "credit_note"
	DocTypeDebitNote     = "debit_note"
	DocTypeNonFiscal     = "non_fiscal"
)

// Tax type qualifiers for line items
const (
	TaxTypeExempt     = "exempt"
	TaxTypeGeneral    = "general"
	TaxTypeReduced    = "reduced"
	TaxTypeAdditional = "additional"
)

// Item qualifiers
const (
	ItemQualifierSale     = "sale"
	ItemQualifierReturn   = "return"
	ItemQualifierDiscount = "discount"
)

// Report types
const (
	ReportTypeX = "X"
	ReportTypeZ = "Z"
)

// Daily close types
const (
	DailyCloseTypeX = "X"
	DailyCloseTypeZ = "Z"
)

// Status request modes
const (
	StatusModeGeneral  = "general"
	StatusModeDocument = "document"
	StatusModeTaxRates = "tax_rates"
	StatusModePayments = "payments"
	StatusModeAudit    = "audit"
)

// Training mode
const (
	TrainingModeOn  = "on"
	TrainingModeOff = "off"
)

// Drawer numbers
const (
	Drawer1 = 1
	Drawer2 = 2
)

// ============================================================================
// BixolonPrinter Struct
// ============================================================================

// BixolonPrinter represents a connection to a Bixolon fiscal printer
// using the IxBatch protocol (shared with Hasar via BixolonVE SDK)
type BixolonPrinter struct {
	port   PortConn
	mu     sync.Mutex
	config BixolonConfig
	isOpen bool
}

// BixolonConfig holds configuration for the Bixolon printer
type BixolonConfig struct {
	PortName string
	BaudRate int
	Timeout  time.Duration
}

// DefaultBixolonConfig returns default configuration for Bixolon printer
func DefaultBixolonConfig(portName string) BixolonConfig {
	return BixolonConfig{
		PortName: portName,
		BaudRate: 9600,
		Timeout:  800 * time.Millisecond,
	}
}

// ============================================================================
// Factory Pattern
// ============================================================================

// NewBixolonPrinter creates a new BixolonPrinter instance
func NewBixolonPrinter(cfg BixolonConfig) (*BixolonPrinter, error) {
	port, err := OpenPort(Config{
		PortName: cfg.PortName,
		BaudRate: cfg.BaudRate,
		Timeout:  cfg.Timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("error abriendo puerto Bixolon %s: %w", cfg.PortName, err)
	}

	return &BixolonPrinter{
		port:   port,
		config: cfg,
		isOpen: true,
	}, nil
}

// Close closes the printer connection
func (bp *BixolonPrinter) Close() error {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	bp.isOpen = false
	return bp.port.Close()
}

// IsOpen returns whether the printer connection is open
func (bp *BixolonPrinter) IsOpen() bool {
	return bp.isOpen
}

// ============================================================================
// Low-level Communication
// ============================================================================

// sendCommand sends a raw IxBatch command and returns the response
func (bp *BixolonPrinter) sendCommand(cmd string) (string, error) {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	_ = bp.port.ResetInputBuffer()

	command := IxBatchPrefix + cmd + "\r\n"
	if _, err := bp.port.Write([]byte(command)); err != nil {
		return "", fmt.Errorf("error enviando comando Bixolon: %w", err)
	}

	return bp.readResponse()
}

// readResponse reads the response from the printer
func (bp *BixolonPrinter) readResponse() (string, error) {
	buf := make([]byte, 256)
	var result []byte
	deadline := time.Now().Add(bp.config.Timeout * 2)

	for time.Now().Before(deadline) {
		n, err := bp.port.Read(buf)
		if err != nil {
			if len(result) > 0 {
				return strings.TrimSpace(string(result)), nil
			}
			return "", err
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
// Response Parsing
// ============================================================================

// IxBatchResponse represents a parsed IxBatch response
type IxBatchResponse struct {
	Status  string // OK or Error
	Code    int
	Message string
	Raw     string
}

// ParseIxBatchResponse parses an IxBatch response string
// Format: @Response|OK/Error|code|message
func ParseIxBatchResponse(resp string) IxBatchResponse {
	resp = strings.TrimSpace(resp)
	ibr := IxBatchResponse{Raw: resp}

	// Remove @ prefix if present
	resp = strings.TrimPrefix(resp, IxBatchPrefix)

	parts := strings.Split(resp, IxBatchSeparator)
	if len(parts) < 2 {
		ibr.Status = IxBatchError
		ibr.Message = "invalid response format"
		return ibr
	}

	// parts[0] should be "Response"
	if len(parts) >= 2 {
		ibr.Status = parts[1]
	}
	if len(parts) >= 3 {
		ibr.Code, _ = strconv.Atoi(parts[2])
	}
	if len(parts) >= 4 {
		ibr.Message = parts[3]
	}

	return ibr
}

// IsOK returns true if the response indicates success
func (ibr IxBatchResponse) IsOK() bool {
	return strings.EqualFold(ibr.Status, IxBatchOK)
}

// IsError returns true if the response indicates an error
func (ibr IxBatchResponse) IsError() bool {
	return strings.EqualFold(ibr.Status, IxBatchError)
}

// ============================================================================
// Fiscal Document Commands
// ============================================================================

// OpenFiscalReceipt opens a fiscal receipt document
func (bp *BixolonPrinter) OpenFiscalReceipt() error {
	resp, err := bp.sendCommand("OpenFiscalReceipt")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error abriendo factura fiscal: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// OpenCreditNote opens a credit note document
func (bp *BixolonPrinter) OpenCreditNote() error {
	resp, err := bp.sendCommand("OpenCreditNote")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error abriendo nota de credito: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// OpenDebitNote opens a debit note document
func (bp *BixolonPrinter) OpenDebitNote() error {
	resp, err := bp.sendCommand("OpenDebitNote")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error abriendo nota de debito: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// OpenNonFiscalDoc opens a non-fiscal document
func (bp *BixolonPrinter) OpenNonFiscalDoc() error {
	resp, err := bp.sendCommand("OpenNonFiscalDoc")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error abriendo documento no fiscal: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Line Item Commands
// ============================================================================

// PrintLineItem prints a line item in the current document
// Format: @PrintLineItem|desc|qty|price|tax_type|qualifier
func (bp *BixolonPrinter) PrintLineItem(description string, qty, price float64, taxType, qualifier string) error {
	cmd := fmt.Sprintf("PrintLineItem%s%s%s%.3f%s%.2f%s%s%s%s",
		IxBatchSeparator, description,
		IxBatchSeparator, qty,
		IxBatchSeparator, price,
		IxBatchSeparator, taxType,
		IxBatchSeparator, qualifier)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error imprimiendo item: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// RefundItem refunds an item
// Format: @RefundItem|desc|qty|price|tax_type
func (bp *BixolonPrinter) RefundItem(description string, qty, price float64, taxType string) error {
	cmd := fmt.Sprintf("RefundItem%s%s%s%.3f%s%.2f%s%s",
		IxBatchSeparator, description,
		IxBatchSeparator, qty,
		IxBatchSeparator, price,
		IxBatchSeparator, taxType)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en devolucion: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Customer Data Commands
// ============================================================================

// SetCustomerData sets customer data for the document
// Format: @SetCustomerData|line|name
func (bp *BixolonPrinter) SetCustomerData(line int, name string) error {
	cmd := fmt.Sprintf("SetCustomerData%s%d%s%s", IxBatchSeparator, line, IxBatchSeparator, name)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error estableciendo datos cliente: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// SetCustomerTIN sets the customer Tax Identification Number (RIF)
// Format: @SetCustomerTIN|rif
func (bp *BixolonPrinter) SetCustomerTIN(rif string) error {
	cmd := fmt.Sprintf("SetCustomerTIN%s%s", IxBatchSeparator, rif)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error estableciendo RIF: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Payment Commands
// ============================================================================

// Subtotal prints the subtotal of the current document
func (bp *BixolonPrinter) Subtotal() error {
	resp, err := bp.sendCommand("Subtotal")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en subtotal: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// TotalTender closes the document with a tender/payment
// Format: @TotalTender|method|amount
func (bp *BixolonPrinter) TotalTender(method string, amount float64) error {
	cmd := fmt.Sprintf("TotalTender%s%s%s%.2f", IxBatchSeparator, method, IxBatchSeparator, amount)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en total tender: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// DirectPayment makes a direct payment without closing
// Format: @DirectPayment|method
func (bp *BixolonPrinter) DirectPayment(method string) error {
	cmd := fmt.Sprintf("DirectPayment%s%s", IxBatchSeparator, method)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en pago directo: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Close/Cancel Commands
// ============================================================================

// CloseFiscalReceipt closes the current fiscal receipt
func (bp *BixolonPrinter) CloseFiscalReceipt() error {
	resp, err := bp.sendCommand("CloseFiscalReceipt")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error cerrando factura: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// CloseNonFiscalDoc closes the current non-fiscal document
func (bp *BixolonPrinter) CloseNonFiscalDoc() error {
	resp, err := bp.sendCommand("CloseNonFiscalDoc")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error cerrando documento no fiscal: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// Cancel cancels the current document
func (bp *BixolonPrinter) Cancel() error {
	resp, err := bp.sendCommand("Cancel")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error cancelando documento: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// LastItemCancel cancels the last item printed
func (bp *BixolonPrinter) LastItemCancel() error {
	resp, err := bp.sendCommand("LastItemCancel")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error cancelando ultimo item: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// LastItemDiscount applies a discount to the last item
// Format: @LastItemDiscount|amount|qualifier
func (bp *BixolonPrinter) LastItemDiscount(amount float64, qualifier string) error {
	cmd := fmt.Sprintf("LastItemDiscount%s%.2f%s%s", IxBatchSeparator, amount, IxBatchSeparator, qualifier)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en descuento ultimo item: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Text Printing Commands
// ============================================================================

// PrintFiscalText prints fiscal text in the current document
// Format: @PrintFiscalText|text
func (bp *BixolonPrinter) PrintFiscalText(text string) error {
	cmd := fmt.Sprintf("PrintFiscalText%s%s", IxBatchSeparator, text)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error imprimiendo texto fiscal: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// PrintNonFiscalText prints non-fiscal text
// Format: @PrintNonFiscalText|text|mode
func (bp *BixolonPrinter) PrintNonFiscalText(text string, mode string) error {
	cmd := fmt.Sprintf("PrintNonFiscalText%s%s%s%s", IxBatchSeparator, text, IxBatchSeparator, mode)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error imprimiendo texto no fiscal: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Report Commands
// ============================================================================

// PrintXReport prints an X report
func (bp *BixolonPrinter) PrintXReport() error {
	resp, err := bp.sendCommand("PrintXReport")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error imprimiendo reporte X: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// PrintZReport prints a Z report (daily closure)
func (bp *BixolonPrinter) PrintZReport() error {
	resp, err := bp.sendCommand("PrintZReport")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error imprimiendo reporte Z: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// DailyClose performs a daily close
// Format: @DailyClose|type
func (bp *BixolonPrinter) DailyClose(closeType string) error {
	cmd := fmt.Sprintf("DailyClose%s%s", IxBatchSeparator, closeType)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en cierre diario: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// DailyCloseByDate performs a daily close by date range
// Format: @DailyCloseByDate|from|to
func (bp *BixolonPrinter) DailyCloseByDate(from, to string) error {
	cmd := fmt.Sprintf("DailyCloseByDate%s%s%s%s", IxBatchSeparator, from, IxBatchSeparator, to)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en cierre diario por fecha: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// DailyCloseByNumber performs a daily close by number range
// Format: @DailyCloseByNumber|from|to
func (bp *BixolonPrinter) DailyCloseByNumber(from, to int) error {
	cmd := fmt.Sprintf("DailyCloseByNumber%s%d%s%d", IxBatchSeparator, from, IxBatchSeparator, to)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en cierre diario por numero: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Status Commands
// ============================================================================

// StatusRequest requests printer status
// Format: @StatusRequest|mode
func (bp *BixolonPrinter) StatusRequest(mode string) (IxBatchResponse, error) {
	cmd := fmt.Sprintf("StatusRequest%s%s", IxBatchSeparator, mode)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return IxBatchResponse{}, err
	}
	return ParseIxBatchResponse(resp), nil
}

// StatusExtra requests extra status information
func (bp *BixolonPrinter) StatusExtra() (IxBatchResponse, error) {
	resp, err := bp.sendCommand("StatusExtra")
	if err != nil {
		return IxBatchResponse{}, err
	}
	return ParseIxBatchResponse(resp), nil
}

// OpenDrawer opens the cash drawer
// Format: @OpenDrawer|drawer
func (bp *BixolonPrinter) OpenDrawer(drawer int) error {
	cmd := fmt.Sprintf("OpenDrawer%s%d", IxBatchSeparator, drawer)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error abriendo gaveta: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Session Commands
// ============================================================================

// Login logs in to the printer
// Format: @Login|n
func (bp *BixolonPrinter) Login(n int) error {
	cmd := fmt.Sprintf("Login%s%d", IxBatchSeparator, n)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en login: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// Logoff logs off from the printer
func (bp *BixolonPrinter) Logoff() error {
	resp, err := bp.sendCommand("Logoff")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en logoff: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// TrainingMode sets the training mode
// Format: @TrainingMode|mode
func (bp *BixolonPrinter) TrainingMode(mode string) error {
	cmd := fmt.Sprintf("TrainingMode%s%s", IxBatchSeparator, mode)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en modo entrenamiento: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Additional Commands
// ============================================================================

// Reprint reprints the last document
func (bp *BixolonPrinter) Reprint() error {
	resp, err := bp.sendCommand("Reprint")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en reimpresion: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ReprintByDate reprints documents by date range
func (bp *BixolonPrinter) ReprintByDate(from, to string) error {
	cmd := fmt.Sprintf("ReprintByDate%s%s%s%s", IxBatchSeparator, from, IxBatchSeparator, to)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en reimpresion por fecha: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ReprintByNumber reprints documents by number range
func (bp *BixolonPrinter) ReprintByNumber(from, to int) error {
	cmd := fmt.Sprintf("ReprintByNumber%s%d%s%d", IxBatchSeparator, from, IxBatchSeparator, to)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error en reimpresion por numero: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Non-Fiscal Cash Commands
// ============================================================================

// PrintCashItem prints a cash item (non-fiscal cash receipt)
// Format: @PrintCashItem|desc|qty|price|tax_type
func (bp *BixolonPrinter) PrintCashItem(description string, qty, price float64, taxType string) error {
	cmd := fmt.Sprintf("PrintCashItem%s%s%s%.3f%s%.2f%s%s",
		IxBatchSeparator, description,
		IxBatchSeparator, qty,
		IxBatchSeparator, price,
		IxBatchSeparator, taxType)
	resp, err := bp.sendCommand(cmd)
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error imprimiendo item de caja: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// CloseCashReceipt closes a cash receipt
func (bp *BixolonPrinter) CloseCashReceipt() error {
	resp, err := bp.sendCommand("CloseCashReceipt")
	if err != nil {
		return err
	}
	ibr := ParseIxBatchResponse(resp)
	if ibr.IsError() {
		return fmt.Errorf("error cerrando recibo de caja: %s (code: %d)", ibr.Message, ibr.Code)
	}
	return nil
}

// ============================================================================
// Status Code Helpers
// ============================================================================

// BixolonStatusDescription returns the description for a Bixolon status code
func BixolonStatusDescription(code int) string {
	switch code {
	case BixStatusReady:
		return "Impresora lista"
	case BixStatusDocOpen:
		return "Documento abierto"
	case BixStatusFiscalFull:
		return "Memoria fiscal llena"
	case BixStatusError:
		return "Error de comando"
	case BixStatusPaperEnd:
		return "Fin de papel"
	case BixStatusPaperError:
		return "Error mecanico papel"
	case BixStatusInvalidTax:
		return "Tasa invalida"
	case BixStatusNoDirectives:
		return "Sin directivas"
	case BixStatusFiscalError:
		return "Error fiscal"
	case BixStatusMemFiscalError:
		return "Error memoria fiscal"
	case BixStatusMemFiscalFull:
		return "Memoria fiscal llena"
	case BixStatusBufferFull:
		return "Buffer completo"
	case BixStatusCommError:
		return "Error comunicacion"
	case BixStatusNoResponse:
		return "Sin respuesta"
	case BixStatusLRCError:
		return "Error LRC"
	case BixStatusInternalError:
		return "Error interno API"
	case BixStatusFileError:
		return "Error apertura archivo"
	default:
		return fmt.Sprintf("Estado desconocido (0x%02X)", code)
	}
}

// ============================================================================
// Convenience Methods (same interface as HasarPrinter/Printer)
// ============================================================================

// OpenInvoice opens a fiscal invoice with customer data
func (bp *BixolonPrinter) OpenInvoice(rif, name, address, phone string) error {
	if err := bp.OpenFiscalReceipt(); err != nil {
		return err
	}
	if rif != "" {
		if err := bp.SetCustomerTIN(rif); err != nil {
			return err
		}
	}
	if name != "" {
		if err := bp.SetCustomerData(1, name); err != nil {
			return err
		}
	}
	if address != "" {
		if err := bp.SetCustomerData(2, address); err != nil {
			return err
		}
	}
	if phone != "" {
		if err := bp.SetCustomerData(3, phone); err != nil {
			return err
		}
	}
	return nil
}

// PrintItem prints a line item with tax rate conversion
func (bp *BixolonPrinter) PrintItem(description string, qty, price, taxRate float64) error {
	taxType := taxTypeFromRate(taxRate)
	return bp.PrintLineItem(description, qty, price, taxType, ItemQualifierSale)
}

// PrintComment prints a comment/fiscal text
func (bp *BixolonPrinter) PrintComment(comment string) error {
	return bp.PrintFiscalText(comment)
}

// CloseInvoice closes the current fiscal receipt
func (bp *BixolonPrinter) CloseInvoice() error {
	return bp.CloseFiscalReceipt()
}

// OpenCreditNote opens a credit note with customer data
func (bp *BixolonPrinter) OpenCreditNoteFull(rif, name, address string, invoiceNum, originalDate, fiscalSerial string) error {
	if err := bp.OpenCreditNote(); err != nil {
		return err
	}
	if rif != "" {
		if err := bp.SetCustomerTIN(rif); err != nil {
			return err
		}
	}
	if name != "" {
		if err := bp.SetCustomerData(1, name); err != nil {
			return err
		}
	}
	if address != "" {
		if err := bp.SetCustomerData(2, address); err != nil {
			return err
		}
	}
	return nil
}

// PrintCreditNoteItem prints a credit note line item
func (bp *BixolonPrinter) PrintCreditNoteItem(description string, qty, price float64, taxType int) error {
	taxStr := taxTypeFromInt(taxType)
	return bp.PrintLineItem(description, qty, price, taxStr, ItemQualifierSale)
}

// OpenDebitNote opens a debit note with customer data
func (bp *BixolonPrinter) OpenDebitNoteFull(rif, name, address string, invoiceNum, originalDate, fiscalSerial string) error {
	if err := bp.OpenDebitNote(); err != nil {
		return err
	}
	if rif != "" {
		if err := bp.SetCustomerTIN(rif); err != nil {
			return err
		}
	}
	if name != "" {
		if err := bp.SetCustomerData(1, name); err != nil {
			return err
		}
	}
	if address != "" {
		if err := bp.SetCustomerData(2, address); err != nil {
			return err
		}
	}
	return nil
}

// PrintDebitNoteItem prints a debit note line item
func (bp *BixolonPrinter) PrintDebitNoteItem(description string, qty, price float64, taxType int) error {
	taxStr := taxTypeFromInt(taxType)
	return bp.PrintLineItem(description, qty, price, taxStr, ItemQualifierSale)
}

// OpenNonFiscal opens a non-fiscal document
func (bp *BixolonPrinter) OpenNonFiscal() error {
	return bp.OpenNonFiscalDoc()
}

// PrintNonFiscalTextLine prints non-fiscal text (convenience, single arg)
func (bp *BixolonPrinter) PrintNonFiscalTextLine(text string) error {
	return bp.PrintNonFiscalTextMode(text, "normal")
}

// PrintNonFiscalTextMode prints non-fiscal text with mode
func (bp *BixolonPrinter) PrintNonFiscalTextMode(text, mode string) error {
	return bp.PrintNonFiscalText(text, mode)
}

// PrintNonFiscalContent prints non-fiscal content
func (bp *BixolonPrinter) PrintNonFiscalContent(text string) error {
	return bp.PrintNonFiscalText(text, "content")
}

// CloseNonFiscal closes the current non-fiscal document
func (bp *BixolonPrinter) CloseNonFiscal() error {
	return bp.CloseNonFiscalDoc()
}

// GetPrinterStatus gets the printer status
func (bp *BixolonPrinter) GetPrinterStatus() (PrinterStatus, error) {
	ibr, err := bp.StatusRequest(StatusModeGeneral)
	if err != nil {
		return PrinterStatus{}, err
	}
	ps := PrinterStatus{
		StatusCode: ibr.Code,
		StatusDesc: BixolonStatusDescription(ibr.Code),
	}
	if ibr.IsError() {
		ps.ErrorCode = ibr.Code
		ps.ErrorDesc = ibr.Message
	}
	return ps, nil
}

// GetDocumentStatus gets the document status
func (bp *BixolonPrinter) GetDocumentStatus() (DocumentStatus, error) {
	ibr, err := bp.StatusRequest(StatusModeDocument)
	if err != nil {
		return DocumentStatus{}, err
	}
	ds := DocumentStatus{}
	if ibr.IsOK() {
		// Parse document status from response message
		parts := strings.Split(ibr.Message, ",")
		if len(parts) >= 1 {
			ds.Condition, _ = strconv.Atoi(parts[0])
		}
		if len(parts) >= 2 {
			ds.TypeDocument, _ = strconv.Atoi(parts[1])
		}
	}
	return ds, nil
}

// GetS1PrinterData gets S1 printer data
func (bp *BixolonPrinter) GetS1PrinterData() (*S1PrinterData, error) {
	ibr, err := bp.StatusRequest(StatusModeGeneral)
	if err != nil {
		return nil, err
	}
	s1 := &S1PrinterData{}
	if ibr.IsOK() {
		parts := strings.Split(ibr.Message, ",")
		if len(parts) >= 1 {
			s1.MachineNumber = parts[0]
		}
		if len(parts) >= 2 {
			s1.RIF = parts[1]
		}
	}
	return s1, nil
}

// GetS3PrinterData gets S3 printer data (tax rates)
func (bp *BixolonPrinter) GetS3PrinterData() (*S3PrinterData, error) {
	ibr, err := bp.StatusRequest(StatusModeTaxRates)
	if err != nil {
		return nil, err
	}
	s3 := &S3PrinterData{}
	if ibr.IsOK() {
		parts := strings.Split(ibr.Message, ",")
		if len(parts) >= 1 {
			s3.Tax1, _ = strconv.ParseFloat(parts[0], 64)
		}
		if len(parts) >= 2 {
			s3.Tax2, _ = strconv.ParseFloat(parts[1], 64)
		}
		if len(parts) >= 3 {
			s3.Tax3, _ = strconv.ParseFloat(parts[2], 64)
		}
	}
	return s3, nil
}

// ============================================================================
// Helper Functions
// ============================================================================

// taxTypeFromRate converts a tax rate to a tax type string
func taxTypeFromRate(taxRate float64) string {
	switch {
	case taxRate == 0:
		return TaxTypeExempt
	case taxRate < 12:
		return TaxTypeReduced
	case taxRate >= 12:
		return TaxTypeAdditional
	default:
		return TaxTypeGeneral
	}
}

// taxTypeFromInt converts an integer tax type to string
func taxTypeFromInt(taxType int) string {
	switch taxType {
	case 0:
		return TaxTypeExempt
	case 1:
		return TaxTypeGeneral
	case 2:
		return TaxTypeReduced
	case 3:
		return TaxTypeAdditional
	default:
		return TaxTypeGeneral
	}
}
