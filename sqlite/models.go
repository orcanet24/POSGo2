package sqlite2

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Product represents a product in the POS local database.
type Product struct {
	Code     string         `json:"code"`
	Name     string         `json:"name"`
	Price    float64        `json:"price"`
	TaxRate  float64        `json:"tax_rate"`
	Stock    float64        `json:"stock"`
	Category sql.NullString `json:"category"`
	Barcode  sql.NullString `json:"barcode"`
	LastSync *time.Time     `json:"last_sync"`
}

// Customer represents a customer in the POS local database.
type Customer struct {
	RIF         string     `json:"rif"`
	Name        string     `json:"name"`
	Address     string     `json:"address"`
	Phone       string     `json:"phone"`
	Email       string     `json:"email"`
	CreditLimit float64    `json:"credit_limit"`
	LastSync    *time.Time `json:"last_sync"`
}

// Sale represents a sale transaction in the POS local database.
type Sale struct {
	LocalID       int64         `json:"local_id"`
	RemoteID      sql.NullInt64 `json:"remote_id"`
	TerminalID    string        `json:"terminal_id"`
	Timestamp     time.Time     `json:"timestamp"`
	CustomerRIF   string        `json:"customer_rif"`
	CustomerName  string        `json:"customer_name"`
	Subtotal      float64       `json:"subtotal"`
	Tax           float64       `json:"tax"`
	Total         float64       `json:"total"`
	Discount      float64       `json:"discount"`
	Status        string        `json:"status"`
	FiscalNumber  string        `json:"fiscal_number"`
	FiscalSerial  string        `json:"fiscal_serial"`
	PaymentMethod string        `json:"payment_method"`
	// TurnID vincula la venta con el turno local (turnos.id) en el que se
	// cobró. Es NULL para ventas anteriores a la gestión de turnos.
	TurnID sql.NullInt64 `json:"turn_id"`
}

// SaleItem represents an item within a sale.
type SaleItem struct {
	ID          int64   `json:"id"`
	SaleLocalID int64   `json:"sale_local_id"`
	ProductCode string  `json:"product_code"`
	Description string  `json:"description"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	TaxRate     float64 `json:"tax_rate"`
	Total       float64 `json:"total"`
}

// SalePayment represents a payment for a sale.
type SalePayment struct {
	ID          int64   `json:"id"`
	SaleLocalID int64   `json:"sale_local_id"`
	Method      string  `json:"method"`
	Amount      float64 `json:"amount"`
	Reference   string  `json:"reference"`
}

// Timeout for all database operations.
const dbTimeout = 10 * time.Second

// =============================================================================
// Product CRUD
// =============================================================================

// InsertProduct inserts a new product into the local database.
func (l *LocalDB) InsertProduct(p Product) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO products (code, name, price, tax_rate, stock, category, barcode, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Code, p.Name, p.Price, p.TaxRate, p.Stock, p.Category, p.Barcode, p.LastSync,
	)
	if err != nil {
		return fmt.Errorf("insert product: %w", err)
	}
	return nil
}

// GetProductByCode retrieves a product by its unique code.
func (l *LocalDB) GetProductByCode(code string) (Product, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT code, name, price, tax_rate, stock, category, barcode, last_sync
		 FROM products WHERE code = ?`,
		code,
	)

	var p Product
	var lastSync sql.NullTime
	var category, barcode sql.NullString
	err := row.Scan(&p.Code, &p.Name, &p.Price, &p.TaxRate, &p.Stock, &category, &barcode, &lastSync)
	if err != nil {
		if err == sql.ErrNoRows {
			return p, fmt.Errorf("product not found: %s", code)
		}
		return p, fmt.Errorf("get product: %w", err)
	}
	p.Category = category
	p.Barcode = barcode
	if lastSync.Valid {
		p.LastSync = &lastSync.Time
	}
	return p, nil
}

