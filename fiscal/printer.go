// Package fiscal provides a high-level wrapper around the fiscal printer driver.
//
// In Venezuela, fiscal printers are required by law (SENIAT) for all sales.
// This package wraps the low-level driver (erpgow/internal/fiscalprinter) with
// convenience methods, error handling, and graceful degradation: if the printer
// fails, sales are still recorded and queued for reprint.
package fiscal

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"erpgow/fiscalprinteradapter"
)

// SaleItem represents a single line item for fiscal printing.
type SaleItem struct {
	Description string
	Quantity    float64
	UnitPrice   float64
	TaxType     int // 0=exempt, 1=general(16%), 2=reduced(8%), 3=additional
}

// SalePayment represents a payment method and amount for fiscal printing.
type SalePayment struct {
	Method string // "cash", "card", "transfer"
	Amount float64
}

// FiscalWrapper wraps a fiscal printer driver with lifecycle management.
// Soporta tanto puerto serial real (COM1, /dev/ttyUSB0) como simulador HTTP.
type FiscalWrapper struct {
	useHTTP bool

	// Serial driver
	driver fiscalprinteradapter.PrinterDriver

	// HTTP driver (simulador)
	httpDriver *HTTPDriver

	port  string
	baud  int
	brand string
	mu    sync.Mutex
}

// NewFiscalWrapper creates a new fiscal printer wrapper.
// Si port empieza con "http", usa el simulador fiscal vía HTTP.
// Si no, usa el driver serial nativo de ERPGo.
func NewFiscalWrapper(brand, port string, baud int) (*FiscalWrapper, error) {
	if brand == "" {
		brand = "epson"
	}
	if port == "" {
		port = "COM1"
	}
	if baud == 0 {
		baud = 9600
	}

	fw := &FiscalWrapper{
		port:  port,
		baud:  baud,
		brand: strings.ToLower(brand),
	}

	if strings.HasPrefix(strings.ToLower(port), "http") {
		fw.useHTTP = true
		fw.httpDriver = NewHTTPDriver(port, brand)
		log.Printf("🖨️  Usando simulador fiscal en %s", port)
	} else {
		fw.useHTTP = false
		driver, err := fiscalprinteradapter.NewDriver(brand)
		if err != nil {
			return nil, fmt.Errorf("error creando driver fiscal: %w", err)
		}
		fw.driver = driver
		log.Printf("🖨️  Usando impresora fiscal serial %s (%d baud)", port, baud)
	}

	return fw, nil
}

// Close closes the fiscal printer connection.
func (fw *FiscalWrapper) Close() error {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useHTTP {
		if fw.httpDriver != nil {
			return fw.httpDriver.Close()
		}
		return nil
	}

	if fw.driver != nil {
		if err := fw.driver.Close(); err != nil {
			log.Printf("⚠️  Error cerrando impresora fiscal: %v", err)
			return err
		}
	}

	log.Println("✅ Impresora fiscal cerrada correctamente")
	return nil
}

// PrintInvoice prints a fiscal invoice (documento fiscal).
// Returns the fiscal number assigned by the printer, or an error.
// This method is safe to call even if the printer is disconnected — errors are logged
// and returned, but the caller should not block the sale recording.
func (fw *FiscalWrapper) PrintInvoice(items []SaleItem, payments []SalePayment, customerRIF, customerName string) (string, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useHTTP {
		return fw.printInvoiceHTTP(items, payments, customerRIF, customerName)
	}
	return fw.printInvoiceSerial(items, payments, customerRIF, customerName)
}

// printInvoiceHTTP imprime usando el simulador fiscal vía HTTP.
func (fw *FiscalWrapper) printInvoiceHTTP(items []SaleItem, payments []SalePayment, customerRIF, customerName string) (string, error) {
	if fw.httpDriver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}

	// Abrir conexión con el simulador
	if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error conectando al simulador: %w", err)
	}
	defer fw.httpDriver.Close()

	// Abrir documento fiscal
	if err := fw.httpDriver.OpenInvoice(); err != nil {
		return "", fmt.Errorf("error abriendo factura fiscal: %w", err)
	}

	// Imprimir items
	for i, item := range items {
		desc := item.Description
		if desc == "" {
			desc = fmt.Sprintf("Producto %d", i+1)
		}
		if err := fw.httpDriver.PrintItem(desc, item.Quantity, item.UnitPrice, item.TaxType); err != nil {
			return "", fmt.Errorf("error imprimiendo item %d (%s): %w", i+1, desc, err)
		}
	}

	// Subtotal
	if err := fw.httpDriver.Subtotal(); err != nil {
		return "", fmt.Errorf("error en subtotal fiscal: %w", err)
	}

	// Pagos
	for _, payment := range payments {
		if err := fw.httpDriver.TotalTender(payment.Method, payment.Amount); err != nil {
			return "", fmt.Errorf("error en pago (%s %.2f): %w", payment.Method, payment.Amount, err)
		}
	}

	// Cerrar factura y obtener número fiscal
	fiscalNumber, err := fw.httpDriver.CloseInvoice()
	if err != nil {
		return "", fmt.Errorf("error cerrando factura fiscal: %w", err)
	}

	log.Printf("✅ Factura fiscal impresa (SIMULADOR): número %s", fiscalNumber)
	return fiscalNumber, nil
}

