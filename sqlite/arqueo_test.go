package sqlite2

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openTestDB abre una base local real en un directorio temporal. Se usa en
// todas las pruebas de dinero/turno: cuadrar un arqueo sobre mocks no prueba
// nada, porque el defecto estaba precisamente en el SQL.
func openTestDB(t *testing.T) *LocalDB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "pos_test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetTerminalInfo("caja-test", 7)
	return db
}

// TestArqueoSumaAplicadoNoEntregado protege F-13: el vuelto no es cobro.
//
// Venta de 90 VES cobrada con 100 en efectivo: al cajón entran 90. Antes se
// guardaba amount=100 (lo entregado) y el arqueo marcaba 100, es decir, un
// sobrante falso de 10 en cada venta con cambio.
func TestArqueoSumaAplicadoNoEntregado(t *testing.T) {
	db := openTestDB(t)

	turnID, err := db.OpenTurnFull("caja1", "Cajera Uno", "", "", "nuevo", 50, 0)
	if err != nil {
		t.Fatalf("OpenTurnFull: %v", err)
	}

	localID, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 90, Subtotal: 90, Status: "pending", PaymentMethod: "cash"},
		[]SaleItem{{Description: "Harina", Quantity: 1, UnitPrice: 90, Total: 90}},
		[]SalePayment{{Method: "cash", Amount: 90, DeliveredAmount: 100, ChangeAmount: 10, Currency: "VES"}},
	)
	if err != nil {
		t.Fatalf("CreateSale: %v", err)
	}

	ves, usd, card, err := db.ExpectedDrawer(turnID)
	if err != nil {
		t.Fatalf("ExpectedDrawer: %v", err)
	}
	if want := 140.0; ves != want { // fondo 50 + aplicado 90
		t.Errorf("efectivo esperado = %.2f, want %.2f (el vuelto se está contando como cobro)", ves, want)
	}
	if usd != 0 || card != 0 {
		t.Errorf("esperado USD/tarjeta = %.2f/%.2f, want 0/0", usd, card)
	}

	// El aplicado/entregado/vuelto deben sobrevivir a la lectura del modelo.
	pays, err := db.GetSalePaymentsByLocalID(localID)
	if err != nil {
		t.Fatalf("GetSalePaymentsByLocalID: %v", err)
	}
	if len(pays) != 1 {
		t.Fatalf("pagos = %d, want 1", len(pays))
	}
	p := pays[0]
	if p.Amount != 90 || p.DeliveredAmount != 100 || p.ChangeAmount != 10 {
		t.Errorf("pago = aplicado %.2f / entregado %.2f / vuelto %.2f, want 90/100/10",
			p.Amount, p.DeliveredAmount, p.ChangeAmount)
	}

	// El cierre debe arrojar diferencia 0 con un cajón realmente cuadrado.
	turn, err := db.CloseTurnFull(turnID, 140, 0, 0, "X", "", "", "")
	if err != nil {
		t.Fatalf("CloseTurnFull: %v", err)
	}
	if turn.Difference != 0 {
		t.Errorf("difference = %.2f, want 0", turn.Difference)
	}
}

