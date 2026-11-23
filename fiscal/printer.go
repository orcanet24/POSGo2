// Package fiscal provides a high-level wrapper around the fiscal printer driver.
//
// In Venezuela, fiscal printers are required by law (SENIAT) for all sales.
// This package wraps the low-level driver with convenience methods, error
// handling and graceful degradation.
//
// POR QUÉ EL DRIVER ES EL DEL PAQUETE LOCAL (F-10, auditoría 2026-11-22):
// antes el modo serial usaba erpgow/fiscalprinteradapter.NewDriver, que
// devuelve un noop (ERPGo/fiscalprinteradapter/adapter.go:26-28): abría,
// "imprimía" y cerraba sin tocar la impresora, y devolvía número "" con error
// nil. La caja registraba «✅ Factura fiscal # impresa» con número vacío y
// cobraba como si hubiera emitido documento fiscal. El paquete
// internal/fiscalprinter (Hasar, Epson, Bixolon, TFHKA; ~4 100 LOC con sus
// propias pruebas) era el driver real y no lo importaba nadie. Ahora se usa
// el real y el camino HTTP del simulador queda intacto.
//
// REGLA DE NEGOCIO QUE NO SE NEGOCIA: un documento fiscal sin número no es un
// documento fiscal. PrintInvoice devuelve ErrDocumentoFiscalNoEmitido cuando el
// driver cierra sin informar número, para que el cobro nunca se declare
// impreso en falso.
package fiscal

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"erpgo-pos/internal/fiscalprinter"
)

// ErrDocumentoFiscalNoEmitido indica que la impresora no confirmó un número de
// documento. Existe como error centinela para que el llamador (main.go) pueda
// distinguir "el papel no salió" de "la impresora no me dijo qué número dio",
// y reportar lo segundo sin bloques de texto sueltos.
var ErrDocumentoFiscalNoEmitido = errors.New("documento fiscal no emitido: la impresora cerró sin devolver número")

// SaleItem represents a single line item for fiscal printing.
type SaleItem struct {
	Description string
	Quantity    float64
	UnitPrice   float64
	TaxType     int // 0=exempt, 1=general(16%), 2=reduced(8%), 3=additional
}

// SalePayment represents a payment method and amount for fiscal printing.
//
// Amount es el importe APLICADO a la factura, nunca el entregado: el vuelto no
// forma parte del documento fiscal y totalizarlo aquí inflaría el cobro ante
// el SENIAT (F-13).
type SalePayment struct {
	Method string // "cash", "card", "transfer", "check", "cash_usd"
	Amount float64
}

// serialPrinter es lo que el wrapper necesita de una impresora fiscal serial.
// fiscalprinter.PrinterDriver lo satisface; tenerlo como interfaz propia
// permite probar el flujo (éxito, fallo a mitad, número vacío) sin hardware.
type serialPrinter interface {
	Open(port string, baud int) error
	Close() error
	OpenInvoice() error
	PrintItem(desc string, qty, price float64, taxType int) error
	Subtotal() (string, error)
	TotalTender(method int, amount float64) error
	CloseInvoice() (string, error)
	CancelInvoice() error
	OpenNonFiscal() error
	PrintNonFiscalText(text string) error
	CloseNonFiscal() error
	GetStatus() (map[string]interface{}, error)
	PrintXReport() (string, error)
	PrintZReport() (string, error)
	OpenDrawer() error
}

// FiscalWrapper wraps a fiscal printer driver with lifecycle management.
// Soporta tanto puerto serial real (COM1, /dev/ttyUSB0, tcp:host:puerto) como
// simulador HTTP.
type FiscalWrapper struct {
	useHTTP bool

	// driver serial real (paquete local internal/fiscalprinter)
	driver serialPrinter

	// HTTP driver (simulador)
	httpDriver *HTTPDriver

	port  string
	baud  int
	brand string
	mu    sync.Mutex
}

