package fiscal

import (
	"errors"
	"strings"
	"testing"

	"erpgo-pos/internal/fiscalprinter"
)

// fakePrinter es una impresora serial de mentira que registra lo que se le
// mandó. Existe porque el defecto que se corrigió (F-10) era precisamente que
// el driver devolvía número vacío con error nil y la caja declaraba la
// factura como impresa: eso no se puede probar con hardware, pero sí con un
// doble que se comporte igual.
type fakePrinter struct {
	opened      bool
	invoiceOpen bool
	closed      bool
	cancelled   int
	nonFiscal   []string
	nonFiscalOn bool
	nonFiscalOk bool

	// numberToReturn es lo que CloseInvoice reporta ("" = la impresora no
	// informó número, el caso crítico).
	numberToReturn string
	// failAt indica en qué comando se cae: "", "open", "invoice", "item",
	// "subtotal", "tender".
	failAt string
	calls  []string
}

func (f *fakePrinter) record(name string) { f.calls = append(f.calls, name) }

func (f *fakePrinter) Open(port string, baud int) error {
	f.record("open")
	if f.failAt == "open" {
		return errors.New("puerto ocupado")
	}
	f.opened = true
	return nil
}

func (f *fakePrinter) Close() error {
	f.record("close")
	f.opened = false
	return nil
}

func (f *fakePrinter) OpenInvoice() error {
	f.record("openInvoice")
	if f.failAt == "invoice" {
		return errors.New("impresora sin papel")
	}
	f.invoiceOpen = true
	return nil
}

func (f *fakePrinter) PrintItem(desc string, qty, price float64, taxType int) error {
	f.record("item:" + desc)
	if f.failAt == "item" {
		return errors.New("error imprimiendo item")
	}
	return nil
}

func (f *fakePrinter) Subtotal() (string, error) {
	f.record("subtotal")
	if f.failAt == "subtotal" {
		return "", errors.New("subtotal rechazado")
	}
	return "", nil
}

func (f *fakePrinter) TotalTender(method int, amount float64) error {
	f.record("tender")
	if f.failAt == "tender" {
		return errors.New("pago rechazado")
	}
	return nil
}

func (f *fakePrinter) CloseInvoice() (string, error) {
	f.record("closeInvoice")
	if f.failAt == "close" {
		return "", errors.New("cierre rechazado")
	}
	f.closed = true
	f.invoiceOpen = false
	return f.numberToReturn, nil
}

// CancelInvoice simula el comando de anulación. Si la prueba quiere forzar que
// también falle, se deja cancelled en -1 antes de llamar.
func (f *fakePrinter) CancelInvoice() error {
	f.record("cancelInvoice")
	f.cancelled++
	if f.cancelled < 0 {
		return errors.New("la impresora no responde a la anulación")
	}
	f.invoiceOpen = false
	return nil
}

func (f *fakePrinter) OpenNonFiscal() error {
	f.record("openNonFiscal")
	if !f.nonFiscalOk {
		return errors.New("documento no fiscal no soportado")
	}
	f.nonFiscalOn = true
	return nil
}

func (f *fakePrinter) PrintNonFiscalText(text string) error {
	f.record("nonFiscalText")
	if !f.nonFiscalOn {
		return errors.New("no hay documento no fiscal abierto")
	}
	f.nonFiscal = append(f.nonFiscal, text)
	return nil
}

func (f *fakePrinter) CloseNonFiscal() error {
	f.record("closeNonFiscal")
	f.nonFiscalOn = false
	return nil
}

func (f *fakePrinter) GetStatus() (map[string]interface{}, error) {
	return map[string]interface{}{"brand": "fake"}, nil
}

func (f *fakePrinter) PrintXReport() (string, error) { return "X", nil }
func (f *fakePrinter) PrintZReport() (string, error) { return "Z", nil }
func (f *fakePrinter) OpenDrawer() error             { f.record("drawer"); return nil }

// compile-time: el doble satisface exactamente lo que usa el wrapper.
var _ serialPrinter = (*fakePrinter)(nil)

