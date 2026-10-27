package fiscalprinter

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EpsonPrinter represents a connection to an Epson TM-2000/3000 fiscal printer
// using the IxBatch protocol (same SDK from IFDrivers Argentina as BixolonVE)
type EpsonPrinter struct {
	port     PortConn
	mu       sync.Mutex
	config   EpsonConfig
	isOpen   bool
}

// EpsonConfig holds configuration for the Epson printer
type EpsonConfig struct {
	PortName string
	BaudRate int
	Timeout  time.Duration
}

// DefaultEpsonConfig returns default configuration for Epson TM-2000/3000
func DefaultEpsonConfig(portName string) EpsonConfig {
	return EpsonConfig{
		PortName: portName,
		BaudRate: 115200, // Epson supports higher baud rates
		Timeout:  500 * time.Millisecond, // Faster processing
	}
}

// NewEpsonPrinter creates a new Epson printer instance and opens the serial port
func NewEpsonPrinter(cfg EpsonConfig) (*EpsonPrinter, error) {
	port, err := OpenPort(Config{
		PortName: cfg.PortName,
		BaudRate: cfg.BaudRate,
		Timeout:  800 * time.Millisecond,
	})
	if err != nil {
		return nil, fmt.Errorf("error abriendo puerto Epson %s: %w", cfg.PortName, err)
	}

	return &EpsonPrinter{
		port:   port,
		config: cfg,
		isOpen: true,
	}, nil
}

// Close closes the serial port connection
func (p *EpsonPrinter) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isOpen = false
	return p.port.Close()
}

// IsOpen returns whether the printer connection is open
func (p *EpsonPrinter) IsOpen() bool {
	return p.isOpen
}

// Send sends a raw command to the Epson printer and returns the response
func (p *EpsonPrinter) Send(cmd string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	_ = p.port.ResetInputBuffer()

	command := cmd + "\r\n"
	if _, err := p.port.Write([]byte(command)); err != nil {
		return "", fmt.Errorf("error enviando comando Epson: %w", err)
	}

	return p.readResponse()
}

// readResponse reads the response from the Epson printer
func (p *EpsonPrinter) readResponse() (string, error) {
	buf := make([]byte, 512)
	var result []byte
	deadline := time.Now().Add(p.config.Timeout * 2)

	for time.Now().Before(deadline) {
		n, err := p.port.Read(buf)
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
		time.Sleep(3 * time.Millisecond) // Epson is faster
	}

	return strings.TrimSpace(string(result)), nil
}

// ParseEpsonResponse parses the Epson response format: @Response|OK/Error|code|message
func ParseEpsonResponse(resp string) (status string, code int, message string, err error) {
	if !strings.HasPrefix(resp, "@Response|") {
		return "", 0, "", fmt.Errorf("formato de respuesta invalido: %s", resp)
	}

	parts := strings.SplitN(resp, "|", 4)
	if len(parts) < 3 {
		return "", 0, "", fmt.Errorf("respuesta incompleta: %s", resp)
	}

	status = parts[1]
	if len(parts) >= 3 {
		code, _ = strconv.Atoi(parts[2])
	}
	if len(parts) >= 4 {
		message = parts[3]
	}

	if status == "Error" {
		err = fmt.Errorf("error Epson codigo %d: %s", code, message)
	}

	return status, code, message, err
}

// ---- Fiscal Documents ----