// NewFiscalWrapper creates a new fiscal printer wrapper.
// Si port empieza con "http", usa el simulador fiscal vía HTTP.
// Si no, usa el driver serial NATIVO del terminal (internal/fiscalprinter).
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
		brand: strings.ToLower(strings.TrimSpace(brand)),
	}

	if strings.HasPrefix(strings.ToLower(port), "http") {
		fw.useHTTP = true
		fw.httpDriver = NewHTTPDriver(port, brand)
		log.Printf("🖨️  Usando simulador fiscal en %s", port)
		return fw, nil
	}

	driver, err := fiscalprinter.NewDriver(brand)
	if err != nil {
		// Falla duro y a propósito: configurar una marca desconocida y seguir
		// como si hubiera impresora es exactamente el noop que se corrigió.
		return nil, fmt.Errorf("error creando driver fiscal: %w", err)
	}
	fw.driver = driver
	log.Printf("🖨️  Usando impresora fiscal serial %s (%s %d baud, driver %s nativo)",
		port, fw.brand, baud, fw.brand)

	return fw, nil
}

// newWithDriver construye el wrapper sobre un driver ya creado. Solo la usan
// las pruebas del propio paquete: en producción el driver lo crea NewDriver.
func newWithDriver(driver serialPrinter, brand, port string, baud int) *FiscalWrapper {
	return &FiscalWrapper{
		driver: driver,
		brand:  strings.ToLower(strings.TrimSpace(brand)),
		port:   port,
		baud:   baud,
	}
}

// Brand devuelve la marca configurada (para mensajes honestos en la UI).
func (fw *FiscalWrapper) Brand() string { return fw.brand }

// IsSimulator indica si la caja está imprimiendo contra el simulador HTTP.
// La UI lo muestra: un ticket del simulador NO es un documento fiscal.
func (fw *FiscalWrapper) IsSimulator() bool { return fw.useHTTP }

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
// Devuelve el número fiscal que la impresora asignó, o un error.
//
// NUNCA devuelve ("" , nil): un número vacío es ErrDocumentoFiscalNoEmitido.
// El cobro no puede declararse impreso sin número, porque ante el SENIAT no
// existe ese documento.
func (fw *FiscalWrapper) PrintInvoice(items []SaleItem, payments []SalePayment, customerRIF, customerName string) (string, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	var (
		num string
		err error
	)
	if fw.useHTTP {
		num, err = fw.printInvoiceHTTP(items, payments, customerRIF, customerName)
	} else {
		num, err = fw.printInvoiceSerial(items, payments, customerRIF, customerName)
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(num) == "" {
		return "", ErrDocumentoFiscalNoEmitido
	}
	return num, nil
}

// printInvoiceHTTP imprime usando el simulador fiscal vía HTTP.
//
// Se conserva tal cual estaba (es la vía de pruebas del taller); lo único
// añadido es que el número vacío ya no se devuelve como éxito: la regla es la
// misma con simulador que con hardware.
func (fw *FiscalWrapper) printInvoiceHTTP(items []SaleItem, payments []SalePayment, customerRIF, customerName string) (string, error) {
	if fw.httpDriver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}

	if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error conectando al simulador: %w", err)
	}
	defer fw.httpDriver.Close()

	if err := fw.httpDriver.OpenInvoice(); err != nil {
		return "", fmt.Errorf("error abriendo factura fiscal: %w", err)
	}

	for i, item := range items {
		desc := item.Description
		if desc == "" {
			desc = fmt.Sprintf("Producto %d", i+1)
		}
		if err := fw.httpDriver.PrintItem(desc, item.Quantity, item.UnitPrice, item.TaxType); err != nil {
			return "", fmt.Errorf("error imprimiendo item %d (%s): %w", i+1, desc, err)
		}
	}

	if err := fw.httpDriver.Subtotal(); err != nil {
		return "", fmt.Errorf("error en subtotal fiscal: %w", err)
	}

	for _, payment := range payments {
		if err := fw.httpDriver.TotalTender(payment.Method, appliedAmount(payment)); err != nil {
			return "", fmt.Errorf("error en pago (%s %.2f): %w", payment.Method, payment.Amount, err)
		}
	}

	fiscalNumber, err := fw.httpDriver.CloseInvoice()
	if err != nil {
		return "", fmt.Errorf("error cerrando factura fiscal: %w", err)
	}
	return strings.TrimSpace(fiscalNumber), nil
}