// TestPrintInvoiceNumeroVacioEsError es el corazón de F-10: antes, el driver
// noop devolvía ("", nil) y main.go registraba «✅ Factura fiscal # impresa».
// Ahora un número vacío es un error y el número no se declara.
func TestPrintInvoiceNumeroVacioEsError(t *testing.T) {
	fp := &fakePrinter{numberToReturn: ""}
	fw := newWithDriver(fp, "hasar", "COM1", 9600)

	num, err := fw.PrintInvoice(
		[]SaleItem{{Description: "Harina", Quantity: 1, UnitPrice: 10}},
		[]SalePayment{{Method: "cash", Amount: 10}},
		"", "",
	)
	if !errors.Is(err, ErrDocumentoFiscalNoEmitido) {
		t.Fatalf("err = %v, want ErrDocumentoFiscalNoEmitido", err)
	}
	if num != "" {
		t.Errorf("devolvió número %q en un caso sin número", num)
	}
	if strings.Contains(err.Error(), "impresa") {
		t.Error("el mensaje sigue prometiendo una impresión")
	}
}

// TestPrintInvoiceConNumeroOk confirma el camino feliz: con número se emite y
// se informa cuál.
func TestPrintInvoiceConNumeroOk(t *testing.T) {
	fp := &fakePrinter{numberToReturn: "4471"}
	fw := newWithDriver(fp, "hasar", "COM1", 9600)

	num, err := fw.PrintInvoice(
		[]SaleItem{{Description: "Harina", Quantity: 2, UnitPrice: 5}},
		[]SalePayment{{Method: "cash", Amount: 10}},
		"V-1", "Maria",
	)
	if err != nil {
		t.Fatalf("PrintInvoice: %v", err)
	}
	if num != "4471" {
		t.Errorf("número = %q, want 4471", num)
	}
	// Orden del flujo fiscal: abrir documento, items, subtotal, pagos, cierre.
	want := []string{"open", "openInvoice", "item:Harina", "subtotal", "tender", "closeInvoice", "close"}
	if strings.Join(fp.calls, ",") != strings.Join(want, ",") {
		t.Errorf("flujo = %v, want %v", fp.calls, want)
	}
}

// TestFalloAMitadAnulaDocumento protege el punto 4 de F-10: si algo falla
// después de OpenInvoice se intenta anular, en vez de dejar la impresora
// colgada en emisión fiscal (eso bloquea todos los cobros siguientes).
func TestFalloAMitadAnulaDocumento(t *testing.T) {
	for _, stage := range []string{"item", "subtotal", "tender", "close"} {
		t.Run(stage, func(t *testing.T) {
			fp := &fakePrinter{failAt: stage, numberToReturn: "9"}
			fw := newWithDriver(fp, "bixolon", "COM2", 9600)

			_, err := fw.PrintInvoice(
				[]SaleItem{{Description: "Arroz", Quantity: 1, UnitPrice: 7}},
				[]SalePayment{{Method: "card", Amount: 7}},
				"", "",
			)
			if err == nil {
				t.Fatalf("fallo en %s esperaba error", stage)
			}
			if fp.cancelled != 1 {
				t.Errorf("no se intentó anular el documento abierto (cancelaciones=%d)", fp.cancelled)
			}
			if !contains(fp.calls, "close") {
				t.Error("no se cerró la conexión tras el fallo")
			}
		})
	}
}

// TestFalloAntesDeAbrirDocumentoNoAnula: si ni siquiera se abrió el documento,
// no hay nada que anular y no se debe molestar a la impresora.
func TestFalloAntesDeAbrirDocumentoNoAnula(t *testing.T) {
	fp := &fakePrinter{failAt: "invoice"}
	fw := newWithDriver(fp, "epson", "COM1", 9600)

	if _, err := fw.PrintInvoice([]SaleItem{{Description: "x", Quantity: 1, UnitPrice: 1}}, nil, "", ""); err == nil {
		t.Fatal("esperaba error al no poder abrir el documento")
	}
	if fp.cancelled != 0 {
		t.Errorf("se anuló un documento que nunca se abrió (cancelaciones=%d)", fp.cancelled)
	}
}

// TestPrintCopiaUsaDocumentoNoFiscal protege F-10 punto 3: la reimpresión NO
// puede emitir un documento fiscal nuevo (duplicaría la numeración ante el
// SENIAT), así que se imprime como copia no fiscal con el número del original.
func TestPrintCopiaUsaDocumentoNoFiscal(t *testing.T) {
	fp := &fakePrinter{nonFiscalOk: true}
	fw := newWithDriver(fp, "tfhka", "COM1", 9600)

	if _, err := fw.PrintCopy([]string{"*** COPIA ***", "FACTURA #4471"}); err != nil {
		t.Fatalf("PrintCopy: %v", err)
	}
	for _, c := range []string{"openNonFiscal", "nonFiscalText", "closeNonFiscal"} {
		if !contains(fp.calls, c) {
			t.Errorf("falta %v en %v", c, fp.calls)
		}
	}
	if contains(fp.calls, "openInvoice") || contains(fp.calls, "closeInvoice") {
		t.Error("la copia abrió un documento FISCAL: duplicaría la numeración")
	}
	if len(fp.nonFiscal) != 2 || fp.nonFiscal[0] != "*** COPIA ***" {
		t.Errorf("líneas copiadas = %v", fp.nonFiscal)
	}
}

