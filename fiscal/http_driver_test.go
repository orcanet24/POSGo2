package fiscal

// http_driver_test.go — El número fiscal se lee de la respuesta del cierre.
//
// El defecto real (visto en la prueba de punta a punta contra ERPGo): el
// simulador cierra la factura contestando «0|Factura 7|Total: 24.00|
// Impreso:11», pero el driver tiraba esa respuesta y buscaba `fiscal_number` en
// /api/state, clave que el simulador no publica. Resultado: la factura salía
// impresa y numerada y la caja registraba «la impresora cerró sin devolver
// número».
//
// Estas pruebas fijan las dos caras: con documento emitido NO hay aviso de no
// emitido (y el número es el del papel), y sin documento el aviso sale.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// simuladorDePrueba imita al simulador fiscal: contesta al cierre con el
// documento emitido y publica un estado SIN `fiscal_number`, igual que el real.
func simuladorDePrueba(t *testing.T, respuestaCierre string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/command", func(w http.ResponseWriter, r *http.Request) {
		var cuerpo map[string]string
		_ = json.NewDecoder(r.Body).Decode(&cuerpo)
		respuesta := "0|OK"
		if cuerpo["command"] == "101" || cuerpo["command"] == "@Close" {
			respuesta = respuestaCierre
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"command": cuerpo["command"], "response": respuesta, "seq": 1,
		})
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"brand": "tfhka", "model": "TFHKA-190",
			"status": map[string]any{"code": 0, "hex": "0x00", "name": "Lista"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func facturaDePrueba() ([]SaleItem, []SalePayment) {
	return []SaleItem{
			{Description: "Sazón completo 500 g", Quantity: 1, UnitPrice: 20, TaxType: 1},
		}, []SalePayment{
			{Method: "cash", Amount: 23.2},
		}
}

func TestCloseInvoiceTomaElNumeroDeLaRespuestaDelCierre(t *testing.T) {
	srv := simuladorDePrueba(t, "0|Factura 7|Total: 24.00|Impreso:11")
	driver := NewHTTPDriver(srv.URL, "tfhka")

	numero, err := driver.CloseInvoice()
	if err != nil {
		t.Fatalf("CloseInvoice: %v", err)
	}
	if numero != "7" {
		t.Errorf("número fiscal = %q, se esperaba \"7\" (el que contestó el cierre)", numero)
	}
}

func TestCloseInvoiceEntiendeLaRespuestaIxBatch(t *testing.T) {
	srv := simuladorDePrueba(t, "@Response|OK|0|Factura 12 cerrada|Total: 24.00|Impreso:3")
	driver := NewHTTPDriver(srv.URL, "hasar")

	numero, err := driver.CloseInvoice()
	if err != nil {
		t.Fatalf("CloseInvoice: %v", err)
	}
	if numero != "12" {
		t.Errorf("número fiscal = %q, se esperaba \"12\"", numero)
	}
}

func TestCloseInvoiceSinDocumentoNoInventaNumero(t *testing.T) {
	srv := simuladorDePrueba(t, "0|Cerrado")
	driver := NewHTTPDriver(srv.URL, "tfhka")

	numero, err := driver.CloseInvoice()
	if err != nil {
		t.Fatalf("CloseInvoice: %v", err)
	}
	if numero != "" {
		t.Errorf("número fiscal = %q, se esperaba vacío: no se emitió documento", numero)
	}
}

// La cara que importa para el cajero: con el documento emitido, el cobro no
// puede quedar marcado como «no emitido».
func TestPrintInvoiceHTTPNoReportaNoEmitidoCuandoElSimuladorNumera(t *testing.T) {
	srv := simuladorDePrueba(t, "0|Factura 7|Total: 23.20|Impreso:11")
	fw, err := NewFiscalWrapper("tfhka", srv.URL, 9600)
	if err != nil {
		t.Fatalf("NewFiscalWrapper: %v", err)
	}
	items, payments := facturaDePrueba()

	numero, err := fw.PrintInvoice(items, payments, "V12345678A", "Doña Prueba")
	if err != nil {
		t.Fatalf("PrintInvoice: %v (la factura sí se emitió: el simulador contestó con su número)", err)
	}
	if numero != "7" {
		t.Errorf("número fiscal = %q, se esperaba \"7\"", numero)
	}
}

// Y la cara contraria: si el cierre no trae documento, el aviso sale de verdad.
func TestPrintInvoiceHTTPSinNumeroSiNoSeEmitio(t *testing.T) {
	srv := simuladorDePrueba(t, "0|Cerrado")
	fw, err := NewFiscalWrapper("tfhka", srv.URL, 9600)
	if err != nil {
		t.Fatalf("NewFiscalWrapper: %v", err)
	}
	items, payments := facturaDePrueba()

	_, err = fw.PrintInvoice(items, payments, "V12345678A", "Doña Prueba")
	if !errors.Is(err, ErrDocumentoFiscalNoEmitido) {
		t.Fatalf("error = %v, se esperaba ErrDocumentoFiscalNoEmitido", err)
	}
}
