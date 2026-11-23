package fiscalprinter

import (
	"fmt"
	"strconv"
	"strings"
)

// PrinterDriver is the unified interface for all fiscal printer brands.
//
// REGLA DE ESTA CAPA (F-10 de la auditoría 2026-11-22): el terminal no puede
// declarar una factura impresa sin el número que la impresora asignó. Por eso
// CloseInvoice devuelve el número REAL del documento, no un string vacío: un
// "" significa "esta impresora no me dijo qué número emitió" y el llamador
// (fiscal.FiscalWrapper) lo trata como error, nunca como éxito.
//
// Se añaden además las dos capacidades que el terminal necesitaba y no tenía
// por dónde obtener:
//   - CancelInvoice: cerrar/anular el documento QUEDADO cuando la impresión
//     falló a mitad, para no dejar la impresora colgada en "emisión fiscal".
//   - OpenNonFiscal / PrintNonFiscalText / CloseNonFiscal: imprimir una COPIA
//     de reimpresión sin emitir documento fiscal nuevo (la copia no sustituye
//     al original ante el SENIAT, por eso se imprime como documento no fiscal
//     rotulada "COPIA").
type PrinterDriver interface {
	Open(port string, baud int) error
	Close() error
	SendCommand(cmd string) (string, error)
	OpenInvoice() error
	PrintItem(desc string, qty, price float64, taxType int) error
	Subtotal() (string, error)
	TotalTender(method int, amount float64) error
	CloseInvoice() (string, error)
	GetStatus() (map[string]interface{}, error)
	PrintXReport() (string, error)
	PrintZReport() (string, error)
	OpenDrawer() error
	CancelInvoice() error
	OpenNonFiscal() error
	PrintNonFiscalText(text string) error
	CloseNonFiscal() error
}

// NewDriver crea un PrinterDriver para la marca dada.
//
// Marcas soportadas: tfhka, hasar, bixolon, epson. Una marca desconocida es un
// error de CONFIGURACIÓN ruidoso: si aquí se devolviera un noop (como hacía el
// adapter del ERP) la caja creería que imprime fiscalmente y no estaría
// imprimiendo nada.
func NewDriver(brand string) (PrinterDriver, error) {
	switch strings.ToLower(strings.TrimSpace(brand)) {
	case "tfhka":
		return &TFHKADriver{}, nil
	case "hasar":
		return &HasarDriver{printer: NewHasarPrinter()}, nil
	case "bixolon":
		return &BixolonDriver{}, nil
	case "epson":
		return &EpsonDriver{}, nil
	default:
		return nil, fmt.Errorf("marca de impresora fiscal no soportada: %q (use tfhka, hasar, bixolon o epson)", brand)
	}
}

// numeroDocumento extrae el número de documento de una respuesta de impresora.
//
// POR QUÉ EXISTE: las cuatro marcas cuentan el documento en sitios distintos
// (Hasar lo trae al final del cierre, Epson en el estado, TFHKA en la respuesta
// del 101) y el terminal necesita UN número o la verdad ("no lo sé"). El
// wrapper convierte el "" en error "documento fiscal no emitido", así que este
// extractor tiene que ser preciso: equivocarse aquí es firmar un número falso.
//
// Regla: el ÚLTIMO grupo de al menos DOS dígitos y aislado (rodeado de no
// dígitos). "Aislado" descarta números embutidos en identificadores como
// "TM3000F" (modelo) o "FW1.2" (firmware); "último de dos o más dígitos"
// descarta códigos de estado/error de un dígito y campos como memory_free, que
// van antes del contador. Un 0 tampoco es correlativo: una impresora usada
// nunca numera el documento 0, así que se trata como "no informó número".
//
// Si la regla no encuentra candidato se devuelve "" y el wrapper reporta
// "documento fiscal no emitido": preferimos no afirmar a firmar un número
// inventado.
func numeroDocumento(texto string) string {
	var candidatos []string
	i := 0
	for i < len(texto) {
		c := texto[i]
		if c < '0' || c > '9' {
			i++
			continue
		}
		j := i
		for j < len(texto) && texto[j] >= '0' && texto[j] <= '9' {
			j++
		}
		aislado := (i == 0 || !esLetra(texto[i-1])) && (j == len(texto) || !esLetra(texto[j]))
		if aislado && j-i >= 2 {
			candidatos = append(candidatos, texto[i:j])
		}
		i = j
	}
	for k := len(candidatos) - 1; k >= 0; k-- {
		if n, err := strconv.Atoi(candidatos[k]); err == nil && n > 0 {
			return candidatos[k]
		}
	}
	return ""
}