// TestPrintCopiaSinSoporteAvisa: si la marca no permite documentos no fiscales,
// la copia falla con mensaje claro en lugar de reimprimir como factura nueva.
func TestPrintCopiaSinSoporteAvisa(t *testing.T) {
	fp := &fakePrinter{nonFiscalOk: false}
	fw := newWithDriver(fp, "epson", "COM1", 9600)

	if _, err := fw.PrintCopy([]string{"COPIA"}); err == nil {
		t.Fatal("esperaba error cuando la impresora no soporta la copia")
	} else if contains(fp.calls, "openInvoice") {
		t.Error("al fallar la copia terminó abriendo un documento fiscal")
	}
}

// TestPaymentMethodCodeEsCeroBased protege un defecto real del adapter: con
// cash=1 el driver de Hasar indexaba [Efectivo, Tarjeta, Cheque...] y un pago
// en EFECTIVO se imprimía como CHEQUE.
func TestPaymentMethodCodeEsCeroBased(t *testing.T) {
	cases := map[string]int{
		"cash": 0, "efectivo": 0, "VES": 0,
		"card": 1, "tarjeta": 1, "TDD": 1,
		"check": 2, "cheque": 2,
		"credit":   3,
		"transfer": 4, "transferencia": 4, "cash_usd": 4,
		"":      0,
		" rara": 0,
	}
	for in, want := range cases {
		if got := paymentMethodCode(in); got != want {
			t.Errorf("paymentMethodCode(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestNewFiscalWrapperRechazaMarcaDesconocida: configurar una marca inexistente
// no puede quedar en un driver silencioso.
func TestNewFiscalWrapperRechazaMarcaDesconocida(t *testing.T) {
	fw, err := NewFiscalWrapper("desconocida", "COM9", 9600)
	if err == nil {
		t.Fatalf("esperaba error de marca, obtuvo wrapper %+v", fw)
	}
	if fw != nil {
		t.Error("devolvió wrapper además del error")
	}
}

// TestNewFiscalWrapperSimuladorIntacto: el camino HTTP del simulador no se
// toca; un puerto que empieza por http sigue usando el simulador.
func TestNewFiscalWrapperSimuladorIntacto(t *testing.T) {
	fw, err := NewFiscalWrapper("hasar", "http://localhost:8080", 9600)
	if err != nil {
		t.Fatalf("NewFiscalWrapper: %v", err)
	}
	if !fw.IsSimulator() {
		t.Error("el simulador HTTP dejó de ser detectado por el puerto")
	}
	if fw.driver != nil {
		t.Error("en modo simulador no debe crearse el driver serial")
	}
}

// TestBrandLabelEsHonesta: el mensaje de "no emitido" debe decir qué impresora
// es, para que el técnico no persiga a la caja equivocada.
func TestBrandLabelEsHonesta(t *testing.T) {
	fw := newWithDriver(&fakePrinter{numberToReturn: " "}, "  HaSaR  ", "COM1", 9600)
	if fw.Brand() != "hasar" {
		t.Errorf("brand = %q, want hasar", fw.Brand())
	}
	_, err := fw.PrintInvoice([]SaleItem{{Description: "a", Quantity: 1, UnitPrice: 1}}, nil, "", "")
	if !errors.Is(err, ErrDocumentoFiscalNoEmitido) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "hasar") {
		t.Errorf("el error no nombra la marca: %v", err)
	}
}

// TestNewDriverSoportalasCuatroMarcas: la fábrica del paquete local tiene que
// exponer exactamente las cuatro marcas que el terminal puede configurar.
func TestNewDriverSoportalasCuatroMarcas(t *testing.T) {
	for _, brand := range []string{"tfhka", "hasar", "bixolon", "epson"} {
		d, err := fiscalprinter.NewDriver(brand)
		if err != nil {
			t.Errorf("NewDriver(%q): %v", brand, err)
			continue
		}
		if d == nil {
			t.Errorf("NewDriver(%q) devolvió nil", brand)
		}
	}
	if _, err := fiscalprinter.NewDriver("epsonx"); err == nil {
		t.Error("NewDriver aceptó una marca inexistente sin error")
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
