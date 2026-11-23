package sqlite2

import (
	"path/filepath"
	"testing"
	"time"
)

// upgrade_test.go — LA RUTA DE ACTUALIZACIÓN.
//
// Ninguna caja del país se reinstala limpia: existe una SQLite vieja con datos
// reales. Si Open() aborta al encontrar el esquema antiguo, la reparación del
// terminal es peor que el defecto: la caja deja de vender. Estas pruebas
// siembran una base con el esquema PREVIO a la reparación (sin sale_uuid, sin
// applied/change, sin difference_card, sin cached_at) y comprueban que Open
// migra, abre, deja vender y no duplica nada al segundo arranque.

// crearLegacy siembra una base con el esquema viejo, escrita sin pasar por
// LocalDB, como la dejó una instalación anterior.
func crearLegacy(t *testing.T, path string) {
	t.Helper()

	raw := openRaw(t, path)
	defer raw.Close()

	stmts := []string{
		`CREATE TABLE products (
			code TEXT PRIMARY KEY, name TEXT NOT NULL, price REAL NOT NULL DEFAULT 0,
			tax_rate REAL NOT NULL DEFAULT 0, stock REAL NOT NULL DEFAULT 0,
			category TEXT, barcode TEXT, last_sync DATETIME)`,
		// customers con PII EN CLARO: la migración de cifrado debe encontrarla.
		`CREATE TABLE customers (
			rif TEXT PRIMARY KEY, name TEXT NOT NULL, address TEXT, phone TEXT,
			email TEXT, credit_limit REAL DEFAULT 0, last_sync DATETIME)`,
		// sales SIN sale_uuid, SIN moneda/tasa/IGTF, SIN timezone, SIN reprint.
		`CREATE TABLE sales (
			local_id INTEGER PRIMARY KEY AUTOINCREMENT, remote_id INTEGER, terminal_id TEXT,
			timestamp DATETIME DEFAULT CURRENT_TIMESTAMP, customer_rif TEXT, customer_name TEXT,
			subtotal REAL NOT NULL DEFAULT 0, tax REAL NOT NULL DEFAULT 0, total REAL NOT NULL DEFAULT 0,
			discount REAL DEFAULT 0, status TEXT DEFAULT 'pending', fiscal_number TEXT,
			fiscal_serial TEXT, payment_method TEXT, sync_attempts INTEGER DEFAULT 0,
			last_sync_error TEXT, created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			turn_id INTEGER, next_attempt DATETIME)`,
		`CREATE TABLE sale_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT, sale_local_id INTEGER NOT NULL,
			product_code TEXT, description TEXT, quantity REAL NOT NULL DEFAULT 0,
			unit_price REAL NOT NULL DEFAULT 0, tax_rate REAL NOT NULL DEFAULT 0,
			total REAL NOT NULL DEFAULT 0)`,
		// sale_payments SIN delivered/change/currency/exchange_rate.
		`CREATE TABLE sale_payments (
			id INTEGER PRIMARY KEY AUTOINCREMENT, sale_local_id INTEGER NOT NULL,
			method TEXT NOT NULL, amount REAL NOT NULL DEFAULT 0, reference TEXT)`,
		`CREATE TABLE sync_queue (
			id INTEGER PRIMARY KEY AUTOINCREMENT, sale_local_id INTEGER NOT NULL UNIQUE,
			priority INTEGER DEFAULT 5, attempts INTEGER DEFAULT 0, last_error TEXT,
			next_attempt DATETIME, created_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE local_config (key TEXT PRIMARY KEY, value TEXT, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE terminal_registry (
			terminal_id TEXT PRIMARY KEY, branch_id INTEGER, branch_name TEXT, api_key TEXT,
			server_url TEXT, printer_port TEXT, printer_brand TEXT, last_sync DATETIME)`,
		// pos_profiles SIN cached_at.
		`CREATE TABLE pos_profiles (
			user_id TEXT PRIMARY KEY, username TEXT NOT NULL, password_hash TEXT NOT NULL,
			fullname TEXT, level TEXT CHECK(level IN ('cajero','supervisor','admin','master')) DEFAULT 'cajero',
			barcode TEXT, is_active INTEGER DEFAULT 1, created_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE pos_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, terminal_id TEXT NOT NULL, user_id TEXT NOT NULL,
			event_type TEXT CHECK(event_type IN ('login','logout','sale','devolucion','turn_open','turn_close','cierre_caja')),
			event_data TEXT, event_time DATETIME DEFAULT CURRENT_TIMESTAMP, supervisor_id TEXT)`,
		`CREATE TABLE supervisor_auth (
			id INTEGER PRIMARY KEY AUTOINCREMENT, event_id INTEGER, supervisor_id TEXT NOT NULL,
			auth_type TEXT NOT NULL, auth_time DATETIME DEFAULT CURRENT_TIMESTAMP, barcode_used TEXT)`,
		// turnos SIN difference_card ni declared_card/system_card migrating.
		`CREATE TABLE turnos (
			id INTEGER PRIMARY KEY AUTOINCREMENT, local_uuid TEXT, terminal_id TEXT,
			branch_id INTEGER DEFAULT 0, user_id TEXT, user_name TEXT, supervisor_id TEXT,
			supervisor_name TEXT, opened_at DATETIME DEFAULT CURRENT_TIMESTAMP, closed_at DATETIME,
			initial_fund REAL DEFAULT 0, initial_fund_usd REAL DEFAULT 0,
			declared_cash REAL DEFAULT 0, declared_cash_usd REAL DEFAULT 0, declared_card REAL DEFAULT 0,
			system_cash REAL DEFAULT 0, system_cash_usd REAL DEFAULT 0, system_card REAL DEFAULT 0,
			difference REAL DEFAULT 0, difference_usd REAL DEFAULT 0,
			total_sales REAL DEFAULT 0, total_refunds REAL DEFAULT 0, sales_count INTEGER DEFAULT 0,
			status TEXT DEFAULT 'open', closure_type TEXT, till_purpose TEXT, notes TEXT,
			open_synced INTEGER DEFAULT 0, close_synced INTEGER DEFAULT 0, remote_id TEXT,
			sync_attempts INTEGER DEFAULT 0, last_sync_error TEXT, next_attempt DATETIME)`,
		`CREATE TABLE turn_payments (
			id INTEGER PRIMARY KEY AUTOINCREMENT, turn_id INTEGER NOT NULL, method TEXT NOT NULL,
			amount REAL NOT NULL DEFAULT 0, reference TEXT, created_at DATETIME DEFAULT CURRENT_TIMESTAMP)`,

		// Datos de una caja que ya vendió: dos ventas, una sin fiscal_number.
		`INSERT INTO sales (local_id, terminal_id, timestamp, total, status, payment_method)
		 VALUES (1, 'caja-01', '2026-11-20 18:30:00', 100, 'pending', 'cash')`,
		`INSERT INTO sales (local_id, terminal_id, timestamp, total, status, payment_method, fiscal_number)
		 VALUES (2, 'caja-01', '2026-11-21 20:00:00', 50, 'synced', 'card', '4470')`,
		`INSERT INTO sale_items (sale_local_id, description, quantity, unit_price, total)
		 VALUES (1, 'Harina', 2, 50, 100)`,
		// reference en claro: la migración la cifra.
		`INSERT INTO sale_payments (sale_local_id, method, amount, reference)
		 VALUES (1, 'cash', 100, 'REF-ANTIGUA')`,
		`INSERT INTO customers (rif, name, address, phone, email)
		 VALUES ('V-111', 'Ana', 'Av. Vieja 1', '+584140000000', 'ana@vieja.com')`,
		// Perfil heredado con hash plano (no PBKDF2): debe seguir siendo usable.
		`INSERT INTO pos_profiles (user_id, username, password_hash, fullname, level, is_active)
		 VALUES ('u-her', 'heredado', 'llano123', 'Heredado', 'supervisor', 1)`,
		`INSERT INTO turnos (id, terminal_id, user_id, opened_at, initial_fund, status)
		 VALUES (1, 'caja-01', 'u-1', '2026-11-20 18:00:00', 10, 'open')`,
	}

	for _, s := range stmts {
		if _, err := raw.Exec(s); err != nil {
			t.Fatalf("sembrando legacy: %v\nSQL: %s", err, s)
		}
	}
}

