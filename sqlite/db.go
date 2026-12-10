package sqlite2

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"log"
	"time"

	_ "modernc.org/sqlite"
)

// LocalDB wraps sql.DB for local SQLite operations with field-level encryption.
type LocalDB struct {
	db         *sql.DB
	terminalID string
	branchID   int
	// enc cifra los campos sensibles (PII y referencias de pago). nil solo si
	// Open falló antes de cargar la clave (no debería: Open retorna error).
	enc *fieldCipher
}

// Open abre la base local y CONECTA lo que antes estaba declarado sin más.
//
// Cambios frente a la versión auditada:
//   - se elimina el "_key=" hardcodeado: modernc.org/sqlite lo ignoraba, así
//     que el "cifrado de la base" era ficticio. La protección real es el
//     cifrado por campo (fieldcrypt.go) con clave DPAPI por estación.
//   - Open ahora SI invoca migrateFieldEncryption (F-E): sin esta llamada la
//     migración existía pero no la ejecutaba nadie y los datos sensibles se
//     guardaban en claro.
func Open(path string) (*LocalDB, error) {
	connStr := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON", path)
	db, err := sql.Open("sqlite", connStr)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// SQLite admite un solo escritor: un conector evita "database is locked".
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(time.Hour)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	local := &LocalDB{db: db}
	if err := local.createSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}

	// Cifrador de campos: clave por estación, sellada con DPAPI en "<db>.key".
	// Convención elegida: la clave vive junto a la base y se llama como ella
	// (pos_terminal.db -> pos_terminal.db.key). Ver el comentario de
	// TestKeyFileCreatedAndReused: la prueba esperaba "pos_test.key", que no
	// era el nombre real; se unifica con el código.
	keyPath := path + ".key"
	key, err := loadOrCreateFieldKey(keyPath)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("clave de campos: %w", err)
	}
	local.enc, err = newFieldCipher(key)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("cifrador de campos: %w", err)
	}

	// MIGRACIÓN DE CIFRADO (F-E): cifra lo heredado en claro. El fallo es
	// fatal a propósito: una caja que vende con la PII del cliente en claro y
	// no lo dice es peor que una caja que no arranca y avisa.
	if err := local.migrateFieldEncryption(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migración de cifrado de campos: %w", err)
	}

	return local, nil
}