// TestArqueoCuadraTarjeta protege F-13 (punto 2): el arqueo comparaba solo
// efectivo; la tarjeta declarada se guardaba pero nunca se cuadraba.
func TestArqueoCuadraTarjeta(t *testing.T) {
	db := openTestDB(t)

	turnID, err := db.OpenTurnFull("caja1", "Cajera Uno", "", "", "nuevo", 0, 0)
	if err != nil {
		t.Fatalf("OpenTurnFull: %v", err)
	}
	if _, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 200, Subtotal: 200, Status: "pending", PaymentMethod: "card"},
		[]SaleItem{{Description: "TV", Quantity: 1, UnitPrice: 200, Total: 200}},
		[]SalePayment{{Method: "card", Amount: 200, DeliveredAmount: 200, Currency: "VES", Reference: "AUTH-77"}},
	); err != nil {
		t.Fatalf("CreateSale: %v", err)
	}

	if _, _, card, err := db.ExpectedDrawer(turnID); err != nil || card != 200 {
		t.Fatalf("tarjeta esperada = %.2f (%v), want 200", card, err)
	}

	// Declaran 180 de tarjeta: faltan 20 (POS falsificado, retención, etc.).
	turn, err := db.CloseTurnFull(turnID, 0, 0, 180, "Z", "", "", "arqueo")
	if err != nil {
		t.Fatalf("CloseTurnFull: %v", err)
	}
	if want := -20.0; turn.DifferenceCard != want {
		t.Errorf("difference_card = %.2f, want %.2f", turn.DifferenceCard, want)
	}
	if turn.DeclaredCard != 180 || turn.SystemCard != 200 {
		t.Errorf("declarada/esperada = %.2f/%.2f, want 180/200", turn.DeclaredCard, turn.SystemCard)
	}

	// La referencia de la autorización es PII indirecta: no puede leerse en claro.
	var stored string
	if err := db.GetDB().QueryRow(`SELECT COALESCE(reference,'') FROM sale_payments LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("leyendo reference crudo: %v", err)
	}
	if stored == "AUTH-77" {
		t.Error("la referencia de pago quedó EN CLARO en disco")
	}
}

// TestSaleUlidEsUnicoYPersistente protege F-14: la identidad de la venta no
// puede depender del autoincrement.
func TestSaleUlidEsUnicoYPersistente(t *testing.T) {
	db := openTestDB(t)

	id, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 10, Status: "pending"},
		[]SaleItem{{Description: "Café", Quantity: 1, UnitPrice: 10, Total: 10}},
		nil,
	)
	if err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	s, err := db.GetSaleByLocalID(id)
	if err != nil {
		t.Fatalf("GetSaleByLocalID: %v", err)
	}
	if len(s.SaleUUID) != 26 {
		t.Fatalf("sale_uuid = %q (%d chars), want 26 caracteres estilo ULID", s.SaleUUID, len(s.SaleUUID))
	}
	// Asegura idempotencia del backfill: llamarlo dos veces no cambia nada.
	again, err := db.EnsureSaleUUID(id)
	if err != nil {
		t.Fatalf("EnsureSaleUUID: %v", err)
	}
	if again != s.SaleUUID {
		t.Errorf("EnsureSaleUUID regeneró el identificador: %q -> %q", s.SaleUUID, again)
	}

	// Una venta antigua (sin uuid) la rellena EnsureSaleUUID de forma
	// persistente, no en cada reintento.
	if _, err := db.GetDB().Exec(`INSERT INTO sales (local_id, terminal_id, total, status) VALUES (9001, 'caja-test', 5, 'pending')`); err != nil {
		t.Fatalf("insert antigua: %v", err)
	}
	u1, err := db.EnsureSaleUUID(9001)
	if err != nil {
		t.Fatalf("EnsureSaleUUID antigua: %v", err)
	}
	u2, err := db.EnsureSaleUUID(9001)
	if err != nil {
		t.Fatalf("EnsureSaleUUID antigua 2: %v", err)
	}
	if u1 == "" || u1 != u2 {
		t.Errorf("backfill inestable: %q vs %q", u1, u2)
	}
}

// TestNewULIDFormat verifica el generador sin dependencias.
func TestNewULIDFormat(t *testing.T) {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		u, err := NewULID()
		if err != nil {
			t.Fatalf("NewULID: %v", err)
		}
		if len(u) != 26 {
			t.Fatalf("longitud %d, want 26 (%q)", len(u), u)
		}
		for _, r := range u {
			if !contains(alphabet, r) {
				t.Fatalf("carácter fuera de Crockford base32: %q en %q", r, u)
			}
		}
		if seen[u] {
			t.Fatalf("ULID duplicado: %q", u)
		}
		seen[u] = true
	}
}

func contains(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

// TestVentaDeLaTardeCierraEnSuDia protege F-G: una venta cobrada a las 21:30
// hora local con offset no puede aparecer en el reporte del día siguiente.
func TestVentaDeLaTardeCierraEnSuDia(t *testing.T) {
	db := openTestDB(t)

	tarde := time.Date(2026, 11, 22, 21, 30, 0, 0, time.FixedZone("VET", -4*3600))
	if _, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 42, Status: "pending", Timestamp: tarde},
		[]SaleItem{{Description: "Arroz", Quantity: 1, UnitPrice: 42, Total: 42}},
		nil,
	); err != nil {
		t.Fatalf("CreateSale: %v", err)
	}

	count, total, err := db.GetSalesSummary("2026-11-22")
	if err != nil {
		t.Fatalf("GetSalesSummary: %v", err)
	}
	if count != 1 || total != 42 {
		t.Errorf("reporte del 22: %d ventas / %.2f, want 1 / 42.00", count, total)
	}
	if c, _, _ := db.GetSalesSummary("2026-11-23"); c != 0 {
		t.Errorf("la venta de la tarde cayó en el reporte del día siguiente (%d)", c)
	}

	sales, err := db.GetSalesByDate("2026-11-22")
	if err != nil || len(sales) != 1 {
		t.Fatalf("GetSalesByDate = %d (%v), want 1", len(sales), err)
	}
	if sales[0].Timestamp.Hour() != 21 {
		t.Errorf("timestamp leído = %s, want la hora local 21", sales[0].Timestamp.Format(time.RFC3339))
	}
	if sales[0].Timezone == "" {
		t.Error("la zona de la caja no se guardó")
	}
	// La zona se guarda legible (nombre IANA si el sistema lo conoce), no
	// como un offset suelto: es lo que permite reconvertir aunque la caja
	// cambie de fuso.
	if sales[0].Timezone != "VET" && !strings.HasPrefix(sales[0].Timezone, "UTC") {
		t.Logf("zona guardada = %q (aceptable: nombre de zona del sistema)", sales[0].Timezone)
	}
	// Storage ISO con offset: legible y sin ambigüedad de fuso.
	raw := ""
	if err := db.GetDB().QueryRow(`SELECT timestamp FROM sales WHERE local_id = ?`, sales[0].LocalID).Scan(&raw); err != nil {
		t.Fatalf("leyendo timestamp crudo: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, raw); err != nil {
		t.Errorf("timestamp no es ISO con offset: %q", raw)
	}
	if len(raw) < 25 {
		t.Errorf("timestamp sin offset guardado: %q", raw)
	}
}

// TestMonedaTasaIGTFSeGuardan protege F-12 en la parte del terminal: la caja
// conoce la tasa con la que cobró y el IGTF que retuvo; eso debe quedar
// escrito junto a la venta, y una venta con divisa sin tasa debe quedar
// marcada como SIN-TASA (no inventar 1.0 en silencio).
func TestMonedaTasaIGTFSeGuardan(t *testing.T) {
	db := openTestDB(t)

	id, err := db.CreateSale(
		Sale{
			TerminalID: "caja-test", Total: 400, Status: "pending",
			Currency: "VES", ExchangeRate: 40, RateSource: "BCV", IGTFAmount: 12,
		},
		[]SaleItem{{Description: "Aceite", Quantity: 1, UnitPrice: 400, Total: 400}},
		[]SalePayment{{Method: "cash_usd", Amount: 10, DeliveredAmount: 10, Currency: "USD", ExchangeRate: 40}},
	)
	if err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	s, err := db.GetSaleByLocalID(id)
	if err != nil {
		t.Fatalf("GetSaleByLocalID: %v", err)
	}
	if s.Currency != "VES" || s.ExchangeRate != 40 || s.IGTFAmount != 12 || s.RateSource != "BCV" {
		t.Errorf("dinero guardado = %q/%.2f/%.2f/%q, want VES/40/12/BCV",
			s.Currency, s.ExchangeRate, s.IGTFAmount, s.RateSource)
	}

	// Sin tasa explícita: se guarda 1 pero etiquetado SIN-TASA.
	id2, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 100, Status: "pending", ExchangeRate: 0},
		[]SaleItem{{Description: "Pan", Quantity: 1, UnitPrice: 100, Total: 100}},
		nil,
	)
	if err != nil {
		t.Fatalf("CreateSale 2: %v", err)
	}
	s2, _ := db.GetSaleByLocalID(id2)
	if s2.ExchangeRate != 1 || s2.RateSource != "SIN-TASA" {
		t.Errorf("sin tasa: %.2f/%q, want 1/SIN-TASA", s2.ExchangeRate, s2.RateSource)
	}

	// El pago debe conservar su propia moneda y tasa para el arqueo central.
	pays, err := db.GetSalePaymentsByLocalID(id)
	if err != nil || len(pays) != 1 {
		t.Fatalf("pagos = %d (%v)", len(pays), err)
	}
	if pays[0].Currency != "USD" || pays[0].ExchangeRate != 40 {
		t.Errorf("pago = %q/%.2f, want USD/40", pays[0].Currency, pays[0].ExchangeRate)
	}
}

// TestCacheProfileYValidacionLocal protege F-11: el login local solo abre si
// el verificador cacheado coincide, y fail-closed en todo lo demás.
func TestCacheProfileYValidacionLocal(t *testing.T) {
	db := openTestDB(t)

	if err := db.CacheProfile("42", "cajera1", "s3cret", "Ana Cajera", "supervisor", "21255511"); err != nil {
		t.Fatalf("CacheProfile: %v", err)
	}

	p, err := db.ValidateProfileCredentials("cajera1", "s3cret")
	if err != nil {
		t.Fatalf("ValidateProfileCredentials con clave correcta: %v", err)
	}
	if p.Level != "supervisor" || p.UserID != "42" || p.Fullname != "Ana Cajera" {
		t.Errorf("perfil cacheado = %+v", p)
	}
	if p.PasswordHash == "s3cret" {
		t.Error("se guardó la contraseña en claro")
	}

	if _, err := db.ValidateProfileCredentials("cajera1", "mala"); err != ErrCredencialLocal {
		t.Errorf("clave errónea = %v, want ErrCredencialLocal", err)
	}
	if _, err := db.ValidateProfileCredentials("fantasma", "x"); err != ErrPerfilDesconocido {
		t.Errorf("usuario no cacheado = %v, want ErrPerfilDesconocido", err)
	}

	// Supervisor offline por código de barras y por usuario/clave.
	if _, err := db.ValidateSupervisorCredentials("21255511", "", ""); err != nil {
		t.Errorf("supervisor por carnet: %v", err)
	}
	if _, err := db.ValidateSupervisorCredentials("", "cajera1", "s3cret"); err != nil {
		t.Errorf("supervisor por usuario/clave: %v", err)
	}

	// Un cajero normal NO autoriza: fail-closed.
	if err := db.CacheProfile("43", "cajero2", "pin2", "Beto Cajero", "cajero", "21255512"); err != nil {
		t.Fatalf("CacheProfile cajero: %v", err)
	}
	if _, err := db.ValidateSupervisorCredentials("", "cajero2", "pin2"); err == nil {
		t.Error("un cajero obtuvo autorización de supervisor")
	}
	// Sin red y sin supervisor cacheado no hay forma de autorizar a un
	// desconocido.
	if _, err := db.ValidateSupervisorCredentials("noexiste", "", ""); err == nil {
		t.Error("se autorizó un carnet desconocido sin conexión")
	}
}

// TestCreateSaleEsAtomico: si un renglón o un pago no se puede escribir, la
// venta NO puede quedar registrada a medias. El diseño original ya usaba
// transacción y se conservó a propósito: una venta sin renglones o sin pagos
// rompe el arqueo local y manda al ERP una venta irreconocible.
//
// Se fuerza el fallo con un trigger que aborta el INSERT de sale_payments: así
// la venta y sus renglones YA se escribieron y la transacción tiene que
// revertirlos. Probar solo "falla la primera sentencia" no probaría nada.
func TestCreateSaleEsAtomico(t *testing.T) {
	db := openTestDB(t)

	const q = `CREATE TEMP TRIGGER fail_payment BEFORE INSERT ON sale_payments
		BEGIN SELECT RAISE(ABORT, 'prueba de atomicidad'); END`
	if _, err := db.GetDB().Exec(q); err != nil {
		t.Fatalf("creando trigger: %v", err)
	}

	_, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 10, Status: "pending"},
		[]SaleItem{{Description: "Agua", Quantity: 1, UnitPrice: 10, Total: 10}},
		[]SalePayment{{Method: "cash", Amount: 10}},
	)
	if err == nil {
		t.Fatal("el pago abortado debía devolver error")
	}

	for table, want := range map[string]int{"sales": 0, "sale_items": 0, "sale_payments": 0} {
		var n int
		if err := db.GetDB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatalf("contando %s: %v", table, err)
		}
		if n != want {
			t.Errorf("%s quedó con %d filas, want %d (la transacción no revirtió)", table, n, want)
		}
	}

	// Y al quitar el trigger la misma venta entra completa: el aborto no
	// dejó la base inservible.
	if _, err := db.GetDB().Exec(`DROP TRIGGER fail_payment`); err != nil {
		t.Fatalf("dropando trigger: %v", err)
	}
	id, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 10, Status: "pending"},
		[]SaleItem{{Description: "Agua", Quantity: 1, UnitPrice: 10, Total: 10}},
		[]SalePayment{{Method: "cash", Amount: 12, DeliveredAmount: 12, ChangeAmount: 2}},
	)
	if err != nil {
		t.Fatalf("CreateSale tras quitar el trigger: %v", err)
	}
	var items, pays int
	_ = db.GetDB().QueryRow(`SELECT COUNT(*) FROM sale_items WHERE sale_local_id=?`, id).Scan(&items)
	_ = db.GetDB().QueryRow(`SELECT COUNT(*) FROM sale_payments WHERE sale_local_id=?`, id).Scan(&pays)
	if items != 1 || pays != 1 {
		t.Errorf("venta completa = %d renglones/%d pagos, want 1/1", items, pays)
	}
}

// TestMigracionIdempotenteConColumnasNuevas comprueba que abrir la misma base
// dos veces no duplica columnas ni rompe datos (patrón PRAGMA table_info).
func TestMigracionIdempotenteConColumnasNuevas(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pos_test.db")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	id, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 7, Status: "pending"},
		[]SaleItem{{Description: "Agua", Quantity: 1, UnitPrice: 7, Total: 7}},
		[]SalePayment{{Method: "cash", Amount: 7, DeliveredAmount: 10, ChangeAmount: 3}},
	)
	if err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	db.Close()

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("Open 2 (migración idempotente): %v", err)
	}
	defer db2.Close()

	s, err := db2.GetSaleByLocalID(id)
	if err != nil {
		t.Fatalf("GetSaleByLocalID tras reopen: %v", err)
	}
	if s.SaleUUID == "" {
		t.Error("el sale_uuid se perdió al reabrir")
	}
	pays, err := db2.GetSalePaymentsByLocalID(id)
	if err != nil || len(pays) != 1 || pays[0].ChangeAmount != 3 {
		t.Fatalf("pagos tras reopen = %+v (%v)", pays, err)
	}
}