// printInvoiceSerial imprime usando el driver serial nativo.
func (fw *FiscalWrapper) printInvoiceSerial(items []SaleItem, payments []SalePayment, customerRIF, customerName string) (string, error) {
	if fw.driver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}

	// Abrir conexión con la impresora
	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer func() {
		if err := fw.driver.Close(); err != nil {
			log.Printf("⚠️  Error cerrando conexión fiscal: %v", err)
		}
	}()

	// Abrir documento fiscal
	if err := fw.driver.OpenInvoice(); err != nil {
		return "", fmt.Errorf("error abriendo factura fiscal: %w", err)
	}

	// Imprimir items
	for i, item := range items {
		desc := item.Description
		if desc == "" {
			desc = fmt.Sprintf("Producto %d", i+1)
		}
		if err := fw.driver.PrintItem(desc, item.Quantity, item.UnitPrice, item.TaxType); err != nil {
			return "", fmt.Errorf("error imprimiendo item %d (%s): %w", i+1, desc, err)
		}
	}

	// Subtotal
	if _, err := fw.driver.Subtotal(); err != nil {
		return "", fmt.Errorf("error en subtotal fiscal: %w", err)
	}

	// Pagos
	for _, payment := range payments {
		methodCode := paymentMethodCode(payment.Method)
		if err := fw.driver.TotalTender(methodCode, payment.Amount); err != nil {
			return "", fmt.Errorf("error en pago (%s %.2f): %w", payment.Method, payment.Amount, err)
		}
	}

	// Cerrar factura y obtener número fiscal
	fiscalNumber, err := fw.driver.CloseInvoice()
	if err != nil {
		return "", fmt.Errorf("error cerrando factura fiscal: %w", err)
	}

	log.Printf("✅ Factura fiscal impresa: número %s", fiscalNumber)
	return fiscalNumber, nil
}

// PrintXReport prints an X report (reporte de lectura sin contador).
// Returns a summary string or an error.
func (fw *FiscalWrapper) PrintXReport() (string, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useHTTP {
		if fw.httpDriver == nil {
			return "", fmt.Errorf("impresora fiscal no inicializada")
		}
		if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
			return "", fmt.Errorf("error abriendo conexión: %w", err)
		}
		defer fw.httpDriver.Close()
		return fw.httpDriver.PrintXReport()
	}

	if fw.driver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}
	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer fw.driver.Close()
	return fw.driver.PrintXReport()
}

// PrintZReport prints a Z report (cierre diario con contador).
// Returns a summary string or an error.
func (fw *FiscalWrapper) PrintZReport() (string, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useHTTP {
		if fw.httpDriver == nil {
			return "", fmt.Errorf("impresora fiscal no inicializada")
		}
		if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
			return "", fmt.Errorf("error abriendo conexión: %w", err)
		}
		defer fw.httpDriver.Close()
		return fw.httpDriver.PrintZReport()
	}

	if fw.driver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}
	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer fw.driver.Close()
	return fw.driver.PrintZReport()
}

// GetStatus returns the current printer status.
func (fw *FiscalWrapper) GetStatus() (map[string]interface{}, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useHTTP {
		if fw.httpDriver == nil {
			return nil, fmt.Errorf("impresora fiscal no inicializada")
		}
		if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
			return nil, fmt.Errorf("error abriendo conexión: %w", err)
		}
		defer fw.httpDriver.Close()
		return fw.httpDriver.GetStatus()
	}

	if fw.driver == nil {
		return nil, fmt.Errorf("impresora fiscal no inicializada")
	}
	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return nil, fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer fw.driver.Close()
	return fw.driver.GetStatus()
}

// OpenDrawer opens the cash drawer.
func (fw *FiscalWrapper) OpenDrawer() error {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if fw.useHTTP {
		if fw.httpDriver == nil {
			return fmt.Errorf("impresora fiscal no inicializada")
		}
		if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
			return fmt.Errorf("error abriendo conexión: %w", err)
		}
		defer fw.httpDriver.Close()
		return fw.httpDriver.OpenDrawer()
	}

	if fw.driver == nil {
		return fmt.Errorf("impresora fiscal no inicializada")
	}
	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer fw.driver.Close()
	return fw.driver.OpenDrawer()
}

// paymentMethodCode maps a payment method name to a fiscal printer code.
func paymentMethodCode(method string) int {
	switch strings.ToLower(method) {
	case "cash":
		return 1
	case "card":
		return 2
	case "transfer", "bank_transfer":
		return 3
	case "check":
		return 4
	}
	return 1
}

// TaxRateToType maps a tax rate percentage to the fiscal printer tax type.
// Returns 0=exempt, 1=general(16%), 2=reduced(8%), 3=additional.
func TaxRateToType(taxRate float64) int {
	switch {
	case taxRate == 0:
		return 0 // exempt
	case taxRate <= 8:
		return 2 // reduced
	case taxRate <= 16:
		return 1 // general
	default:
		return 3 // additional
	}
}