// SearchProducts searches products by name, code, or barcode (case-insensitive).
func (l *LocalDB) SearchProducts(query string) ([]Product, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	search := "%" + query + "%"
	rows, err := l.db.QueryContext(ctx,
		`SELECT code, name, price, tax_rate, stock, category, barcode, last_sync
		 FROM products
		 WHERE code LIKE ? OR name LIKE ? OR barcode LIKE ?
		 ORDER BY name LIMIT 100`,
		search, search, search,
	)
	if err != nil {
		return nil, fmt.Errorf("search products: %w", err)
	}
	defer rows.Close()

	var products []Product
	for rows.Next() {
		var p Product
		var lastSync sql.NullTime
		var category, barcode sql.NullString
		if err := rows.Scan(&p.Code, &p.Name, &p.Price, &p.TaxRate, &p.Stock, &category, &barcode, &lastSync); err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		p.Category = category
		p.Barcode = barcode
		if lastSync.Valid {
			p.LastSync = &lastSync.Time
		}
		products = append(products, p)
	}
	return products, rows.Err()
}

// UpdateStock adjusts the stock of a product by the given delta.
func (l *LocalDB) UpdateStock(code string, delta float64) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	result, err := l.db.ExecContext(ctx,
		`UPDATE products SET stock = stock + ? WHERE code = ?`,
		delta, code,
	)
	if err != nil {
		return fmt.Errorf("update stock: %w", err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("product not found: %s", code)
	}
	return nil
}

// UpsertProduct inserts or updates a product based on its code.
func (l *LocalDB) UpsertProduct(p Product) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO products (code, name, price, tax_rate, stock, category, barcode, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(code) DO UPDATE SET
		   name = excluded.name,
		   price = excluded.price,
		   tax_rate = excluded.tax_rate,
		   stock = excluded.stock,
		   category = excluded.category,
		   barcode = excluded.barcode,
		   last_sync = excluded.last_sync`,
		p.Code, p.Name, p.Price, p.TaxRate, p.Stock, p.Category, p.Barcode, p.LastSync,
	)
	if err != nil {
		return fmt.Errorf("upsert product: %w", err)
	}
	return nil
}

// GetAllProducts returns all products in the database.
func (l *LocalDB) GetAllProducts() ([]Product, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT code, name, price, tax_rate, stock, category, barcode, last_sync
		 FROM products ORDER BY name`,
	)
	if err != nil {
		return nil, fmt.Errorf("get all products: %w", err)
	}
	defer rows.Close()

	var products []Product
	for rows.Next() {
		var p Product
		var lastSync sql.NullTime
		var category, barcode sql.NullString
		if err := rows.Scan(&p.Code, &p.Name, &p.Price, &p.TaxRate, &p.Stock, &category, &barcode, &lastSync); err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		p.Category = category
		p.Barcode = barcode
		if lastSync.Valid {
			p.LastSync = &lastSync.Time
		}
		products = append(products, p)
	}
	return products, rows.Err()
}

// =============================================================================
// Customer CRUD
// =============================================================================

// InsertCustomer inserts a new customer into the local database.
func (l *LocalDB) InsertCustomer(c Customer) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO customers (rif, name, address, phone, email, credit_limit, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.RIF, c.Name, c.Address, c.Phone, c.Email, c.CreditLimit, c.LastSync,
	)
	if err != nil {
		return fmt.Errorf("insert customer: %w", err)
	}
	return nil
}