// createSchema initializes all tables and indexes.
func (l *LocalDB) createSchema() error {
	stmts := []string{
		// Products table
		`CREATE TABLE IF NOT EXISTS products (
			code TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			price REAL NOT NULL DEFAULT 0,
			tax_rate REAL NOT NULL DEFAULT 0,
			stock REAL NOT NULL DEFAULT 0,
			category TEXT,
			barcode TEXT,
			image_url TEXT,
			last_sync DATETIME
		)`,

		// Customers table: address/phone/email viajan cifrados (fieldcrypt).
		`CREATE TABLE IF NOT EXISTS customers (
			rif TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			address TEXT,
			phone TEXT,
			email TEXT,
			credit_limit REAL DEFAULT 0,
			last_sync DATETIME
		)`,

		// Sales table.
		//
		// sale_uuid (F-14): correlativo estable estilo ULID que viaja al ERP
		// como sale_local_id. El autoincrement local NO sirve de identidad:
		// al restaurar/copiar una base vuelve a empezar y el ERP deduplica
		// por (terminal_id, sale_local_id), marcando "already_exists" ventas
		// que jamás facturan.
		// currency/exchange_rate/rate_source/igtf_amount (F-12): la caja conoce
		// la tasa y el IGTF con los que COBRO; el ERP ya no los inventa.
		// timestamp en ISO con offset local + timezone (F-G).
		// reprint_count/reprint_at (F-10): rastro de cada reimpresión.
		`CREATE TABLE IF NOT EXISTS sales (
			local_id INTEGER PRIMARY KEY AUTOINCREMENT,
			sale_uuid TEXT,
			remote_id INTEGER,
			terminal_id TEXT,
			timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
			timezone TEXT,
			sale_date TEXT,
			customer_rif TEXT,
			customer_name TEXT,
			subtotal REAL NOT NULL DEFAULT 0,
			tax REAL NOT NULL DEFAULT 0,
			total REAL NOT NULL DEFAULT 0,
			discount REAL DEFAULT 0,
			currency TEXT DEFAULT 'VES',
			exchange_rate REAL DEFAULT 1,
			rate_source TEXT DEFAULT '',
			igtf_amount REAL DEFAULT 0,
			status TEXT DEFAULT 'pending',
			fiscal_number TEXT,
			fiscal_serial TEXT,
			reprint_count INTEGER DEFAULT 0,
			reprint_at DATETIME,
			payment_method TEXT,
			sync_attempts INTEGER DEFAULT 0,
			last_sync_error TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Sale items table
		`CREATE TABLE IF NOT EXISTS sale_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sale_local_id INTEGER NOT NULL,
			product_code TEXT,
			description TEXT,
			quantity REAL NOT NULL DEFAULT 0,
			unit_price REAL NOT NULL DEFAULT 0,
			tax_rate REAL NOT NULL DEFAULT 0,
			total REAL NOT NULL DEFAULT 0,
			FOREIGN KEY(sale_local_id) REFERENCES sales(local_id) ON DELETE CASCADE
		)`,

		// Sale payments table.
		//
		// amount = importe APLICADO a la factura; delivered_amount lo
		// entregado; change_amount el vuelto (F-13). El arqueo debe sumar
		// applied: antes se sumaba lo entregado y toda venta con vuelto
		// inflaba el efectivo esperado del cajón.
		`CREATE TABLE IF NOT EXISTS sale_payments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sale_local_id INTEGER NOT NULL,
			method TEXT NOT NULL,
			amount REAL NOT NULL DEFAULT 0,
			delivered_amount REAL DEFAULT 0,
			change_amount REAL DEFAULT 0,
			currency TEXT DEFAULT 'VES',
			exchange_rate REAL DEFAULT 1,
			reference TEXT,
			FOREIGN KEY(sale_local_id) REFERENCES sales(local_id) ON DELETE CASCADE
		)`,

		// Sync queue table
		`CREATE TABLE IF NOT EXISTS sync_queue (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sale_local_id INTEGER NOT NULL UNIQUE,
			priority INTEGER DEFAULT 5,
			attempts INTEGER DEFAULT 0,
			last_error TEXT,
			next_attempt DATETIME,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Local configuration table
		`CREATE TABLE IF NOT EXISTS local_config (
			key TEXT PRIMARY KEY,
			value TEXT,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Terminal registry table
		`CREATE TABLE IF NOT EXISTS terminal_registry (
			terminal_id TEXT PRIMARY KEY,
			branch_id INTEGER,
			branch_name TEXT,
			api_key TEXT,
			server_url TEXT,
			printer_port TEXT,
			printer_brand TEXT,
			last_sync DATETIME
		)`,

		// =============================================
		// Perfiles POS (replicados desde ERP)
		//
		// password_hash guarda un derivado PBKDF2 de la contraseña que el
		// usuario demostró al entrar EN LÍNEA. Se cachea para poder abrir
		// sesión offline (F-11).
		// =============================================
		`CREATE TABLE IF NOT EXISTS pos_profiles (
			user_id TEXT PRIMARY KEY,
			username TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			fullname TEXT,
			level TEXT CHECK(level IN ('cajero','supervisor','admin','master')) DEFAULT 'cajero',
			barcode TEXT,
			is_active INTEGER DEFAULT 1,
			cached_at DATETIME,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// =============================================
		// Eventos POS (auditoría)
		// =============================================
		`CREATE TABLE IF NOT EXISTS pos_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			terminal_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			event_type TEXT CHECK(event_type IN ('login','logout','sale','devolucion','turn_open','turn_close','cierre_caja')),
			event_data TEXT,
			event_time DATETIME DEFAULT CURRENT_TIMESTAMP,
			supervisor_id TEXT
		)`,

		// =============================================
		// Authorizaciones supervisor
		// =============================================
		`CREATE TABLE IF NOT EXISTS supervisor_auth (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER,
			supervisor_id TEXT NOT NULL,
			auth_type TEXT NOT NULL,
			auth_time DATETIME DEFAULT CURRENT_TIMESTAMP,
			barcode_used TEXT,
			FOREIGN KEY (event_id) REFERENCES pos_events(id)
		)`,

		// =============================================
		// Indexes on frequently queried columns
		// =============================================

		// Products indexes
		`CREATE INDEX IF NOT EXISTS idx_products_barcode ON products(barcode)`,
		`CREATE INDEX IF NOT EXISTS idx_products_category ON products(category)`,
		`CREATE INDEX IF NOT EXISTS idx_products_name ON products(name)`,

		// Customers indexes
		`CREATE INDEX IF NOT EXISTS idx_customers_name ON customers(name)`,

		// Sales indexes
		`CREATE INDEX IF NOT EXISTS idx_sales_status ON sales(status)`,
		`CREATE INDEX IF NOT EXISTS idx_sales_timestamp ON sales(timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_sales_terminal ON sales(terminal_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sales_customer_rif ON sales(customer_rif)`,
		`CREATE INDEX IF NOT EXISTS idx_sales_remote_id ON sales(remote_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sales_fiscal ON sales(fiscal_number, fiscal_serial)`,

		// Los índices que dependen de columnas NUEVAS (sale_uuid, local_uuid de
		// turnos, username único de perfiles) se crean DESPUÉS de la migración
		// de columnas, más abajo. En una caja antigua esas columnas todavía no
		// existen en este punto y crear el índice aquí abortaba todo Open():
		// la caja quedaba inservible al actualizar el binario.
		// Sale items indexes
		`CREATE INDEX IF NOT EXISTS idx_sale_items_sale_id ON sale_items(sale_local_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sale_items_product ON sale_items(product_code)`,

		// Sale payments indexes
		`CREATE INDEX IF NOT EXISTS idx_sale_payments_sale_id ON sale_payments(sale_local_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sale_payments_method ON sale_payments(method)`,

		// Sync queue indexes
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_sync_queue_sale_id ON sync_queue(sale_local_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sync_queue_priority ON sync_queue(priority, next_attempt)`,
		`CREATE INDEX IF NOT EXISTS idx_sync_queue_next_attempt ON sync_queue(next_attempt)`,

		// Perfiles POS indexes
		`CREATE INDEX IF NOT EXISTS idx_profiles_barcode ON pos_profiles(barcode)`,
		`CREATE INDEX IF NOT EXISTS idx_profiles_level ON pos_profiles(level)`,

		// Eventos POS indexes
		`CREATE INDEX IF NOT EXISTS idx_events_terminal ON pos_events(terminal_id)`,
		`CREATE INDEX IF NOT EXISTS idx_events_user ON pos_events(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_events_time ON pos_events(event_time)`,

		// Supervisor auth indexes
		`CREATE INDEX IF NOT EXISTS idx_supervisor_auth_event ON supervisor_auth(event_id)`,
		`CREATE INDEX IF NOT EXISTS idx_supervisor_auth_user ON supervisor_auth(supervisor_id)`,

		// =============================================
		// Turnos (cash register shifts) tables
		// =============================================
		`CREATE TABLE IF NOT EXISTS turnos (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			local_uuid TEXT,
			terminal_id TEXT,
			branch_id INTEGER DEFAULT 0,
			user_id TEXT,
			user_name TEXT,
			supervisor_id TEXT,
			supervisor_name TEXT,
			opened_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			closed_at DATETIME,
			initial_fund REAL DEFAULT 0,
			initial_fund_usd REAL DEFAULT 0,
			declared_cash REAL DEFAULT 0,
			declared_cash_usd REAL DEFAULT 0,
			declared_card REAL DEFAULT 0,
			system_cash REAL DEFAULT 0,
			system_cash_usd REAL DEFAULT 0,
			system_card REAL DEFAULT 0,
			difference REAL DEFAULT 0,
			difference_usd REAL DEFAULT 0,
			difference_card REAL DEFAULT 0,
			total_sales REAL DEFAULT 0,
			total_refunds REAL DEFAULT 0,
			sales_count INTEGER DEFAULT 0,
			status TEXT DEFAULT 'open',
			closure_type TEXT,
			till_purpose TEXT,
			notes TEXT,
			open_synced INTEGER DEFAULT 0,
			close_synced INTEGER DEFAULT 0,
			remote_id TEXT,
			sync_attempts INTEGER DEFAULT 0,
			last_sync_error TEXT,
			next_attempt DATETIME
		)`,
		`CREATE TABLE IF NOT EXISTS turn_payments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			turn_id INTEGER NOT NULL,
			method TEXT NOT NULL,
			amount REAL NOT NULL DEFAULT 0,
			reference TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(turn_id) REFERENCES turnos(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_turnos_status ON turnos(status)`,
		`CREATE INDEX IF NOT EXISTS idx_turnos_terminal ON turnos(terminal_id)`,
		`CREATE INDEX IF NOT EXISTS idx_turnos_date ON turnos(opened_at)`,
		`CREATE INDEX IF NOT EXISTS idx_turn_payments_turn_id ON turn_payments(turn_id)`,
	}

	for _, stmt := range stmts {
		if _, err := l.db.Exec(stmt); err != nil {
			return fmt.Errorf("schema exec failed: %w", err)
		}
	}

	// Columnas añadidas después de que algunas cajas ya tenían su SQLite.
	// CREATE TABLE IF NOT EXISTS no las agrega a una tabla existente, así que
	// se migra explícitamente con PRAGMA table_info. Es idempotente.
	if err := l.ensureColumns("turnos", map[string]string{
		"local_uuid":        "TEXT",
		"supervisor_id":     "TEXT",
		"supervisor_name":   "TEXT",
		"initial_fund_usd":  "REAL DEFAULT 0",
		"declared_cash_usd": "REAL DEFAULT 0",
		"declared_card":     "REAL DEFAULT 0",
		"system_cash_usd":   "REAL DEFAULT 0",
		"system_card":       "REAL DEFAULT 0",
		"difference_usd":    "REAL DEFAULT 0",
		"difference_card":   "REAL DEFAULT 0",
		"closure_type":      "TEXT",
		"till_purpose":      "TEXT",
		"open_synced":       "INTEGER DEFAULT 0",
		"close_synced":      "INTEGER DEFAULT 0",
		"remote_id":         "TEXT",
		"sync_attempts":     "INTEGER DEFAULT 0",
		"last_sync_error":   "TEXT",
		"next_attempt":      "DATETIME",
	}); err != nil {
		return err
	}

	// F-12/F-13/F-14/F-G: las columnas nuevas de la venta.
	if err := l.ensureColumns("sales", map[string]string{
		"turn_id":       "INTEGER",
		"next_attempt":  "DATETIME",
		"sale_uuid":     "TEXT",
		"timezone":      "TEXT",
		"sale_date":     "TEXT",
		"currency":      "TEXT DEFAULT 'VES'",
		"exchange_rate": "REAL DEFAULT 1",
		"rate_source":   "TEXT DEFAULT ''",
		"igtf_amount":   "REAL DEFAULT 0",
		"reprint_count": "INTEGER DEFAULT 0",
		"reprint_at":    "DATETIME",
	}); err != nil {
		return err
	}

	if err := l.ensureColumns("sale_payments", map[string]string{
		"delivered_amount": "REAL DEFAULT 0",
		"change_amount":    "REAL DEFAULT 0",
		"currency":         "TEXT DEFAULT 'VES'",
		"exchange_rate":    "REAL DEFAULT 1",
	}); err != nil {
		return err
	}

	if err := l.ensureColumns("pos_profiles", map[string]string{
		"cached_at": "DATETIME",
	}); err != nil {
		return err
	}

	if err := l.ensureColumns("products", map[string]string{
		"image_url": "TEXT DEFAULT ''",
	}); err != nil {
		return err
	}

	// Índices sobre las columnas que acaban de nacer en las cajas antiguas.
	// Vienen DESPUÉS de ensureColumns a propósito: en una instalación nueva
	// las crea el CREATE TABLE + aquí; en una antigua, si se intentaran antes,
	// PRAGMA/CREATE abortaría el Open y la caja no arrancaría tras actualizar.
	//
	// Son índices Parciales UNIQUE (WHERE ... != ''): en una caja restaurada
	// puede haber varias filas antiguas SIN identificador, y SQLite admite
	// muchos NULL en un índice único pero no muchos ''. Se filtra el vacío.
	postIndexes := []string{
		// F-14: la identidad idempotente de la venta no admite duplicados.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_sales_sale_uuid
			ON sales(sale_uuid) WHERE COALESCE(sale_uuid,'') != ''`,
		// F-14: misma regla para el turno, que ya traía local_uuid.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_turnos_local_uuid
			ON turnos(local_uuid) WHERE COALESCE(local_uuid,'') != ''`,
		// F-11: un usuario cacheado es una fila por perfil; si hubo duplicados
		// heredados, el índice único abortaría el Open, así que aquí va único
		// sobre user_id (que ya es PK) y simple sobre username.
		`CREATE INDEX IF NOT EXISTS idx_profiles_username ON pos_profiles(username)`,
		// F-G: los reportes agrupan por la fecha LOCAL escrita al cobrar.
		//
		// POR QUÉ UNA COLUMNA Y NO UN ÍNDICE SOBRE strftime(...): SQLite
		// rechaza índices funcionales con expresiones no deterministas
		// ("non-deterministic use of strftime() in an index"), y
		// 'localtime' depende del fuso del sistema. sale_date guarda el día
		// local tal como lo vio el cajero; el índice es determinista y la
		// comparación del reporte es exacta.
		`CREATE INDEX IF NOT EXISTS idx_sales_sale_date ON sales(sale_date)`,
	}
	for _, stmt := range postIndexes {
		if _, err := l.db.Exec(stmt); err != nil {
			return fmt.Errorf("index post-migración: %w", err)
		}
	}

	return nil
}

// ensureColumns agrega columnas que falten a una tabla existente.
// Se apoya en PRAGMA table_info: si la columna ya está, no hace nada.
func (l *LocalDB) ensureColumns(table string, columns map[string]string) error {
	rows, err := l.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return fmt.Errorf("pragma %s: %w", table, err)
	}
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt interface{}
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan pragma %s: %w", table, err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("pragma %s: %w", table, err)
	}
	rows.Close()

	// Orden estable para que un fallo sea siempre reprochable a la misma
	// columna (los map de Go iteran en orden aleatorio).
	names := make([]string, 0, len(columns))
	for name := range columns {
		names = append(names, name)
	}
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j-1] > names[j]; j-- {
			names[j-1], names[j] = names[j], names[j-1]
		}
	}

	for _, name := range names {
		if existing[name] {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, name, columns[name])
		if _, err := l.db.Exec(stmt); err != nil {
			return fmt.Errorf("migrando %s.%s: %w", table, name, err)
		}
	}
	return nil
}

// InitializeDatabase crea el esquema inicial de la base de datos si no existe.
// Llama a createSchema para establecer todas las tablas y índices.
func InitializeDatabase(path string) error {
	// Verificar si la base ya existe
	if _, err := os.Stat(path); os.IsNotExist(err) {
		// Base nueva: crear con esquema completo
		_, err := os.Stat(filepath.Dir(path))
		if err != nil {
			if os.IsNotExist(err) {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return fmt.Errorf("creando directorio de base: %w", err)
				}
			}
		}
		log.Println("🗃️  Base de datos inexistente, creando por primera vez...")
		return nil // La creación completa ocurre en Open()
	}
	// Base existente: asegurar que tiene el esquema mínimo
	// Abrir y cerrar para verificar/ejecutar migraciones básicas
	connStr := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON", path)
	db, err := sql.Open("sqlite", connStr)
	if err != nil {
		return fmt.Errorf("open sqlite para inicializar: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(time.Hour)
	if err := db.Ping(); err != nil {
		db.Close()
		return fmt.Errorf("ping sqlite: %w", err)
	}
	local := &LocalDB{db: db}
	if err := local.ensureBasicSchema(); err != nil {
		db.Close()
		return fmt.Errorf("asegurando esquema básico: %w", err)
	}
	local.Close()
	log.Println("✅ Base de datos inicializada/verificada exitosamente")
	return nil
}

// ensureBasicSchema ejecuta las sentencias CREATE TABLE IF NOT EXISTS para
// tablas críticas sin necesidad de un Open completo.
func (l *LocalDB) ensureBasicSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS pos_profiles (
			user_id TEXT PRIMARY KEY,
			username TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			fullname TEXT,
			level TEXT CHECK(level IN ('cajero','supervisor','admin','master')) DEFAULT 'cajero',
			barcode TEXT,
			is_active INTEGER DEFAULT 1,
			cached_at DATETIME,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS pos_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			terminal_id TEXT NOT NULL,
			user_id TEXT NOT NULL,
			event_type TEXT CHECK(event_type IN ('login','logout','sale','devolucion','turn_open','turn_close','cierre_caja')),
			event_data TEXT,
			event_time DATETIME DEFAULT CURRENT_TIMESTAMP,
			supervisor_id TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS supervisor_auth (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id INTEGER,
			supervisor_id TEXT NOT NULL,
			auth_type TEXT NOT NULL,
			auth_time DATETIME DEFAULT CURRENT_TIMESTAMP,
			barcode_used TEXT,
			FOREIGN KEY (event_id) REFERENCES pos_events(id)
		)`,
	}
	for _, stmt := range stmts {
		if _, err := l.db.Exec(stmt); err != nil {
			return fmt.Errorf("creating basic schema: %w", err)
		}
	}
	return nil
}

// SetSerialNumber establece el número de serie de la estación en la base de datos.
// Se guarda en la tabla local_config para ser recuperado por el protocolo gRPC.
func (l *LocalDB) SetSerialNumber(serialNumber string) error {
	if l.db == nil {
		return fmt.Errorf("base de datos no abierta")
	}
	_, err := l.db.Exec("INSERT OR REPLACE INTO local_config (key, value) VALUES (?, ?)",
		"POS_SERIAL_NUMBER", serialNumber)
	if err != nil {
		return fmt.Errorf("guardando número de serie: %w", err)
	}
	log.Println("📛 Número de serie establecido:", serialNumber)
	return nil
}

// Close closes the underlying database connection.
func (l *LocalDB) Close() error {
	if l.db != nil {
		return l.db.Close()
	}
	return nil
}

// GetDB returns the underlying *sql.DB for custom queries.
func (l *LocalDB) GetDB() *sql.DB {
	return l.db
}