func esLetra(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// ---- TFHKA Adapter ----

type TFHKADriver struct {
	printer *Printer
}

func (d *TFHKADriver) Open(port string, baud int) error {
	cfg := DefaultConfig(port)
	if baud > 0 {
		cfg.BaudRate = baud
	}
	p, err := Open(cfg)
	if err != nil {
		return err
	}
	d.printer = p
	return nil
}

func (d *TFHKADriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *TFHKADriver) SendCommand(cmd string) (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(cmd)
}

func (d *TFHKADriver) OpenInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	_, err := d.printer.Send("iS*CONSUMIDOR FINAL")
	return err
}

func (d *TFHKADriver) PrintItem(desc string, qty, price float64, taxType int) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	// El Printer genérico espera un PORCENTAJE de tasa y lo traduce con
	// LineItemPrefix; aquí llega el ÍNDICE de tipo (0..3). Reutilizar
	// LineItemPrefix con el índice imprimía una tasa general (tipo 1) en el
	// grupo de reducida, porque la función compara "1 < 12". Se traduce
	// explícitamente y se formatea la línea directamente.
	_, err := d.printer.Send(FormatLineItem(tfhkaPrefixForTaxType(taxType), qty, price, desc))
	return err
}

func (d *TFHKADriver) Subtotal() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send("4")
}

func (d *TFHKADriver) TotalTender(method int, amount float64) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	// El comando 100 + importe es el que APLICA el pago; el 101 (que estaba
	// aquí antes) TOTALIZA Y CIERRA el documento, así que con dos pagos la
	// impresora cerraba la factura en el primer pago y el segundo ya no
	// existía. El método no viaja en el protocolo TFHKA base: solo importe.
	_, err := d.printer.Send(CmdTotalTender + fmt.Sprintf("%.2f", amount))
	return err
}

// CloseInvoice totaliza, cierra y devuelve el número de documento.
//
// TFHKA no devuelve el número en la respuesta de cierre: se lee del estado S1
// (LastInvoice), que es el contador que la memoria fiscal dejó grabado.
func (d *TFHKADriver) CloseInvoice() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	// El cierre de documento se hace con el comando 101 (CmdCloseTotalize):
	// esa respuesta es la que trae el correlativo cuando la impresora lo
	// devuelve en línea.
	resp, err := d.printer.Send(CmdCloseTotalize)
	if err != nil {
		return "", err
	}
	if n := numeroDocumento(resp); n != "" {
		return n, nil
	}
	if s1, serr := d.printer.GetS1PrinterData(); serr == nil && s1 != nil && s1.LastInvoice > 0 {
		return strconv.Itoa(s1.LastInvoice), nil
	}
	// Sin número no se declara emitido: el wrapper lo convierte en error.
	return "", nil
}

// CancelInvoice anula el documento abierto.
//
// El protocolo TFHKA documentado en este paquete no expone un comando de
// cancelación, así que se intenta el cierre de documento NO fiscal (81), que
// saca a la impresora del estado "emisión" sin totalizar un documento fiscal
// nuevo. Si aun así queda algo abierto, el operador lo ve en el error.
func (d *TFHKADriver) CancelInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.CloseNonFiscal()
}

func (d *TFHKADriver) OpenNonFiscal() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenNonFiscal()
}

func (d *TFHKADriver) PrintNonFiscalText(text string) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.PrintNonFiscalText(text)
}

func (d *TFHKADriver) CloseNonFiscal() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.CloseNonFiscal()
}

func (d *TFHKADriver) GetStatus() (map[string]interface{}, error) {
	if d.printer == nil {
		return nil, fmt.Errorf("impresora no abierta")
	}
	st, err := d.printer.GetPrinterStatus()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": st.StatusCode,
		"status_desc": st.StatusDesc,
		"error_code":  st.ErrorCode,
		"error_desc":  st.ErrorDesc,
		"brand":       "tfhka",
	}, nil
}