// GetCustomerByRIF retrieves a customer by its RIF.
func (l *LocalDB) GetCustomerByRIF(rif string) (Customer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT rif, name, address, phone, email, credit_limit, last_sync
		 FROM customers WHERE rif = ?`,
		rif,
	)

	var c Customer
	var lastSync sql.NullTime
	err := row.Scan(&c.RIF, &c.Name, &c.Address, &c.Phone, &c.Email, &c.CreditLimit, &lastSync)
	if err != nil {
		if err == sql.ErrNoRows {
			return c, fmt.Errorf("customer not found: %s", rif)
		}
		return c, fmt.Errorf("get customer: %w", err)
	}
	if lastSync.Valid {
		c.LastSync = &lastSync.Time
	}
	return c, nil
}

// SearchCustomers searches customers by RIF or name (case-insensitive).
func (l *LocalDB) SearchCustomers(query string) ([]Customer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	search := "%" + query + "%"
	rows, err := l.db.QueryContext(ctx,
		`SELECT rif, name, address, phone, email, credit_limit, last_sync
		 FROM customers
		 WHERE rif LIKE ? OR name LIKE ?
		 ORDER BY name LIMIT 100`,
		search, search,
	)
	if err != nil {
		return nil, fmt.Errorf("search customers: %w", err)
	}
	defer rows.Close()

	var customers []Customer
	for rows.Next() {
		var c Customer
		var lastSync sql.NullTime
		if err := rows.Scan(&c.RIF, &c.Name, &c.Address, &c.Phone, &c.Email, &c.CreditLimit, &lastSync); err != nil {
			return nil, fmt.Errorf("scan customer: %w", err)
		}
		if lastSync.Valid {
			c.LastSync = &lastSync.Time
		}
		customers = append(customers, c)
	}
	return customers, rows.Err()
}

// UpsertCustomer inserts or updates a customer based on its RIF.
func (l *LocalDB) UpsertCustomer(c Customer) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO customers (rif, name, address, phone, email, credit_limit, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(rif) DO UPDATE SET
		   name = excluded.name,
		   address = excluded.address,
		   phone = excluded.phone,
		   email = excluded.email,
		   credit_limit = excluded.credit_limit,
		   last_sync = excluded.last_sync`,
		c.RIF, c.Name, c.Address, c.Phone, c.Email, c.CreditLimit, c.LastSync,
	)
	if err != nil {
		return fmt.Errorf("upsert customer: %w", err)
	}
	return nil
}

// =============================================================================
// Sale CRUD
// =============================================================================

// CreateSale inserts a sale along with its items and payments in a single transaction.
// Returns the LocalID of the created sale.
func (l *LocalDB) CreateSale(s Sale, items []SaleItem, payments []SalePayment) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin transaction: %w", err)
	}

	// Insert sale
	res, err := tx.ExecContext(ctx,
		`INSERT INTO sales (terminal_id, customer_rif, customer_name, subtotal, tax, total, discount, status, fiscal_number, fiscal_serial, payment_method, turn_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.TerminalID, s.CustomerRIF, s.CustomerName, s.Subtotal, s.Tax, s.Total, s.Discount, s.Status, s.FiscalNumber, s.FiscalSerial, s.PaymentMethod, s.TurnID,
	)
	if err != nil {
		tx.Rollback()
		return 0, fmt.Errorf("insert sale: %w", err)
	}

	localID, err := res.LastInsertId()
	if err != nil {
		tx.Rollback()
		return 0, fmt.Errorf("last insert id: %w", err)
	}

	// Insert sale items
	for _, item := range items {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sale_items (sale_local_id, product_code, description, quantity, unit_price, tax_rate, total)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			localID, item.ProductCode, item.Description, item.Quantity, item.UnitPrice, item.TaxRate, item.Total,
		)
		if err != nil {
			tx.Rollback()
			return 0, fmt.Errorf("insert sale item: %w", err)
		}
	}

	// Insert sale payments
	for _, payment := range payments {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sale_payments (sale_local_id, method, amount, reference)
			 VALUES (?, ?, ?, ?)`,
			localID, payment.Method, payment.Amount, payment.Reference,
		)
		if err != nil {
			tx.Rollback()
			return 0, fmt.Errorf("insert sale payment: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit transaction: %w", err)
	}

	return localID, nil
}

// GetSaleByLocalID retrieves a sale by its local ID.
func (l *LocalDB) GetSaleByLocalID(localID int64) (Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT local_id, remote_id, terminal_id, timestamp, customer_rif, customer_name,
		        subtotal, tax, total, discount, status, fiscal_number, fiscal_serial, payment_method, turn_id
		 FROM sales WHERE local_id = ?`,
		localID,
	)

	var s Sale
	err := row.Scan(
		&s.LocalID, &s.RemoteID, &s.TerminalID, &s.Timestamp, &s.CustomerRIF, &s.CustomerName,
		&s.Subtotal, &s.Tax, &s.Total, &s.Discount, &s.Status, &s.FiscalNumber, &s.FiscalSerial, &s.PaymentMethod,
		&s.TurnID,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return s, fmt.Errorf("sale not found: %d", localID)
		}
		return s, fmt.Errorf("get sale: %w", err)
	}
	return s, nil
}

// GetPendingSales retrieves all sales with status 'pending' whose backoff has
// expired (next_attempt IS NULL or in the past).
func (l *LocalDB) GetPendingSales() ([]Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	rows, err := l.db.QueryContext(ctx,
		`SELECT local_id, remote_id, terminal_id, timestamp, customer_rif, customer_name,
		        subtotal, tax, total, discount, status, fiscal_number, fiscal_serial, payment_method, turn_id
		 FROM sales
		 WHERE status = 'pending'
		   AND (next_attempt IS NULL OR next_attempt <= ?)
		 ORDER BY timestamp`,
		now,
	)
	if err != nil {
		return nil, fmt.Errorf("get pending sales: %w", err)
	}
	defer rows.Close()

	return scanSales(rows)
}

// CountPendingSales cuenta ventas sin subir (ignora el backoff: es para la UI).
func (l *LocalDB) CountPendingSales() int {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	var n int
	_ = l.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sales WHERE status = 'pending'`,
	).Scan(&n)
	return n
}