// TestOpenMigraBaseAntigua: la caja vieja arranca, migra y sigue vendiendo.
func TestOpenMigraBaseAntigua(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pos_legacy.db")
	crearLegacy(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open sobre esquema antiguo: %v", err)
	}

	// 1. Columnas nuevas presentes. El identificador idempotente se asigna en
	//    la PRIMERA PASADA de sincronización (EnsureSaleUUIDs desde el worker),
	//    no en Open: Open debe poder abrir la caja aunque nunca haya habido
	//    red, y el número solo importa cuando se habla con el ERP.
	if n, err := db.EnsureSaleUUIDs(); err != nil || n != 2 {
		t.Fatalf("EnsureSaleUUIDs = %d (%v), want 2", n, err)
	}
	sale, err := db.GetSaleByLocalID(1)
	if err != nil {
		t.Fatalf("GetSaleByLocalID: %v", err)
	}
	if len(sale.SaleUUID) != 26 {
		t.Errorf("venta antigua sin sale_uuid: %q", sale.SaleUUID)
	}
	if sale.Currency != "VES" || sale.ExchangeRate != 1 {
		t.Errorf("dinero por defecto = %q/%.2f, want VES/1", sale.Currency, sale.ExchangeRate)
	}
	if sale.ReprintCount != 0 {
		t.Errorf("reprint_count = %d, want 0", sale.ReprintCount)
	}
	if sale.Timestamp.IsZero() {
		t.Error("el timestamp heredado no se pudo leer")
	}

	// 2. La PII heredada en claro quedó cifrada en disco.
	var addrRaw, refRaw string
	if err := db.GetDB().QueryRow(`SELECT address FROM customers WHERE rif='V-111'`).Scan(&addrRaw); err != nil {
		t.Fatalf("leyendo address: %v", err)
	}
	if addrRaw != "enc:v1:"+addrRaw[len("enc:v1:"):] && addrRaw == "Av. Vieja 1" {
		t.Errorf("address heredada sigue en claro en disco: %q", addrRaw)
	}
	if err := db.GetDB().QueryRow(`SELECT reference FROM sale_payments WHERE sale_local_id=1`).Scan(&refRaw); err != nil {
		t.Fatalf("leyendo reference: %v", err)
	}
	if refRaw == "REF-ANTIGUA" {
		t.Errorf("reference heredada sigue en claro en disco: %q", refRaw)
	}

	// 3. El modelo sigue devolviendo la PII en claro (lectura compatible).
	c, err := db.GetCustomerByRIF("V-111")
	if err != nil {
		t.Fatalf("GetCustomerByRIF: %v", err)
	}
	if c.Address != "Av. Vieja 1" || c.Phone != "+584140000000" || c.Email != "ana@vieja.com" {
		t.Errorf("PII tras la migración = %+v", c)
	}
	pays, err := db.GetSalePaymentsByLocalID(1)
	if err != nil || len(pays) != 1 {
		t.Fatalf("pagos = %+v (%v)", pays, err)
	}
	if pays[0].Reference != "REF-ANTIGUA" {
		t.Errorf("reference leída = %q, want REF-ANTIGUA", pays[0].Reference)
	}
	// El pago antiguo no tiene aplicado separado: delivered cae en amount.
	if pays[0].DeliveredAmount != 100 || pays[0].ChangeAmount != 0 {
		t.Errorf("pago heredado = entregado %.2f / vuelto %.2f, want 100/0",
			pays[0].DeliveredAmount, pays[0].ChangeAmount)
	}

	// 4. La caja SIGUE VENDIENDO tras la migración.
	newID, err := db.CreateSale(
		Sale{TerminalID: "caja-01", Total: 20, Status: "pending"},
		[]SaleItem{{Description: "Agua", Quantity: 1, UnitPrice: 20, Total: 20}},
		[]SalePayment{{Method: "cash", Amount: 20, DeliveredAmount: 25, ChangeAmount: 5}},
	)
	if err != nil {
		t.Fatalf("CreateSale tras migrar: %v", err)
	}
	if _, err := db.GetSaleByLocalID(newID); err != nil {
		t.Fatalf("la venta nueva no se lee: %v", err)
	}

	// 5. Y puede cerrar el turno heredado (la columna difference_card acaba
	//    de nacer; sin migración el UPDATE habría errorado).
	turn, err := db.CloseTurnFull(1, 100, 0, 0, "Z", "", "", "cierre legacy")
	if err != nil {
		t.Fatalf("CloseTurnFull sobre turno heredado: %v", err)
	}
	if turn.DifferenceCard != 0 {
		t.Errorf("difference_card = %.2f, want 0", turn.DifferenceCard)
	}
	db.Close()

	// 6. Segundo arranque: idempotente, no regenera identificador ni clave.
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer db2.Close()
	sale2, err := db2.GetSaleByLocalID(1)
	if err != nil {
		t.Fatalf("GetSaleByLocalID 2: %v", err)
	}
	if sale2.SaleUUID != sale.SaleUUID {
		t.Errorf("el sale_uuid cambió entre arranques: %q -> %q", sale.SaleUUID, sale2.SaleUUID)
	}
	c2, err := db2.GetCustomerByRIF("V-111")
	if err != nil || c2.Address != "Av. Vieja 1" {
		t.Errorf("PII tras el segundo arranque = %+v (%v)", c2, err)
	}
}

