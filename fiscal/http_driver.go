package fiscal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// HTTPDriver implementa PrinterDriver contra el simulador fiscal vía HTTP.
// Envía comandos reales del protocolo al endpoint /api/command.
type HTTPDriver struct {
	baseURL string
	client  *http.Client
	brand   string
}

// NewHTTPDriver crea un nuevo driver HTTP para el simulador fiscal.
func NewHTTPDriver(baseURL, brand string) *HTTPDriver {
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	return &HTTPDriver{
		baseURL: baseURL,
		brand:   strings.ToLower(brand),
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// Open verifica que el simulador esté corriendo.
func (d *HTTPDriver) Open(port string, baud int) error {
	_, err := d.GetStatus()
	return err
}

// Close libera recursos (no-op para HTTP).
func (d *HTTPDriver) Close() error {
	return nil
}

// GetStatus retorna el estado del simulador.
func (d *HTTPDriver) GetStatus() (map[string]interface{}, error) {
	resp, err := d.client.Get(d.baseURL + "/api/state")
	if err != nil {
		return nil, fmt.Errorf("simulador no disponible: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var state map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	return state, nil
}

// OpenInvoice abre un documento fiscal en el simulador.
// Para TFHKA no hay comando de apertura (se abre automáticamente con el primer item).
// Para Hasar/Bixolon/Epson se envía @OpenFiscalReceipt.
func (d *HTTPDriver) OpenInvoice() error {
	if d.brand == "tfhka" {
		// TFHKA no requiere comando de apertura para facturas normales
		return nil
	}
	return d.sendRawCommand("@OpenFiscalReceipt")
}

// PrintItem imprime un item de venta.
func (d *HTTPDriver) PrintItem(description string, quantity, price float64, taxType int) error {
	if d.brand == "tfhka" {
		prefix := d.tfhkaTaxPrefix(taxType)
		cmd := fmt.Sprintf("%s%8.3f%10.2f%s", prefix, quantity, price, description)
		return d.sendRawCommand(cmd)
	}
	tax := d.ixbatchTaxType(taxType)
	cmd := fmt.Sprintf("@PrintLine|%s|%.3f|%.2f|%s", description, quantity, price, tax)
	return d.sendRawCommand(cmd)
}

// Subtotal imprime el subtotal.
func (d *HTTPDriver) Subtotal() error {
	if d.brand == "tfhka" {
		return d.sendRawCommand("3")
	}
	return d.sendRawCommand("@Subtotal")
}

// TotalTender registra un pago.
func (d *HTTPDriver) TotalTender(method string, amount float64) error {
	if d.brand == "tfhka" {
		return d.sendRawCommand(fmt.Sprintf("100%.2f", amount))
	}
	return d.sendRawCommand(fmt.Sprintf("@AddPayment|%.2f|%s", amount, method))
}

// CloseInvoice cierra el documento fiscal y retorna el número fiscal.
//
// EL NÚMERO VIENE EN LA RESPUESTA DEL CIERRE, no en /api/state. El simulador
// contesta al cierre con el documento que acaba de emitir —«0|Factura 7|Total:
// 24.00|Impreso:11» en TFHKA, «@Response|OK|0|Factura 7 cerrada|...» en
// IxBatch— igual que el protocolo del terminal. Aquí se leía sólo
// `fiscal_number` de /api/state, clave que el simulador no publica: la factura
// salía impresa y numerada y la caja concluía «la impresora cerró sin devolver
// número», dejando el cobro como no emitido.
//
// El estado se conserva como respaldo para bridges que sí publiquen la clave;
// el aviso de «sin número» queda para cuando de verdad no se emitió nada (un
// cierre sin documento abierto contesta «0|Cerrado»).
func (d *HTTPDriver) CloseInvoice() (string, error) {
	cmd := "@Close"
	if d.brand == "tfhka" {
		cmd = "101"
	}
	respuesta, err := d.sendCommand(cmd)
	if err != nil {
		return "", err
	}
	if num := numeroFiscalDeRespuesta(respuesta); num != "" {
		return num, nil
	}

	// Respaldo: el estado del simulador, cuando la versión lo publique.
	state, err := d.GetStatus()
	if err != nil {
		return "", nil
	}
	if num, ok := state["fiscal_number"].(string); ok {
		return strings.TrimSpace(num), nil
	}
	return "", nil
}

// numeroFiscalDeRespuesta extrae el número que la impresora asignó al documento
// que acaba de cerrar. Se aceptan los rótulos de los dos protocolos que usa el
// simulador (TFHKA e IxBatch) y se exige que lo que sigue sea un número: un
// «Cerrado» pelado significa que no se emitió nada y no produce número.
func numeroFiscalDeRespuesta(respuesta string) string {
	etiquetas := []string{"Factura", "Nota de Credito", "Nota de Crédito", "Nota de Debito", "Nota de Débito"}
	for _, segmento := range strings.Split(respuesta, "|") {
		segmento = strings.TrimSpace(segmento)
		for _, etiqueta := range etiquetas {
			if !strings.HasPrefix(segmento, etiqueta) {
				continue
			}
			resto := strings.TrimSpace(strings.TrimPrefix(segmento, etiqueta))
			if i := strings.IndexAny(resto, " \t"); i >= 0 {
				resto = resto[:i]
			}
			if esSoloDigitos(resto) {
				return resto
			}
		}
	}
	return ""
}

func esSoloDigitos(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// PrintCopy imprime una COPIA de reimpresión como documento NO fiscal.
//
// POR QUÉ: reimprimir no puede emitir un documento fiscal nuevo (duplicaría
// la numeración ante el SENIAT); se imprime una copia rotulada, con el mismo
// espíritu que la vía serial.
func (d *HTTPDriver) PrintCopy(lines []string) error {
	if len(lines) == 0 {
		return fmt.Errorf("sin líneas que imprimir")
	}
	if d.brand == "tfhka" {
		if err := d.sendRawCommand("80$"); err != nil {
			return err
		}
		for _, line := range lines {
			if err := d.sendRawCommand("80!" + line); err != nil {
				return err
			}
		}
		return d.sendRawCommand("81")
	}
	if err := d.sendRawCommand("@OpenNonFiscalDoc"); err != nil {
		return err
	}
	for _, line := range lines {
		if err := d.sendRawCommand(fmt.Sprintf("@PrintNonFiscalText|%s|normal", line)); err != nil {
			return err
		}
	}
	return d.sendRawCommand("@CloseNonFiscalDoc")
}

// PrintXReport imprime un reporte X.
func (d *HTTPDriver) PrintXReport() (string, error) {
	if d.brand == "tfhka" {
		return "X-REPORT", d.sendRawCommand("U0X")
	}
	return "X-REPORT", d.sendRawCommand("@DailyCloseX")
}

// PrintZReport imprime un reporte Z.
func (d *HTTPDriver) PrintZReport() (string, error) {
	if d.brand == "tfhka" {
		return "Z-REPORT", d.sendRawCommand("U0Z")
	}
	return "Z-REPORT", d.sendRawCommand("@DailyCloseZ")
}

// OpenDrawer abre el cajón de dinero.
func (d *HTTPDriver) OpenDrawer() error {
	if d.brand == "tfhka" {
		return d.sendRawCommand("r")
	}
	return d.sendRawCommand("@OpenDrawer")
}

// sendRawCommand envía un comando crudo al simulador y descarta la respuesta
// (los comandos que no devuelven información útil).
func (d *HTTPDriver) sendRawCommand(cmd string) error {
	_, err := d.sendCommand(cmd)
	return err
}

// sendCommand envía un comando y devuelve el texto que contestó el simulador.
// Es la respuesta del protocolo la que trae el número fiscal al cerrar; tirarla
// era la razón de que la caja no supiera qué documento se emitió.
func (d *HTTPDriver) sendCommand(cmd string) (string, error) {
	body, _ := json.Marshal(map[string]string{"command": cmd})
	resp, err := d.client.Post(d.baseURL+"/api/command", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("send command: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d for command %s", resp.StatusCode, cmd)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	respStr, _ := result["response"].(string)
	if strings.HasPrefix(respStr, "ERROR") {
		return respStr, fmt.Errorf("simulador error: %s", respStr)
	}

	log.Printf("[SIMULADOR] %s -> %v", cmd, result)
	return respStr, nil
}

// tfhkaTaxPrefix mapea el tipo de impuesto al prefijo TFHKA.
func (d *HTTPDriver) tfhkaTaxPrefix(taxType int) string {
	switch taxType {
	case 0:
		return " " // exempt
	case 1:
		return "!" // general 16%
	case 2:
		return "\"" // reduced 8%
	case 3:
		return "#" // additional
	}
	return "!"
}

// ixbatchTaxType mapea el tipo de impuesto al formato IxBatch.
func (d *HTTPDriver) ixbatchTaxType(taxType int) string {
	switch taxType {
	case 0:
		return "exempt"
	case 1:
		return "general"
	case 2:
		return "reduced"
	case 3:
		return "additional"
	}
	return "general"
}
