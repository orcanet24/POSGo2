package fiscalprinter

import (
	"testing"
)

// TestNumeroDocumento: la capa de arriba (fiscal.FiscalWrapper) convierte un
// número vacío en "documento fiscal no emitido", así que el extractor tiene
// que reconocer el correlativo en los layouts reales de respuesta y NO
// confundirse con un código de estado.

func TestNumeroDocumento(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// Hasar IxBatch: @Response|OK|0|CloseFiscalReceipt|4471
		{"@Response|OK|0|CloseFiscalReceipt|4471", "4471"},
		// Epson: el contador viene en el mensaje del estado
		{"@Response|OK|4|0|FW1.2|TM3000F|8000|152", "152"},
		// TFHKA: respuesta en blanco con el contador
		{"0 5 4471", "4471"},
		// Bixolon: mensaje con separadores
		{"152,3", "152"},
		// Sin número: códigos de un dígito NO son correlativos.
		{"0 5", ""},
		{"@Response|OK|0|ok", ""},
		{"", ""},
		{"sin digitos", ""},
		// El 0 como contador no es un documento emitido.
		{"000", ""},
	}
	for _, c := range cases {
		if got := numeroDocumento(c.in); got != c.want {
			t.Errorf("numeroDocumento(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestHasarPaymentName protege el off-by-one que imprimía un pago en EFECTIVO
// como CHEQUE: fiscal.paymentMethodCode ahora es 0-based y aquí se fija la
// correspondencia con las letras del TotalTender de Hasar.
func TestHasarPaymentName(t *testing.T) {
	want := map[int]string{
		0:  PaymentCash,
		1:  PaymentCard,
		2:  PaymentCheck,
		3:  PaymentCredit,
		4:  PaymentElectronic,
		7:  PaymentCash, // desconocido cae al piso seguro: efectivo
		-1: PaymentCash,
	}
	for in, exp := range want {
		if got := hasarPaymentName(in); got != exp {
			t.Errorf("hasarPaymentName(%d) = %q, want %q", in, got, exp)
		}
	}
}

// TestBixolonTaxTypeName fija el mapeo entero->nombre del IxBatch.
func TestBixolonTaxTypeName(t *testing.T) {
	cases := map[int]string{
		0:  TaxTypeExempt,
		1:  TaxTypeGeneral,
		2:  TaxTypeReduced,
		3:  TaxTypeAdditional,
		99: TaxTypeGeneral,
		-1: TaxTypeGeneral,
	}
	for in, exp := range cases {
		if got := bixolonTaxTypeName(in); got != exp {
			t.Errorf("bixolonTaxTypeName(%d) = %q, want %q", in, got, exp)
		}
	}
}

// TestNewDriverRegresaImplementacionesReales: cada marca tiene que devolver
// un driver DISTINTO y real, nunca un sustituto silencioso.
func TestNewDriverRegresaImplementacionesReales(t *testing.T) {
	wantType := map[string]string{
		"tfhka":   "*fiscalprinter.TFHKADriver",
		"hasar":   "*fiscalprinter.HasarDriver",
		"bixolon": "*fiscalprinter.BixolonDriver",
		"epson":   "*fiscalprinter.EpsonDriver",
		"EPSON":   "*fiscalprinter.EpsonDriver",
		" hasar ": "*fiscalprinter.HasarDriver",
	}
	for brand, exp := range wantType {
		d, err := NewDriver(brand)
		if err != nil {
			t.Errorf("NewDriver(%q): %v", brand, err)
			continue
		}
		if got := typeName(d); got != exp {
			t.Errorf("NewDriver(%q) = %s, want %s", brand, got, exp)
		}
	}
	if _, err := NewDriver(""); err == nil {
		t.Error("NewDriver(\"\") no debió inventar una marca")
	}
}

func typeName(d PrinterDriver) string {
	switch d.(type) {
	case *TFHKADriver:
		return "*fiscalprinter.TFHKADriver"
	case *HasarDriver:
		return "*fiscalprinter.HasarDriver"
	case *BixolonDriver:
		return "*fiscalprinter.BixolonDriver"
	case *EpsonDriver:
		return "*fiscalprinter.EpsonDriver"
	}
	return "*desconocido"
}

// TestDriversSinAbrirPuertoNoSimulanExito: antes del Open, cada capacidad debe
// reportar error en vez de devolver el éxito falso que tuvo el noop.
func TestDriversSinAbrirPuertoNoSimulanExito(t *testing.T) {
	brands := []string{"tfhka", "bixolon", "epson"}
	for _, b := range brands {
		d, err := NewDriver(b)
		if err != nil {
			t.Fatalf("NewDriver(%q): %v", b, err)
		}
		if err := d.OpenInvoice(); err == nil {
			t.Errorf("%s: OpenInvoice sin puerto abrió un documento fiscal fantasma", b)
		}
		if _, err := d.CloseInvoice(); err == nil {
			t.Errorf("%s: CloseInvoice sin puerto devolvió éxito", b)
		}
		if err := d.CancelInvoice(); err == nil {
			t.Errorf("%s: CancelInvoice sin puerto devolvió éxito", b)
		}
		if err := d.OpenNonFiscal(); err == nil {
			t.Errorf("%s: OpenNonFiscal sin puerto devolvió éxito", b)
		}
		if _, err := d.PrintXReport(); err == nil {
			t.Errorf("%s: PrintXReport sin puerto devolvió éxito", b)
		}
		if _, err := d.GetStatus(); err == nil {
			t.Errorf("%s: GetStatus sin puerto devolvió éxito", b)
		}
		// Close sobre un driver recién creado es idempotente por diseño:
		// no debe errorar ni colgar.
		if err := d.Close(); err != nil {
			t.Errorf("%s: Close sin abrir erroró: %v", b, err)
		}
	}

	// Hasar crea su HasarPrinter en NewDriver; sin Open tampoco debe fingir.
	d, err := NewDriver("hasar")
	if err != nil {
		t.Fatalf("NewDriver(hasar): %v", err)
	}
	if err := d.OpenInvoice(); err == nil {
		t.Error("hasar: OpenInvoice sin puerto devolvió éxito")
	}
	if err := d.Close(); err != nil {
		t.Errorf("hasar: Close sin abrir erroró: %v", err)
	}
}

// TestLineItemPrefixConTiposEnteros documenta por qué el adapter TFHKA no usa
// LineItemPrefix: la función espera un PORCENTAJE de tasa, no el índice de
// tipo de impuesto 0..3. Pasarle el índice imprimiría una tasa general (16 %)
// en el grupo de reducida.
func TestLineItemPrefixConTiposEnteros(t *testing.T) {
	if got := LineItemPrefix(float64(1)); got == TaxGeneral {
		t.Error("LineItemPrefix(1) devolvió general: se está usando con índices, no con porcentajes")
	}
	if got := LineItemPrefix(16); got != TaxGeneral && got != TaxAdditional {
		t.Errorf("LineItemPrefix(16) = %q, want un grupo de tasa real", got)
	}
	// El adapter TFHKA traduce el índice a prefijo explícitamente.
	prefixes := []string{TaxExempt, TaxGeneral, TaxReduced, TaxAdditional}
	for i, exp := range prefixes {
		if got := tfhkaPrefixForTaxType(i); got != exp {
			t.Errorf("tfhkaPrefixForTaxType(%d) = %q, want %q", i, got, exp)
		}
	}
	if got := tfhkaPrefixForTaxType(9); got != TaxGeneral {
		t.Errorf("tfhkaPrefixForTaxType(9) = %q, want el piso seguro general", got)
	}
}