// TestPerfilHeredadoSigueValiendo: un password_hash plano (vacio de PBKDF2)
// debe seguir validando offline, con aviso, en vez de cerrar la caja.
func TestPerfilHeredadoSigueValiendo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pos_legacy.db")
	crearLegacy(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	p, err := db.ValidateProfileCredentials("heredado", "llano123")
	if err != nil {
		t.Fatalf("perfil heredado no valida: %v", err)
	}
	if p.Level != "supervisor" {
		t.Errorf("nivel = %q, want supervisor", p.Level)
	}
	// Y la clave mala sigue rechazándose.
	if _, err := db.ValidateProfileCredentials("heredado", "otra"); err == nil {
		t.Error("el verificador heredado aceptó una clave errónea")
	}
}

// TestIndicesPostMigracion: los índices que dependen de columnas nuevas se
// crean tras ensureColumns; una caja antigua no puede abortar el Open.
func TestIndicesPostMigracion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pos_legacy.db")
	crearLegacy(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	var n int
	err = db.GetDB().QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN
		 ('idx_sales_sale_uuid','idx_turnos_local_uuid','idx_profiles_username','idx_sales_sale_date')`,
	).Scan(&n)
	if err != nil {
		t.Fatalf("contando índices: %v", err)
	}
	if n != 4 {
		t.Errorf("índices creados = %d, want 4", n)
	}

	// El índice único de sale_uuid es PARCIAL: admite las filas antiguas que
	// aún no tienen identificador (varias con vacío) sin chocar entre sí.
	if _, err := db.GetDB().Exec(
		`INSERT INTO sales (local_id, terminal_id, total, status, sale_uuid)
		 VALUES (501,'caja-01',1,'pending',''), (502,'caja-01',1,'pending','')`); err != nil {
		t.Errorf("el índice único no es parcial: %v", err)
	}

	// Pero sí prohíbe duplicar un ULID real.
	uid, err := NewULID()
	if err != nil {
		t.Fatalf("NewULID: %v", err)
	}
	if _, err := db.GetDB().Exec(
		`INSERT INTO sales (terminal_id, total, status, sale_uuid) VALUES ('c',1,'pending',?)`, uid); err != nil {
		t.Fatalf("primera inserción con ULID: %v", err)
	}
	if _, err := db.GetDB().Exec(
		`INSERT INTO sales (terminal_id, total, status, sale_uuid) VALUES ('c',1,'pending',?)`, uid); err == nil {
		t.Error("el índice único de sale_uuid no impidió duplicar el identificador")
	}
}

// TestFechaLocalEnBaseAntigua: una venta heredada escrita en UTC puede caer
// en otro día local; el reporte usa la fecha local y no debe inventarla.
func TestReporteUsaFechaLocal(t *testing.T) {
	db := openTestDB(t)

	// 21:30 hora local (offset -4) = 01:30 UTC del día siguiente.
	tarde := time.Date(2026, 11, 22, 21, 30, 0, 0, time.FixedZone("VET", -4*3600))
	if _, err := db.CreateSale(
		Sale{TerminalID: "caja-test", Total: 10, Status: "pending", Timestamp: tarde},
		[]SaleItem{{Description: "Cena", Quantity: 1, UnitPrice: 10, Total: 10}},
		nil,
	); err != nil {
		t.Fatalf("CreateSale: %v", err)
	}

	c, _, _ := db.GetSalesSummary("2026-11-22")
	if c != 1 {
		t.Errorf("reporte del 22 = %d ventas, want 1 (la cena cayó en el día siguiente)", c)
	}
	c2, _, _ := db.GetSalesSummary("2026-11-23")
	if c2 != 0 {
		t.Errorf("reporte del 23 = %d ventas, want 0", c2)
	}
	rows, err := db.GetSalesByDate("2026-11-22")
	if err != nil || len(rows) != 1 {
		t.Errorf("GetSalesByDate = %d filas (%v), want 1", len(rows), err)
	}
}