func (d *TFHKADriver) PrintXReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(CmdXReport)
}

func (d *TFHKADriver) PrintZReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(CmdZReport)
}

func (d *TFHKADriver) OpenDrawer() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	_, err := d.printer.Send("0")
	return err
}

// ---- Hasar Adapter ----

type HasarDriver struct {
	printer *HasarPrinter
}

func (d *HasarDriver) Open(port string, baud int) error {
	if baud == 0 {
		baud = 9600
	}
	return d.printer.Open(port, baud)
}

func (d *HasarDriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *HasarDriver) SendCommand(cmd string) (string, error) {
	return d.printer.SendCommand(cmd)
}

func (d *HasarDriver) OpenInvoice() error {
	return d.printer.OpenInvoice()
}

func (d *HasarDriver) PrintItem(desc string, qty, price float64, taxType int) error {
	return d.printer.PrintItem(desc, qty, price, taxType)
}

func (d *HasarDriver) Subtotal() (string, error) {
	return "", d.printer.Subtotal()
}

func (d *HasarDriver) TotalTender(method int, amount float64) error {
	return d.printer.TotalTender(hasarPaymentName(method), amount)
}

// CloseInvoice cierra el recibo fiscal y devuelve su número.
//
// Hasar trae el número en el campo Data de la respuesta de cierre y el
// HasarPrinter ya lo guarda en lastReceiptNum; si no vino, se pregunta el
// contador fiscal. Nunca se devuelve un éxito sin número.
func (d *HasarDriver) CloseInvoice() (string, error) {
	if err := d.printer.CloseInvoice(); err != nil {
		return "", err
	}
	if n := d.printer.LastReceiptNum(); n > 0 {
		return strconv.Itoa(n), nil
	}
	if n := d.printer.FiscalCounter(); n > 0 {
		return strconv.Itoa(n), nil
	}
	return "", nil
}

// CancelInvoice anula el documento abierto con el comando Cancel del IxBatch.
func (d *HasarDriver) CancelInvoice() error {
	return d.printer.Cancel()
}

func (d *HasarDriver) OpenNonFiscal() error {
	return d.printer.OpenNonFiscalDoc()
}

// PrintNonFiscalText imprime una línea en un documento no fiscal.
//
// Hasar habla el mismo IxBatch que Bixolon/Epson (así lo declara el encabezado
// de hasar.go), así que se usa el comando PrintNonFiscalText con modo 0
// (normal). Se envía crudo porque HasarPrinter no tenía este método expuesto.
func (d *HasarDriver) PrintNonFiscalText(text string) error {
	cmd := ixCommand("PrintNonFiscalText", text, "0")
	_, err := d.printer.SendCommand(cmd)
	return err
}

func (d *HasarDriver) CloseNonFiscal() error {
	return d.printer.CloseNonFiscalDoc()
}

func (d *HasarDriver) GetStatus() (map[string]interface{}, error) {
	st, err := d.printer.Status()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": st.StatusCode,
		"status_desc": st.StatusMessage,
		"error_code":  st.ErrorCode,
		"error_desc":  st.ErrorMessage,
		"brand":       "hasar",
	}, nil
}

func (d *HasarDriver) PrintXReport() (string, error) {
	return "", d.printer.PrintXReport()
}

func (d *HasarDriver) PrintZReport() (string, error) {
	return "", d.printer.PrintZReport()
}

func (d *HasarDriver) OpenDrawer() error {
	return d.printer.OpenDrawer(0)
}

// ---- Bixolon Adapter ----

type BixolonDriver struct {
	printer *BixolonPrinter
}

func (d *BixolonDriver) Open(port string, baud int) error {
	if baud == 0 {
		baud = 9600
	}
	cfg := DefaultBixolonConfig(port)
	cfg.BaudRate = baud
	p, err := NewBixolonPrinter(cfg)
	if err != nil {
		return err
	}
	d.printer = p
	return nil
}

func (d *BixolonDriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *BixolonDriver) SendCommand(cmd string) (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.sendCommand(cmd)
}

func (d *BixolonDriver) OpenInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenFiscalReceipt()
}

