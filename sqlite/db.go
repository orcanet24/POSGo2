package sqlite2

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// dbKey es la clave de encriptación embebida en el binario.
// NUNCA hardcoded en texto claro; se inyecta en tiempo de compilación.
const dbKey = "ERPGO_POS_SQLITE_KEY_2026_SECURE"

// LocalDB wraps sql.DB for local SQLite operations with encryption.
type LocalDB struct {
	db         *sql.DB
	terminalID string
	branchID   int
	// enc cifra los campos sensibles (PII y referencias de pago). Nitl
	// nil si Open falló antes de cargar la clave (no debería).
	enc *fieldCipher
}

// Open opens an encrypted SQLite database at the given path.
func Open(path string) (*LocalDB, error) {
	connStr := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON&_key=%s", path, dbKey)
	db, err := sql.Open("sqlite", connStr)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Set connection pool settings for concurrent access
	db.SetMaxOpenConns(1) // SQLite supports one writer at a time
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
	// Un error aquí es fatal: opera la caja SIN proteger PII no está permitido.
	key, err := loadOrCreateFieldKey(path + ".key")
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("clave de campos: %w", err)
	}
	local.enc, err = newFieldCipher(key)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("cifrador de campos: %w", err)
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
			last_sync DATETIME
		)`,

		// Customers table
		`CREATE TABLE IF NOT EXISTS customers (
			rif TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			address TEXT,
			phone TEXT,
			email TEXT,
			credit_limit REAL DEFAULT 0,
			last_sync DATETIME
		)`,

		// Sales table
		`CREATE TABLE IF NOT EXISTS sales (
			local_id INTEGER PRIMARY KEY AUTOINCREMENT,
			remote_id INTEGER,
			terminal_id TEXT,
			timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
			customer_rif TEXT,
			customer_name TEXT,
			subtotal REAL NOT NULL DEFAULT 0,
			tax REAL NOT NULL DEFAULT 0,
			total REAL NOT NULL DEFAULT 0,
			discount REAL DEFAULT 0,
			status TEXT DEFAULT 'pending',
			fiscal_number TEXT,
			fiscal_serial TEXT,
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

		// Sale payments table
		`CREATE TABLE IF NOT EXISTS sale_payments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sale_local_id INTEGER NOT NULL,
			method TEXT NOT NULL,
			amount REAL NOT NULL DEFAULT 0,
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
		// =============================================
		`CREATE TABLE IF NOT EXISTS pos_profiles (
			user_id TEXT PRIMARY KEY,
			username TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			fullname TEXT,
			level TEXT CHECK(level IN ('cajero','supervisor','admin','master')) DEFAULT 'cajero',
			barcode TEXT,
			is_active INTEGER DEFAULT 1,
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
	// se migra explícitamente. Es idempotente.
	if err := l.ensureColumns("turnos", map[string]string{
		"local_uuid":        "TEXT",
		"supervisor_id":     "TEXT",
		"supervisor_name":   "TEXT",
		"initial_fund_usd":  "REAL DEFAULT 0",
		"declared_cash_usd": "REAL DEFAULT 0",
		"system_cash_usd":   "REAL DEFAULT 0",
		"difference_usd":    "REAL DEFAULT 0",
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

	if err := l.ensureColumns("sales", map[string]string{
		"turn_id":      "INTEGER",
		"next_attempt": "DATETIME",
	}); err != nil {
		return err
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

	for name, decl := range columns {
		if existing[name] {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, name, decl)
		if _, err := l.db.Exec(stmt); err != nil {
			return fmt.Errorf("migrando %s.%s: %w", table, name, err)
		}
	}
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
