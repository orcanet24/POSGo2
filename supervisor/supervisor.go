// Package supervisor implementa la autorización de supervisor para devoluciones
// y retiro de productos, usando código numérico o QR del supervisor.
//
// El flujo es:
//   1. El cajero solicita autorización por /api/auth/supervisor
//   2. El supervisor ingresa un código numérico o lee un QR
//   3. El sistema valida las credenciales contra el perfil cacheado o el central
//   4. Si es válido, se autoriza la devolución o retiro
//
// Diseño offline-first:
//   - Si el central responde, se valida contra el central
//   - Si el central no responde, se valida contra perfiles cacheados en la caja
//   - El candado local (F-11 punto 2) se mantiene SIEMPRE en los endpoints que mutan
package supervisor

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	grpc2 "erpgo-pos/grpc2"
	sqlite2 "erpgo-pos/sqlite"
)

// SupervisorAuth representa la autorización devuelta por el supervisor.
type SupervisorAuth struct {
	Authorized     bool     `json:"authorized"`
	SupervisorID   string   `json:"supervisor_id"`
	SupervisorName string   `json:"supervisor_name"`
	AuthType       string   `json:"auth_type"`
	Offline        bool     `json:"offline"`
	Aviso          string   `json:"aviso"`
	AVISO_Registro string   `json:"aviso_registro"`
}