// printInvoiceSerial imprime usando el driver serial nativo.
//
// Diferencias con la versión anterior, las dos por Fallos Críticos:
//   - usa el driver real del terminal, no el noop del ERP (F-10);
//   - si el documento ya se abrió y algo falla después, se INTENTA anular
//     (CancelInvoice) antes de cerrar el puerto (F-10, punto 4 de la
//     reparación): dejar la impresora en "emisión fiscal" con un documento a
//     medias bloquea todos los cobros siguientes hasta reiniciarla.
func (fw *FiscalWrapper) printInvoiceSerial(items []SaleItem, payments []SalePayment, customerRIF, customerName string) (string, error) {
	if fw.driver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}

	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer func() {
		if err := fw.driver.Close(); err != nil {
			log.Printf("⚠️  Error cerrando conexión fiscal: %v", err)
		}
	}()

	if err := fw.driver.OpenInvoice(); err != nil {
		return "", fmt.Errorf("error abriendo factura fiscal: %w", err)
	}

	documentoAbierto := true
	defer func() {
		if documentoAbierto {
			fw.anularDocumentoAbierto()
		}
	}()

	for i, item := range items {
		desc := item.Description
		if desc == "" {
			desc = fmt.Sprintf("Producto %d", i+1)
		}
		if err := fw.driver.PrintItem(desc, item.Quantity, item.UnitPrice, item.TaxType); err != nil {
			return "", fmt.Errorf("error imprimiendo item %d (%s): %w", i+1, desc, err)
		}
	}

	if _, err := fw.driver.Subtotal(); err != nil {
		return "", fmt.Errorf("error en subtotal fiscal: %w", err)
	}

	for _, payment := range payments {
		if err := fw.driver.TotalTender(paymentMethodCode(payment.Method), appliedAmount(payment)); err != nil {
			return "", fmt.Errorf("error en pago (%s %.2f): %w", payment.Method, payment.Amount, err)
		}
	}

	fiscalNumber, err := fw.driver.CloseInvoice()
	if err != nil {
		return "", fmt.Errorf("error cerrando factura fiscal: %w", err)
	}
	// A partir de aquí el documento ya se cerró (con número o sin él): no hay
	// nada que anular, y un CancelInvoice sobre un documento cerrado erroraría
	// y ensuciaría el log.
	documentoAbierto = false

	fiscalNumber = strings.TrimSpace(fiscalNumber)
	if fiscalNumber == "" {
		return "", fmt.Errorf("%w (%s; revise el ticket físico)", ErrDocumentoFiscalNoEmitido, fw.brandLabel())
	}

	log.Printf("✅ Factura fiscal impresa: número %s", fiscalNumber)
	return fiscalNumber, nil
}

// anularDocumentoAbierto intenta deshacer el documento fiscal que quedó
// abierto tras un fallo a mitad. Es best-effort: si la impresora ya no
// responde, lo que se registra es el segundo fallo, nunca se tapa el primero.
func (fw *FiscalWrapper) anularDocumentoAbierto() {
	if fw.driver == nil {
		return
	}
	if err := fw.driver.CancelInvoice(); err != nil {
		log.Printf("⚠️  No se pudo anular el documento fiscal abierto (%s): %v\n"+
			"   La impresora puede seguir con un documento pendiente: revísela antes del siguiente cobro.",
			fw.brandLabel(), err)
		return
	}
	log.Printf("↩️  Documento fiscal abierto anulado tras el fallo (%s)", fw.brandLabel())
}