// OpenFiscalReceipt opens a fiscal receipt document
func (p *EpsonPrinter) OpenFiscalReceipt() error {
	resp, err := p.Send("@OpenFiscalReceipt")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// OpenCreditNote opens a credit note document
func (p *EpsonPrinter) OpenCreditNote() error {
	resp, err := p.Send("@OpenCreditNote")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// OpenDebitNote opens a debit note document
func (p *EpsonPrinter) OpenDebitNote() error {
	resp, err := p.Send("@OpenDebitNote")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// OpenNonFiscalDoc opens a non-fiscal document
func (p *EpsonPrinter) OpenNonFiscalDoc() error {
	resp, err := p.Send("@OpenNonFiscalDoc")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// PrintLineItem prints a line item: @PrintLineItem|desc|qty|price|tax_type|qualifier
// tax_type: 0=exempt, 1=general, 2=reduced, 3=additional
func (p *EpsonPrinter) PrintLineItem(description string, qty, price float64, taxType int, qualifier string) error {
	cmd := fmt.Sprintf("@PrintLineItem|%s|%.3f|%.2f|%d|%s", description, qty, price, taxType, qualifier)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// RefundItem processes a refund item: @RefundItem|desc|qty|price|tax_type
func (p *EpsonPrinter) RefundItem(description string, qty, price float64, taxType int) error {
	cmd := fmt.Sprintf("@RefundItem|%s|%.3f|%.2f|%d", description, qty, price, taxType)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// SetCustomerData sets customer data: @SetCustomerData|line|name
func (p *EpsonPrinter) SetCustomerData(line int, name string) error {
	cmd := fmt.Sprintf("@SetCustomerData|%d|%s", line, name)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// SetCustomerTIN sets customer TIN/RIF: @SetCustomerTIN|rif
func (p *EpsonPrinter) SetCustomerTIN(rif string) error {
	cmd := fmt.Sprintf("@SetCustomerTIN|%s", rif)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// Subtotal prints the subtotal
func (p *EpsonPrinter) Subtotal() error {
	resp, err := p.Send("@Subtotal")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// TotalTender processes total tender: @TotalTender|method|amount
func (p *EpsonPrinter) TotalTender(method string, amount float64) error {
	cmd := fmt.Sprintf("@TotalTender|%s|%.2f", method, amount)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// DirectPayment processes a direct payment: @DirectPayment|method
func (p *EpsonPrinter) DirectPayment(method string) error {
	cmd := fmt.Sprintf("@DirectPayment|%s", method)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// CloseFiscalReceipt closes the fiscal receipt
func (p *EpsonPrinter) CloseFiscalReceipt() error {
	resp, err := p.Send("@CloseFiscalReceipt")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// CloseNonFiscalDoc closes a non-fiscal document
func (p *EpsonPrinter) CloseNonFiscalDoc() error {
	resp, err := p.Send("@CloseNonFiscalDoc")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// Cancel cancels the current document
func (p *EpsonPrinter) Cancel() error {
	resp, err := p.Send("@Cancel")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// LastItemCancel cancels the last item
func (p *EpsonPrinter) LastItemCancel() error {
	resp, err := p.Send("@LastItemCancel")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// PrintFiscalText prints fiscal text: @PrintFiscalText|text
func (p *EpsonPrinter) PrintFiscalText(text string) error {
	cmd := fmt.Sprintf("@PrintFiscalText|%s", text)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// PrintNonFiscalText prints non-fiscal text: @PrintNonFiscalText|text|mode
func (p *EpsonPrinter) PrintNonFiscalText(text string, mode int) error {
	cmd := fmt.Sprintf("@PrintNonFiscalText|%s|%d", text, mode)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ---- Reports ----

// PrintXReport prints an X report
func (p *EpsonPrinter) PrintXReport() error {
	resp, err := p.Send("@PrintXReport")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// PrintZReport prints a Z report (daily closure)
func (p *EpsonPrinter) PrintZReport() error {
	resp, err := p.Send("@PrintZReport")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// DailyClose performs a daily close: @DailyClose|type
// type: "Z" for Z report, "X" for X report
func (p *EpsonPrinter) DailyClose(closeType string) error {
	cmd := fmt.Sprintf("@DailyClose|%s", closeType)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ---- Status ----

// StatusRequest requests printer status: @StatusRequest|mode
// mode: 0=general, 1=document, 2=tax rates, 3=payment methods, 4=audit memory
func (p *EpsonPrinter) StatusRequest(mode int) (string, error) {
	cmd := fmt.Sprintf("@StatusRequest|%d", mode)
	resp, err := p.Send(cmd)
	if err != nil {
		return "", err
	}
	status, _, message, parseErr := ParseEpsonResponse(resp)
	if parseErr != nil {
		return resp, parseErr
	}
	if status == "OK" {
		return message, nil
	}
	return resp, fmt.Errorf("status error: %s", message)
}

// OpenDrawer opens the cash drawer: @OpenDrawer|drawer
// drawer: 0 or 1
func (p *EpsonPrinter) OpenDrawer(drawer int) error {
	cmd := fmt.Sprintf("@OpenDrawer|%d", drawer)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ---- Authentication ----

// Login performs user login: @Login|n
func (p *EpsonPrinter) Login(n int) error {
	cmd := fmt.Sprintf("@Login|%d", n)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// Logoff performs user logoff
func (p *EpsonPrinter) Logoff() error {
	resp, err := p.Send("@Logoff")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// TrainingMode sets training mode: @TrainingMode|mode
// mode: 0=off, 1=on
func (p *EpsonPrinter) TrainingMode(mode int) error {
	cmd := fmt.Sprintf("@TrainingMode|%d", mode)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ---- Configuration ----

// ConfigureControllerByOne configures a parameter: @ConfigureControllerByOne|param|value
func (p *EpsonPrinter) ConfigureControllerByOne(param, value string) error {
	cmd := fmt.Sprintf("@ConfigureControllerByOne|%s|%s", param, value)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ProgramClerk programs a clerk: @ProgramClerk|num|pass|name
func (p *EpsonPrinter) ProgramClerk(num int, password, name string) error {
	cmd := fmt.Sprintf("@ProgramClerk|%d|%s|%s", num, password, name)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ProgramPaymentMedia programs a payment media: @ProgramPaymentMedia|num|name
// Epson supports up to 16 payment methods
func (p *EpsonPrinter) ProgramPaymentMedia(num int, name string) error {
	if num < 1 || num > 16 {
		return fmt.Errorf("numero de medio de pago invalido (1-16): %d", num)
	}
	cmd := fmt.Sprintf("@ProgramPaymentMedia|%d|%s", num, name)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ProgramTaxes programs tax rates: @ProgramTaxes|num|rate
func (p *EpsonPrinter) ProgramTaxes(num int, rate float64) error {
	cmd := fmt.Sprintf("@ProgramTaxes|%d|%.2f", num, rate)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// SetHeaderTrailer sets header/trailer lines: @SetHeaderTrailer|line|text
func (p *EpsonPrinter) SetHeaderTrailer(line int, text string) error {
	cmd := fmt.Sprintf("@SetHeaderTrailer|%d|%s", line, text)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// SetDate sets the date: @SetDate|date (format: YYYYMMDD)
func (p *EpsonPrinter) SetDate(date string) error {
	cmd := fmt.Sprintf("@SetDate|%s", date)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// SetTime sets the time: @SetTime|time (format: HHMMSS)
func (p *EpsonPrinter) SetTime(timeStr string) error {
	cmd := fmt.Sprintf("@SetTime|%s", timeStr)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ---- Customer Display (Epson-specific) ----

// DisplayMessage displays a message on the customer display: @DisplayMessage|text
func (p *EpsonPrinter) DisplayMessage(text string) error {
	cmd := fmt.Sprintf("@DisplayMessage|%s", text)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// DisplayDateTime displays the date and time on the customer display: @DisplayDateTime
func (p *EpsonPrinter) DisplayDateTime() error {
	resp, err := p.Send("@DisplayDateTime")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ProgramMessage programs a message for the customer display: @ProgramMessage|num|text
func (p *EpsonPrinter) ProgramMessage(num int, text string) error {
	cmd := fmt.Sprintf("@ProgramMessage|%d|%s", num, text)
	resp, err := p.Send(cmd)
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// ---- Epson-specific Status Types ----

// EpsonPrinterStatus represents the status of an Epson printer
type EpsonPrinterStatus struct {
	StatusCode    int     `json:"status_code"`
	StatusDesc    string  `json:"status_desc"`
	ErrorCode     int     `json:"error_code"`
	ErrorDesc     string  `json:"error_desc"`
	Firmware      string  `json:"firmware"`
	Model         string  `json:"model"`
	MemoryFree    int     `json:"memory_free_bytes"` // 8MB audit memory
	ReceiptNum    int     `json:"receipt_number"`
	LastItemTime  string  `json:"last_item_time"`
}

// EpsonDocumentStatus represents the document status
type EpsonDocumentStatus struct {
	Condition         int     `json:"condition"`
	TypeDocument      int     `json:"type_document"`
	QuantityItems     int     `json:"quantity_items"`
	SubTotalBases     float64 `json:"subtotal_bases"`
	SubTotalTax       float64 `json:"subtotal_tax"`
	AmountPayable     float64 `json:"amount_payable"`
	NumberPayments    int     `json:"number_payments"`
	ItemsInBuffer     int     `json:"items_in_buffer"`
}

// ParseEpsonStatus parses the status response from Epson printer
// Response format: @Response|OK|status_byte|error_byte|firmware|model|memory_free|receipt_num
func ParseEpsonStatus(resp string) EpsonPrinterStatus {
	parts := strings.Split(resp, "|")
	ps := EpsonPrinterStatus{}

	if len(parts) >= 3 {
		ps.StatusCode, _ = strconv.Atoi(parts[2])
		ps.StatusDesc = EpsonStatusDescription(ps.StatusCode)
	}
	if len(parts) >= 4 {
		ps.ErrorCode, _ = strconv.Atoi(parts[3])
		ps.ErrorDesc = EpsonErrorDescription(ps.ErrorCode)
	}
	if len(parts) >= 5 {
		ps.Firmware = parts[4]
	}
	if len(parts) >= 6 {
		ps.Model = parts[5]
	}
	if len(parts) >= 7 {
		ps.MemoryFree, _ = strconv.Atoi(parts[6])
	}
	if len(parts) >= 8 {
		ps.ReceiptNum, _ = strconv.Atoi(parts[7])
	}

	return ps
}

// ParseEpsonDocumentStatus parses the document status response
func ParseEpsonDocumentStatus(resp string) EpsonDocumentStatus {
	parts := strings.Split(resp, "|")
	ds := EpsonDocumentStatus{}

	if len(parts) >= 3 {
		ds.Condition, _ = strconv.Atoi(parts[2])
	}
	if len(parts) >= 4 {
		ds.TypeDocument, _ = strconv.Atoi(parts[3])
	}
	if len(parts) >= 5 {
		ds.QuantityItems, _ = strconv.Atoi(parts[4])
	}
	if len(parts) >= 6 {
		ds.SubTotalBases, _ = strconv.ParseFloat(parts[5], 64)
	}
	if len(parts) >= 7 {
		ds.SubTotalTax, _ = strconv.ParseFloat(parts[6], 64)
	}
	if len(parts) >= 8 {
		ds.AmountPayable, _ = strconv.ParseFloat(parts[7], 64)
	}
	if len(parts) >= 9 {
		ds.NumberPayments, _ = strconv.Atoi(parts[8])
	}
	if len(parts) >= 10 {
		ds.ItemsInBuffer, _ = strconv.Atoi(parts[9])
	}

	return ds
}

// EpsonStatusDescription returns the description for an Epson status byte
func EpsonStatusDescription(code int) string {
	switch code {
	case 0x00:
		return "Estado desconocido"
	case 0x01:
		return "Modo prueba - en espera"
	case 0x02:
		return "Modo prueba - emision fiscal"
	case 0x03:
		return "Modo prueba - emision no fiscal"
	case 0x04:
		return "Modo fiscal - en espera"
	case 0x05:
		return "Modo fiscal - emision fiscal"
	case 0x06:
		return "Modo fiscal - emision no fiscal"
	case 0x07:
		return "Fiscal casi llena - en espera"
	case 0x08:
		return "Fiscal casi llena - emision fiscal"
	case 0x09:
		return "Fiscal casi llena - emision no fiscal"
	case 0x0A:
		return "Memoria fiscal llena - en espera"
	case 0x0B:
		return "Memoria fiscal llena - emision fiscal"
	case 0x0C:
		return "Memoria fiscal llena - emision no fiscal"
	case 0x10:
		return "Epson - Modo entrenamiento"
	case 0x11:
		return "Epson - Display conectado"
	case 0x12:
		return "Epson - Gaveta abierta"
	case 0x13:
		return "Epson - Gaveta cerrada"
	default:
		return fmt.Sprintf("Estado desconocido (0x%02X)", code)
	}
}

// EpsonErrorDescription returns the description for an Epson error code
func EpsonErrorDescription(code int) string {
	switch code {
	case 0x00:
		return "Sin error"
	case 0x01:
		return "Fin papel"
	case 0x02:
		return "Error mecanico papel"
	case 0x03:
		return "Fin papel + error mecanico"
	case 0x10:
		return "Epson - Tapa abierta"
	case 0x11:
		return "Epson - Cutter atascado"
	case 0x12:
		return "Epson - Sobrecalentamiento"
	case 0x50:
		return "Comando invalido"
	case 0x54:
		return "Tasa invalida"
	case 0x58:
		return "Sin directivas"
	case 0x5C:
		return "Comando invalido"
	case 0x60:
		return "Error fiscal"
	case 0x64:
		return "Error memoria fiscal"
	case 0x6C:
		return "Memoria fiscal llena"
	case 0x70:
		return "Buffer completo - reiniciar"
	case 0x80:
		return "Error comunicacion"
	case 0x89:
		return "Sin respuesta"
	case 0x90:
		return "Error LRC"
	case 0x91:
		return "Error interno API"
	case 0x99:
		return "Error apertura archivo"
	case 0xA0:
		return "Epson - Error display"
	case 0xA1:
		return "Epson - Error gaveta"
	case 0xB0:
		return "Epson - Timeout comando"
	default:
		return fmt.Sprintf("Error desconocido (0x%02X)", code)
	}
}

// ---- Convenience Methods (same interface as Hasar/Bixolon) ----

// OpenInvoice opens a fiscal invoice with customer data
func (p *EpsonPrinter) OpenInvoice(rif, name, address, phone string) error {
	if err := p.OpenFiscalReceipt(); err != nil {
		return err
	}
	if rif != "" {
		if err := p.SetCustomerTIN(rif); err != nil {
			return err
		}
	}
	if name != "" {
		if err := p.SetCustomerData(1, name); err != nil {
			return err
		}
	}
	if address != "" {
		if err := p.SetCustomerData(2, address); err != nil {
			return err
		}
	}
	if phone != "" {
		if err := p.SetCustomerData(3, phone); err != nil {
			return err
		}
	}
	return nil
}

// PrintItem prints a line item with tax rate conversion
func (p *EpsonPrinter) PrintItem(description string, qty, price, taxRate float64) error {
	taxType := TaxRateToEpson(taxRate)
	return p.PrintLineItem(description, qty, price, taxType, "")
}

// TaxRateToEpson converts a tax rate percentage to Epson tax type
func TaxRateToEpson(taxRate float64) int {
	switch {
	case taxRate == 0:
		return 0 // exempt
	case taxRate < 12:
		return 2 // reduced
	case taxRate >= 12:
		return 1 // general
	default:
		return 3 // additional
	}
}

// CloseInvoice closes the fiscal receipt
func (p *EpsonPrinter) CloseInvoice() error {
	return p.CloseFiscalReceipt()
}

// GetPrinterStatus returns the printer status
func (p *EpsonPrinter) GetPrinterStatus() (EpsonPrinterStatus, error) {
	resp, err := p.StatusRequest(0)
	if err != nil {
		return EpsonPrinterStatus{}, err
	}
	return ParseEpsonStatus(resp), nil
}

// GetDocumentStatus returns the document status
func (p *EpsonPrinter) GetDocumentStatus() (EpsonDocumentStatus, error) {
	resp, err := p.StatusRequest(1)
	if err != nil {
		return EpsonDocumentStatus{}, err
	}
	return ParseEpsonDocumentStatus(resp), nil
}

// GetS1PrinterData returns S1 printer data (alias for compatibility)
func (p *EpsonPrinter) GetS1PrinterData() (*S1PrinterData, error) {
	resp, err := p.StatusRequest(0)
	if err != nil {
		return nil, err
	}
	status := ParseEpsonStatus(resp)
	return &S1PrinterData{
		MachineNumber:   status.Model,
		AuditCounter:    status.ReceiptNum,
		CurrentDateTime: time.Now().Format("2006-01-02 15:04:05"),
	}, nil
}

// GetS3PrinterData returns S3 printer data (tax rates)
func (p *EpsonPrinter) GetS3PrinterData() (*S3PrinterData, error) {
	resp, err := p.StatusRequest(2)
	if err != nil {
		return nil, err
	}
	// Parse tax rate response
	parts := strings.Split(resp, "|")
	s3 := &S3PrinterData{}
	if len(parts) >= 1 {
		s3.Tax1, _ = strconv.ParseFloat(parts[0], 64)
	}
	if len(parts) >= 2 {
		s3.Tax2, _ = strconv.ParseFloat(parts[1], 64)
	}
	if len(parts) >= 3 {
		s3.Tax3, _ = strconv.ParseFloat(parts[2], 64)
	}
	return s3, nil
}

// ---- Compatibility aliases (wrap primary IxBatch methods) ----

// PrintXReportCompat prints an X report (compatibility alias)
func (p *EpsonPrinter) PrintXReportCompat() error {
	resp, err := p.Send("@PrintXReport")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// PrintZReportCompat prints a Z report (compatibility alias)
func (p *EpsonPrinter) PrintZReportCompat() error {
	resp, err := p.Send("@PrintZReport")
	if err != nil {
		return err
	}
	_, _, _, parseErr := ParseEpsonResponse(resp)
	return parseErr
}

// OpenDrawerCompat opens the cash drawer (compatibility alias)
func (p *EpsonPrinter) OpenDrawerCompat() error {
	return p.OpenDrawer(0)
}

// OpenNonFiscalCompat opens a non-fiscal document (compatibility alias)
func (p *EpsonPrinter) OpenNonFiscalCompat() error {
	return p.OpenNonFiscalDoc()
}

// PrintNonFiscalTextCompat prints non-fiscal text (compatibility alias)
func (p *EpsonPrinter) PrintNonFiscalTextCompat(text string) error {
	return p.PrintNonFiscalText(text, 0)
}

// CloseNonFiscalCompat closes a non-fiscal document (compatibility alias)
func (p *EpsonPrinter) CloseNonFiscalCompat() error {
	return p.CloseNonFiscalDoc()
}