// CountManualReviewSales cuenta ventas que el servidor rechazó por datos
// inválidos. Se muestran aparte: no se reintentan solas, necesitan a una
// persona que corrija el dato.
func (l *LocalDB) CountManualReviewSales() int {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	var n int
	_ = l.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sales WHERE status = 'manual_review'`,
	).Scan(&n)
	return n
}

// GetSalesByDate retrieves all sales for a given date (YYYY-MM-DD).
func (l *LocalDB) GetSalesByDate(date string) ([]Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT local_id, remote_id, terminal_id, timestamp, customer_rif, customer_name,
		        subtotal, tax, total, discount, status, fiscal_number, fiscal_serial, payment_method, turn_id
		 FROM sales WHERE DATE(timestamp) = ?
		 ORDER BY timestamp`,
		date,
	)
	if err != nil {
		return nil, fmt.Errorf("get sales by date: %w", err)
	}
	defer rows.Close()

	return scanSales(rows)
}

// MarkSaleSynced marks a sale as synced with the remote server.
func (l *LocalDB) MarkSaleSynced(localID int64, remoteID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE sales SET status = 'synced', remote_id = ?, next_attempt = NULL, last_sync_error = ''
		 WHERE local_id = ?`,
		remoteID, localID,
	)
	if err != nil {
		return fmt.Errorf("mark sale synced: %w", err)
	}
	return nil
}

// MarkSaleError marks a sale with an error message and increments sync_attempts.
func (l *LocalDB) MarkSaleError(localID int64, errorMsg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE sales SET status = 'error', last_sync_error = ?, sync_attempts = sync_attempts + 1 WHERE local_id = ?`,
		errorMsg, localID,
	)
	if err != nil {
		return fmt.Errorf("mark sale error: %w", err)
	}
	return nil
}