// PrintCopy reimprime el último documento de una venta como COPIA no fiscal.
//
// POR QUÉ COPIA Y NO FACTURA NUEVA: reimprimir emitindo un documento fiscal
// nuevo duplica la numeración ante el SENIAT (y el ERP). La copia se imprime
// como documento NO fiscal, rotulada como tal, con el número del documento
// original que la caja ya guardó. Si la marca no expone documentos no
// fiscales, se devuelve error claro en lugar de imprimir otra factura.
func (fw *FiscalWrapper) PrintCopy(lines []string) (string, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()

	if len(lines) == 0 {
		return "", fmt.Errorf("no hay contenido que reimprimir")
	}

	if fw.useHTTP {
		if fw.httpDriver == nil {
			return "", fmt.Errorf("impresora fiscal no inicializada")
		}
		if err := fw.httpDriver.Open(fw.port, fw.baud); err != nil {
			return "", fmt.Errorf("error conectando al simulador: %w", err)
		}
		defer fw.httpDriver.Close()
		if err := fw.httpDriver.PrintCopy(lines); err != nil {
			return "", fmt.Errorf("error imprimiendo copia: %w", err)
		}
		return "", nil
	}

	if fw.driver == nil {
		return "", fmt.Errorf("impresora fiscal no inicializada")
	}
	if err := fw.driver.Open(fw.port, fw.baud); err != nil {
		return "", fmt.Errorf("error abriendo puerto %s: %w", fw.port, err)
	}
	defer func() {
		if err := fw.driver.Close(); err != nil {
			log.Printf("⚠️  Error cerrando conexión fiscal tras la copia: %v", err)
		}
	}()

	if err := fw.driver.OpenNonFiscal(); err != nil {
		return "", fmt.Errorf("la impresora no permitió abrir documento no fiscal para la copia: %w", err)
	}
	copiable := true
	defer func() {
		if !copiable {
			return
		}
		if err := fw.driver.CloseNonFiscal(); err != nil {
			log.Printf("⚠️  La copia quedó a medias y no se pudo cerrar el documento no fiscal: %v", err)
		}
	}()

	for _, line := range lines {
		if err := fw.driver.PrintNonFiscalText(line); err != nil {
			copiable = false
			return "", fmt.Errorf("error imprimiendo la copia (%q): %w", line, err)
		}
	}
	return "", nil
}

// appliedAmount es el importe que se totaliza en la impresora.
//
// Existe porque el wrapper recibe SalePayment.Amount ya aplicado (el vuelto se
// descuenta en main.go antes de llegar aquí); la función deja la regla escrita
// en un solo sitio para que un futuro cambio de contrato no vuelva a mezclar
// "entregado" con "aplicado".
func appliedAmount(p SalePayment) float64 {
	if p.Amount < 0 {
		return 0
	}
	return p.Amount
}

// paymentMethodCode mapea el nombre de pago del terminal al ÍNDICE de medio de
// pago que usan los drivers de internal/fiscalprinter.
//
// El mapa anterior devolvía 1=efectivo, 2=tarjeta… y el adapter de Hasar
// indexaba con ese número una lista [Efectivo, Tarjeta, Cheque, Crédito,
// Electrónico], así que un pago en EFECTIVO se imprimía como CHEQUE. Los
// índices son ahora 0-based y coinciden con esa única lista.
func paymentMethodCode(method string) int {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "cash", "efectivo", "ves", "bolivares":
		return 0
	case "card", "tarjeta", "debito", "credito", "tdd", "tcc", "pago_movil":
		return 1
	case "check", "cheque":
		return 2
	case "credit", "credito_vendedor":
		return 3
	case "transfer", "bank_transfer", "transferencia", "cash_usd", "divisa", "electronic":
		return 4
	}
	return 0
}

func (fw *FiscalWrapper) brandLabel() string {
	if fw.brand == "" {
		return "impresora fiscal"
	}
	return fw.brand
}

// PrintXReport prints an X report (reporte de lectura sin contador).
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