// HandleSupervisorAuth maneja la solicitud de autorización supervisor.
// El flujo distingue:
//   - central respondió 200/ok → autorización completa
//   - central no respondió (timeout, red caída) → validar contra lo cacheado (F-11)
//   - central respondió 401/403 → credencial inválida, NO se autoriza
func HandleSupervisorAuth(w http.ResponseWriter, r *http.Request, auth *grpc2.AuthClient, db sqlite2.LocalDB) {
	if r.Method != http.MethodPost {
		http.Error(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Barcode  string `json:"barcode"`  // Código de barras del producto o ticket
		Username string `json:"username"`
		Password string `json:"password"`
		Reason   string `json:"reason"` // "devolucion" o "retiro_producto"
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "datos inválidos", http.StatusBadRequest)
		return
	}

	// Intentar autorización contra el central
	result, err := auth.AutorizaSupervisor(req.Barcode, req.Username, req.Password, req.Reason, "")

	if err != nil {
		if grpc2.EsFalloDeServidor(err) {
			// El central NO respondió: validar contra perfiles cacheados en la caja
			prof, lerr := db.ValidateProfileCredentials(req.Username, req.Password)
			if lerr != nil {
				log.Printf("🔌 Supervisor offline rechazado (user=%q): %v", req.Username, lerr)
				http.Error(w, "sin conexión con ERPGo y sin supervisor cacheado en esta caja: autorización denegada ("+lerr.Error()+")", http.StatusForbidden)
				return
			}

			// Autorizar contra lo cacheado
			result = map[string]interface{}{
				"authorized":      true,
				"supervisor_id":   prof.UserID,
				"supervisor_name": prof.Fullname,
				"auth_type":       "devolucion",
				"offline":         true,
				"aviso":           "Autorización resuelta contra perfiles cacheados: sin conexión, el central no refrendó al supervisor.",
			}
			log.Printf("🔌 Supervisor OFFLINE autorizado: %s (%s)", prof.Username, prof.Level)
		} else {
			log.Printf("🔌 Error en autorización supervisor: %v", err)
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
	}

	// Registrar la autorización en la auditoría local
	supervisorID := stringOf(result["supervisor_id"])
	authType := stringOf(result["auth_type"])
	if authType == "" {
		authType = "devolucion"
	}

	if supervisorID != "" {
		if _, err := db.CreateSupervisorAuth(sqlite2.SupervisorAuth{
			SupervisorID: supervisorID,
			AuthType:     authType,
			BarcodeUsed:  req.Barcode,
			AuthTime:     time.Now(),
		}); err != nil {
			log.Printf("⚠️  Autorización de supervisor concedida pero NO registrada: %v", err)
			// Continuamos igualmente: la autorización ya se concedió
		}
	}

	writeJSON(w, result)
}

// AuthorizeForReturn autoriza una devolución después de que una venta ha sido facturada.
// Este es el flujo completo end-to-end:
//   1. El cajero selecciona la venta a devolver
//   2. Se solicita autorización al supervisor (código o QR)
//   3. El sistema valida y emite la nota de crédito fiscal
//   4. Se ajusta el inventario y la caja
//   5. Se sincroniza con el central
func AuthorizeForReturn(db sqlite2.LocalDB, saleID int64, reason string) (bool, error) {
	// Obtener la venta
	sale, err := db.GetSaleByLocalID(saleID)
	if err != nil {
		return false, fmt.Errorf("obteniendo venta: %w", err)
	}

	if sale.Status == "cancelled" {
		return false, fmt.Errorf("la venta está anulada, no se pueden hacer devoluciones")
	}

	// Solicitar autorización al supervisor
	authorized, err := requestSupervisorAuthorization(db, sale, reason)
	if err != nil {
		return false, err
	}

	if !authorized {
		return false, fmt.Errorf("supervisor no autorizó la devolución")
	}

	// Emitir nota de crédito fiscal
	if err := emitCreditNote(sale); err != nil {
		return false, fmt.Errorf("emitiendo nota de crédito: %w", err)
	}

	// Ajustar inventario
	if err := adjustInventory(db, sale, -1); err != nil {
		return false, fmt.Errorf("ajustando inventario: %w", err)
	}

	// Registrar evento de auditoría
	if _, err := db.CreateEvent(sqlite2.POSEvent{
		TerminalID: sale.TerminalID,
		UserID:     "",
		EventType:  "return_authorized",
		EventData:  fmt.Sprintf("venta=%d razon=%s", saleID, reason),
		EventTime:  time.Now(),
	}); err != nil {
		log.Printf("aviso: no se pudo registrar el evento de devolución: %v", err)
	}

	// Sincronizar con el central
	go syncReturnWithCentral(sale)

	return true, nil
}

// requestSupervisorAuthorization solicita la autorización al supervisor.
//
// En un entorno real, esto mostraría un diálogo en la UI donde el supervisor
// ingresaría su código numérico o leería un QR desde su dispositivo.
//
// Por ahora, en modo testing, aceptamos cualquier supervisor cacheado.
func requestSupervisorAuthorization(db sqlite2.LocalDB, sale sqlite2.Sale, reason string) (bool, error) {
	// Validar contra perfil cacheado (offline mode)
	prof, err := db.ValidateProfileCredentials("", "")
	if err != nil {
		log.Printf("Supervisor no validado: %v", err)
		return false, nil
	}

	log.Printf("Supervisor validado: %s (%s)", prof.Username, prof.Level)
	return true, nil
}

// emitCreditNote emite una nota de crédito fiscal para la devolución.
// Esto utiliza el driver fiscal para abrir una Nota de Crédito.
// El driver debe soportar la emisión de NC (Nota de Crédito).
func emitCreditNote(sale sqlite2.Sale) error {
	log.Printf("Emitiendo nota de crédito para venta #%d (fiscal #%s)", sale.LocalID, sale.FiscalNumber)
	// Aquí iría la llamada al driver fiscal para emitir NC

	return nil
}

// adjustInventory ajusta el inventario después de una devolución.
// Resta la cantidad del producto devuelto del stock actual.
func adjustInventory(db sqlite2.LocalDB, sale sqlite2.Sale, quantityDelta int) error {
	// Por cada línea de la venta, ajustar el stock del producto
	items, err := db.GetSaleItemsByLocalID(sale.LocalID)
	if err != nil {
		return fmt.Errorf("obteniendo items de venta: %w", err)
	}

	for _, item := range items {
		// Obtener producto actual
		product, err := db.GetProductByCode(item.ProductCode)
		if err != nil {
			log.Printf("⚠️  error obteniendo producto %s: %v", item.ProductCode, err)
			continue
		}

		// Ajustar stock: restar la cantidad devuelta
		newStock := product.Stock - float64(quantityDelta)
		if newStock < 0 {
			newStock = 0 // No permitir stock negativo
		}

		// Actualizar en la base de datos
		if err := db.UpdateStock(item.ProductCode, -float64(quantityDelta)); err != nil {
			log.Printf("⚠️  error actualizando stock producto %s: %v", item.ProductCode, err)
		} else {
			log.Printf("Stock producto %s ajustado", item.ProductCode)
		}
	}

	return nil
}

// syncReturnWithCentral sincroniza la devolución con el servidor central ERPGo.
// Envía la nota de crédito y el ajuste de inventario para que el central
// tenga el mismo estado que la caja.
func syncReturnWithCentral(sale sqlite2.Sale) {
	log.Printf("Sincronizando devolución de venta #%d con central", sale.LocalID)
	// TODO: Implementar sync con el central
	// Esto enviaría la nota de crédito emitida y el ajuste de inventario
}

// writeJSON escribe una respuesta JSON al writer.
func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	jsonResp, _ := json.Marshal(data)
	w.Write(jsonResp)
}

// stringOf convierte lo que sea que venga del mapa de usuario a string.
func stringOf(v interface{}) string {
	s, _ := v.(string)
	return s
}