// GetSalesSummary returns the count and total of sales for a given date (YYYY-MM-DD).
func (l *LocalDB) GetSalesSummary(date string) (count int, total float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT COALESCE(COUNT(*), 0), COALESCE(SUM(total), 0)
		 FROM sales WHERE DATE(timestamp) = ? AND status != 'cancelled'`,
		date,
	)

	err = row.Scan(&count, &total)
	if err != nil {
		return 0, 0, fmt.Errorf("get sales summary: %w", err)
	}
	return count, total, nil
}

// scanSales is a helper to scan sale rows into a slice of Sale.
func scanSales(rows *sql.Rows) ([]Sale, error) {
	var sales []Sale
	for rows.Next() {
		var s Sale
		if err := rows.Scan(
			&s.LocalID, &s.RemoteID, &s.TerminalID, &s.Timestamp, &s.CustomerRIF, &s.CustomerName,
			&s.Subtotal, &s.Tax, &s.Total, &s.Discount, &s.Status, &s.FiscalNumber, &s.FiscalSerial, &s.PaymentMethod,
			&s.TurnID,
		); err != nil {
			return nil, fmt.Errorf("scan sale: %w", err)
		}
		sales = append(sales, s)
	}
	return sales, rows.Err()
}

// =============================================================================
// Additional methods for SyncWorker
// =============================================================================

// GetSaleItemsByLocalID retrieves all items for a given sale.
func (l *LocalDB) GetSaleItemsByLocalID(localID int64) ([]SaleItem, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT id, sale_local_id, product_code, description, quantity, unit_price, tax_rate, total
		 FROM sale_items WHERE sale_local_id = ?`,
		localID,
	)
	if err != nil {
		return nil, fmt.Errorf("get sale items: %w", err)
	}
	defer rows.Close()

	var items []SaleItem
	for rows.Next() {
		var item SaleItem
		if err := rows.Scan(
			&item.ID, &item.SaleLocalID, &item.ProductCode, &item.Description,
			&item.Quantity, &item.UnitPrice, &item.TaxRate, &item.Total,
		); err != nil {
			return nil, fmt.Errorf("scan sale item: %w", err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetSyncAttempts returns the current sync_attempts count for a sale.
func (l *LocalDB) GetSyncAttempts(localID int64) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT sync_attempts FROM sales WHERE local_id = ?`,
		localID,
	)

	var attempts int
	if err := row.Scan(&attempts); err != nil {
		if err == sql.ErrNoRows {
			return 0, fmt.Errorf("sale not found: %d", localID)
		}
		return 0, fmt.Errorf("get sync attempts: %w", err)
	}
	return attempts, nil
}

// MarkSaleManualReview marks a sale for manual review after exhausting retries.
func (l *LocalDB) MarkSaleManualReview(localID int64, errorMsg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE sales SET status = 'manual_review', last_sync_error = ?, sync_attempts = sync_attempts + 1 WHERE local_id = ?`,
		errorMsg, localID,
	)
	if err != nil {
		return fmt.Errorf("mark sale manual review: %w", err)
	}
	return nil
}

// MarkSaleRetry updates a sale with retry information.
func (l *LocalDB) MarkSaleRetry(localID int64, attempts int, errorMsg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE sales SET status = 'pending', last_sync_error = ?, sync_attempts = ? WHERE local_id = ?`,
		errorMsg, attempts, localID,
	)
	if err != nil {
		return fmt.Errorf("mark sale retry: %w", err)
	}
	return nil
}

// ScheduleNextSync updates the next sync attempt time in the sync_queue and
// mirrors it into sales.next_attempt so GetPendingSales can honour the backoff.
func (l *LocalDB) ScheduleNextSync(localID int64, nextAttempt time.Time, lastError string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO sync_queue (sale_local_id, next_attempt, attempts, last_error)
		 VALUES (?, ?, 1, ?)
		 ON CONFLICT(sale_local_id) DO UPDATE SET
		   next_attempt = excluded.next_attempt,
		   attempts = sync_queue.attempts + 1,
		   last_error = excluded.last_error`,
		localID, nextAttempt, lastError,
	)
	if err != nil {
		return fmt.Errorf("schedule next sync: %w", err)
	}

	if _, err := l.db.ExecContext(ctx,
		`UPDATE sales SET next_attempt = ? WHERE local_id = ?`,
		nextAttempt.UTC().Format("2006-01-02 15:04:05"), localID,
	); err != nil {
		return fmt.Errorf("schedule next sync (sale): %w", err)
	}
	return nil
}

// UpdateFiscalNumber updates the fiscal number for a sale.
func (l *LocalDB) UpdateFiscalNumber(localID int64, fiscalNumber string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE sales SET fiscal_number = ? WHERE local_id = ?`,
		fiscalNumber, localID,
	)
	if err != nil {
		return fmt.Errorf("update fiscal number: %w", err)
	}
	return nil
}

// GetSalePaymentsByLocalID retrieves all payments for a given sale.
func (l *LocalDB) GetSalePaymentsByLocalID(localID int64) ([]SalePayment, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT id, sale_local_id, method, amount, reference
		 FROM sale_payments WHERE sale_local_id = ?`,
		localID,
	)
	if err != nil {
		return nil, fmt.Errorf("get sale payments: %w", err)
	}
	defer rows.Close()

	var payments []SalePayment
	for rows.Next() {
		var p SalePayment
		if err := rows.Scan(&p.ID, &p.SaleLocalID, &p.Method, &p.Amount, &p.Reference); err != nil {
			return nil, fmt.Errorf("scan payment: %w", err)
		}
		payments = append(payments, p)
	}
	return payments, rows.Err()
}