func (d *BixolonDriver) PrintItem(desc string, qty, price float64, taxType int) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.PrintLineItem(desc, qty, price, bixolonTaxTypeName(taxType), ItemQualifierSale)
}

func (d *BixolonDriver) Subtotal() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return "", d.printer.Subtotal()
}

func (d *BixolonDriver) TotalTender(method int, amount float64) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	methods := []string{PayMethodCash, PayMethodCard, PayMethodCheck, PayMethodCredit, PayMethodVoucher}
	m := PayMethodCash
	if method >= 0 && method < len(methods) {
		m = methods[method]
	}
	return d.printer.TotalTender(m, amount)
}

// CloseInvoice cierra el recibo y devuelve su número.
//
// Bixolon no tiene en este paquete un getter de contador de documento: se
// aprovecha que StatusRequest|general responde con la numeración fiscal en el
// mensaje. Si no se reconoce ningún número, se devuelve "" y el terminal lo
// reporta como "no emitido" — mejor eso que inventar un número.
func (d *BixolonDriver) CloseInvoice() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	if err := d.printer.CloseFiscalReceipt(); err != nil {
		return "", err
	}
	ibr, err := d.printer.StatusRequest(StatusModeGeneral)
	if err != nil {
		return "", nil
	}
	if n := numeroDocumento(ibr.Message); n != "" {
		return n, nil
	}
	if extra, eerr := d.printer.StatusExtra(); eerr == nil {
		if n := numeroDocumento(extra.Message); n != "" {
			return n, nil
		}
	}
	return "", nil
}

// CancelInvoice anula el documento abierto (Cancel del IxBatch).
func (d *BixolonDriver) CancelInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.Cancel()
}

func (d *BixolonDriver) OpenNonFiscal() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenNonFiscalDoc()
}

func (d *BixolonDriver) PrintNonFiscalText(text string) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.PrintNonFiscalText(text, "normal")
}

func (d *BixolonDriver) CloseNonFiscal() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.CloseNonFiscalDoc()
}

func (d *BixolonDriver) GetStatus() (map[string]interface{}, error) {
	if d.printer == nil {
		return nil, fmt.Errorf("impresora no abierta")
	}
	ibr, err := d.printer.StatusRequest(StatusModeGeneral)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": ibr.Code,
		"status_desc": ibr.Message,
		"brand":       "bixolon",
	}, nil
}

func (d *BixolonDriver) PrintXReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return "", d.printer.PrintXReport()
}

func (d *BixolonDriver) PrintZReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return "", d.printer.PrintZReport()
}

func (d *BixolonDriver) OpenDrawer() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenDrawer(Drawer1)
}

// ---- Epson Adapter ----

type EpsonDriver struct {
	printer *EpsonPrinter
}

func (d *EpsonDriver) Open(port string, baud int) error {
	if baud == 0 {
		baud = 115200
	}
	cfg := DefaultEpsonConfig(port)
	cfg.BaudRate = baud
	p, err := NewEpsonPrinter(cfg)
	if err != nil {
		return err
	}
	d.printer = p
	return nil
}

func (d *EpsonDriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *EpsonDriver) SendCommand(cmd string) (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(cmd)
}

func (d *EpsonDriver) OpenInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenFiscalReceipt()
}

func (d *EpsonDriver) PrintItem(desc string, qty, price float64, taxType int) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.PrintLineItem(desc, qty, price, taxType, "")
}

func (d *EpsonDriver) Subtotal() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return "", d.printer.Subtotal()
}

// TotalTender aplica un medio de pago.
//
// El adapter anterior pasaba el entero sin más ("%d"), de modo que el
// impresor recibía "0" o "1" en lugar del nombre del medio que su propio
// comando TotalTender espera (ver PayMethodCash en bixolon.go, mismo IxBatch).
// Aquí se traduce el índice a nombre.
func (d *EpsonDriver) TotalTender(method int, amount float64) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	names := []string{"cash", "card", "check", "credit", "voucher"}
	m := "cash"
	if method >= 0 && method < len(names) {
		m = names[method]
	}
	return d.printer.TotalTender(m, amount)
}

// CloseInvoice cierra el recibo fiscal y devuelve su número.
//
// Epson no trae el número en la respuesta de cierre: es el ReceiptNum que
// devuelbe StatusRequest|general, es decir, el contador que la memoria fiscal
// dejó grabado al cerrar.
func (d *EpsonDriver) CloseInvoice() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	if err := d.printer.CloseFiscalReceipt(); err != nil {
		return "", err
	}
	st, err := d.printer.GetPrinterStatus()
	if err != nil {
		return "", nil
	}
	if st.ReceiptNum > 0 {
		return strconv.Itoa(st.ReceiptNum), nil
	}
	if s1, serr := d.printer.GetS1PrinterData(); serr == nil && s1 != nil && s1.AuditCounter > 0 {
		return strconv.Itoa(s1.AuditCounter), nil
	}
	return "", nil
}

// CancelInvoice anula el documento abierto (@Cancel del IxBatch Epson).
func (d *EpsonDriver) CancelInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.Cancel()
}

func (d *EpsonDriver) OpenNonFiscal() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenNonFiscalDoc()
}

func (d *EpsonDriver) PrintNonFiscalText(text string) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.PrintNonFiscalText(text, 0)
}

func (d *EpsonDriver) CloseNonFiscal() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.CloseNonFiscalDoc()
}

func (d *EpsonDriver) GetStatus() (map[string]interface{}, error) {
	if d.printer == nil {
		return nil, fmt.Errorf("impresora no abierta")
	}
	st, err := d.printer.GetPrinterStatus()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": st.StatusCode,
		"status_desc": st.StatusDesc,
		"error_code":  st.ErrorCode,
		"error_desc":  st.ErrorDesc,
		"brand":       "epson",
	}, nil
}

func (d *EpsonDriver) PrintXReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return "", d.printer.PrintXReport()
}

func (d *EpsonDriver) PrintZReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return "", d.printer.PrintZReport()
}

func (d *EpsonDriver) OpenDrawer() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.OpenDrawer(0)
}

// ---- Mapeos compartidos por los adapters ----

// hasarPaymentName traduce el índice de medio de pago del terminal al código
// de letra que espera el TotalTender de Hasar.
//
// El adapter anterior indexaba una lista [Cash, Card, Check, Credit,
// Electronic] con el código que mandaba fiscal.paymentMethodCode (cash=1,
// card=2...), así que un pago en EFECTIVO se imprimía como CHEQUE. El índice
// del terminal es 0-based (ver PaymentCash=0 en fiscal/printer.go); aquí se
// define la única correspondencia.
func hasarPaymentName(method int) string {
	switch method {
	case 0:
		return PaymentCash
	case 1:
		return PaymentCard
	case 2:
		return PaymentCheck
	case 3:
		return PaymentCredit
	case 4:
		return PaymentElectronic
	}
	return PaymentCash
}

// bixolonTaxTypeName pasa el taxType entero del terminal al nombre que usa el
// comando PrintLineItem de Bixolon.
func bixolonTaxTypeName(taxType int) string {
	switch taxType {
	case 0:
		return TaxTypeExempt
	case 2:
		return TaxTypeReduced
	case 3:
		return TaxTypeAdditional
	}
	return TaxTypeGeneral
}

// tfhkaPrefixForTaxType traduce el ÍNDICE de tipo de impuesto del terminal al
// carácter de grupo que usa el protocolo TFHKA (Anexo de directivas).
//
// Existe porque Printer.PrintItem espera un porcentaje: llamarla con el índice
// 1 (general 16 %) caía en la rama "taxRate < 12" y se imprimía en el grupo de
// tasa REDUCIDA. Desconocido cae en general, que es el grupo donde está el 16 %
// vigente en Venezuela.
func tfhkaPrefixForTaxType(taxType int) string {
	switch taxType {
	case HasarTaxExempt:
		return TaxExempt
	case HasarTaxReduced:
		return TaxReduced
	case HasarTaxAdditional:
		return TaxAdditional
	}
	return TaxGeneral
}

// ---- Compile-time interface checks ----

var (
	_ PrinterDriver = (*TFHKADriver)(nil)
	_ PrinterDriver = (*HasarDriver)(nil)
	_ PrinterDriver = (*BixolonDriver)(nil)
	_ PrinterDriver = (*EpsonDriver)(nil)
)
