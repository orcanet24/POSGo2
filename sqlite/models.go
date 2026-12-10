package sqlite2

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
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
	ImageURL sql.NullString `json:"image_url"`
	LastSync *time.Time     `json:"last_sync"`
}

// Customer represents a customer in the POS local database.
//
// Address, Phone y Email son PII: se escriben cifradas (fieldcrypt) y se
// devuelven en claro al lector del modelo.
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
//
// SaleUUID es la identidad idempotente ante el ERP (F-14). Currency,
// ExchangeRate, RateSource e IgtfAmount son el dinero real de la caja
// (F-12). Timestamp se escribe en hora local CON offset y Timezone guarda
// la zona (F-G), para que una venta de la tarde no caiga en el reporte del
// día siguiente.
type Sale struct {
	LocalID    int64         `json:"local_id"`
	SaleUUID   string        `json:"sale_uuid"`
	RemoteID   sql.NullInt64 `json:"remote_id"`
	TerminalID string        `json:"terminal_id"`
	Timestamp  time.Time     `json:"timestamp"`
	Timezone   string        `json:"timezone"`
	// SaleDate es el día LOCAL en que el cajero cobró (YYYY-MM-DD). Se guarda
	// explícito porque SQLite rechaza índices sobre strftime(...,'localtime')
	// ("non-deterministic") y porque DATE(timestamp) normaliza a UTC: una cena
	// cobrada a las 21:30 -04:00 caía en el reporte del día siguiente (F-G).
	SaleDate      string  `json:"sale_date"`
	CustomerRIF   string  `json:"customer_rif"`
	CustomerName  string  `json:"customer_name"`
	Subtotal      float64 `json:"subtotal"`
	Tax           float64 `json:"tax"`
	Total         float64 `json:"total"`
	Discount      float64 `json:"discount"`
	Currency      string  `json:"currency"`
	ExchangeRate  float64 `json:"exchange_rate"`
	RateSource    string  `json:"rate_source"`
	IGTFAmount    float64 `json:"igtf_amount"`
	Status        string  `json:"status"`
	FiscalNumber  string  `json:"fiscal_number"`
	FiscalSerial  string  `json:"fiscal_serial"`
	ReprintCount  int     `json:"reprint_count"`
	PaymentMethod string  `json:"payment_method"`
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
//
// REGLA (F-13): Amount es lo APLICADO a la factura. DeliveredAmount conserva
// lo entregado y ChangeAmount el vuelto, para que el arqueo sume lo que de
// verdad entra en el cajón y no el cobro inflado con el cambio.
type SalePayment struct {
	ID              int64   `json:"id"`
	SaleLocalID     int64   `json:"sale_local_id"`
	Method          string  `json:"method"`
	Amount          float64 `json:"amount"`
	DeliveredAmount float64 `json:"delivered_amount"`
	ChangeAmount    float64 `json:"change_amount"`
	Currency        string  `json:"currency"`
	ExchangeRate    float64 `json:"exchange_rate"`
	Reference       string  `json:"reference"`
}

// Timeout for all database operations.
const dbTimeout = 10 * time.Second

// =============================================================================
// ULID sin dependencias nuevas (F-14)
// =============================================================================

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID devuelve un identificador de 26 caracteres estilo ULID: 10 de tiempo
// (ordenables) y 16 aleatorios con crypto/rand. Se usa como sale_uuid para que
// la idempotencia ante el ERP sobreviva a restauraciones de la base local.
func NewULID() (string, error) {
	var raw [16]byte
	ms := uint64(time.Now().UTC().UnixMilli())
	raw[0] = byte(ms >> 40)
	raw[1] = byte(ms >> 32)
	raw[2] = byte(ms >> 24)
	raw[3] = byte(ms >> 16)
	raw[4] = byte(ms >> 8)
	raw[5] = byte(ms)
	if _, err := rand.Read(raw[6:]); err != nil {
		return "", fmt.Errorf("ulid: %w", err)
	}

	out := make([]byte, 26)
	var acc uint32
	var bits uint
	pos := 25
	for i := len(raw) - 1; i >= 0; i-- {
		acc |= uint32(raw[i]) << bits
		bits += 8
		for bits >= 5 && pos >= 0 {
			out[pos] = crockford[acc&0x1f]
			acc >>= 5
			bits -= 5
			pos--
		}
	}
	for pos >= 0 {
		out[pos] = crockford[0]
		pos--
	}
	return string(out), nil
}

// =============================================================================
// Helpers de cifrado de campos
// =============================================================================

// seal cifra un valor sensible. Vacío o sin cifrador pasa tal cual: la caja
// nunca se bloquea por un problema de clave, pero Open() falla antes si la
// clave no se puede cargar, así que en la práctica enc siempre existe.
func (l *LocalDB) seal(plain string) (string, error) {
	if plain == "" || l.enc == nil {
		return plain, nil
	}
	return l.encryptField(plain)
}

// open descifra un valor. Un dato heredado en claro se devuelve intacto.
func (l *LocalDB) open(stored string) (string, error) {
	if stored == "" || l.enc == nil {
		return stored, nil
	}
	return l.decryptField(stored)
}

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
		`SELECT code, name, price, tax_rate, stock, category, barcode, image_url, last_sync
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
		var category, barcode, imageURL sql.NullString
		if err := rows.Scan(&p.Code, &p.Name, &p.Price, &p.TaxRate, &p.Stock, &category, &barcode, &imageURL, &lastSync); err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		p.Category = category
		p.Barcode = barcode
		p.ImageURL = imageURL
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
		`INSERT INTO products (code, name, price, tax_rate, stock, category, barcode, image_url, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(code) DO UPDATE SET
		   name = excluded.name,
		   price = excluded.price,
		   tax_rate = excluded.tax_rate,
		   stock = excluded.stock,
		   category = excluded.category,
		   barcode = excluded.barcode,
		   image_url = excluded.image_url,
		   last_sync = excluded.last_sync`,
		p.Code, p.Name, p.Price, p.TaxRate, p.Stock, p.Category, p.Barcode, p.ImageURL, p.LastSync,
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
		`SELECT code, name, price, tax_rate, stock, category, barcode, image_url, last_sync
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
		var category, barcode, imageURL sql.NullString
		if err := rows.Scan(&p.Code, &p.Name, &p.Price, &p.TaxRate, &p.Stock, &category, &barcode, &imageURL, &lastSync); err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		p.Category = category
		p.Barcode = barcode
		p.ImageURL = imageURL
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

	addr, err := l.seal(c.Address)
	if err != nil {
		return fmt.Errorf("cifrando dirección: %w", err)
	}
	phone, err := l.seal(c.Phone)
	if err != nil {
		return fmt.Errorf("cifrando teléfono: %w", err)
	}
	email, err := l.seal(c.Email)
	if err != nil {
		return fmt.Errorf("cifrando email: %w", err)
	}

	_, err = l.db.ExecContext(ctx,
		`INSERT INTO customers (rif, name, address, phone, email, credit_limit, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.RIF, c.Name, addr, phone, email, c.CreditLimit, c.LastSync,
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
	return l.scanCustomer(row)
}

func (l *LocalDB) scanCustomer(row rowScanner) (Customer, error) {
	var c Customer
	var lastSync sql.NullTime
	var addr, phone, email sql.NullString
	err := row.Scan(&c.RIF, &c.Name, &addr, &phone, &email, &c.CreditLimit, &lastSync)
	if err != nil {
		if err == sql.ErrNoRows {
			return c, fmt.Errorf("customer not found")
		}
		return c, fmt.Errorf("get customer: %w", err)
	}
	if c.Address, err = l.open(addr.String); err != nil {
		return c, err
	}
	if c.Phone, err = l.open(phone.String); err != nil {
		return c, err
	}
	if c.Email, err = l.open(email.String); err != nil {
		return c, err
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
		c, err := l.scanCustomer(rows)
		if err != nil {
			return nil, err
		}
		customers = append(customers, c)
	}
	return customers, rows.Err()
}

// UpsertCustomer inserts or updates a customer based on its RIF.
func (l *LocalDB) UpsertCustomer(c Customer) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	addr, err := l.seal(c.Address)
	if err != nil {
		return fmt.Errorf("cifrando dirección: %w", err)
	}
	phone, err := l.seal(c.Phone)
	if err != nil {
		return fmt.Errorf("cifrando teléfono: %w", err)
	}
	email, err := l.seal(c.Email)
	if err != nil {
		return fmt.Errorf("cifrando email: %w", err)
	}

	_, err = l.db.ExecContext(ctx,
		`INSERT INTO customers (rif, name, address, phone, email, credit_limit, last_sync)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(rif) DO UPDATE SET
		   name = excluded.name,
		   address = excluded.address,
		   phone = excluded.phone,
		   email = excluded.email,
		   credit_limit = excluded.credit_limit,
		   last_sync = excluded.last_sync`,
		c.RIF, c.Name, addr, phone, email, c.CreditLimit, c.LastSync,
	)
	if err != nil {
		return fmt.Errorf("upsert customer: %w", err)
	}
	return nil
}

// =============================================================================
// Sale CRUD
// =============================================================================

// CreateSale inserts a sale with its items and payments in a single
// transaction, and returns the LocalID of the created sale.
//
// Qué garantiza (son los fallos que la auditoría encontró):
//   - sale_uuid: nace con ULID si el llamador no lo puso (F-14);
//   - dinero: moneda, tasa, fuente de la tasa e IGTF quedan escritos junto a
//     la venta, y cada pago guarda aplicado/entregado/vuelto (F-12, F-13);
//   - fecha: timestamp en hora local con offset y zona guardada (F-G);
//   - referencia de pago: cifrada en disco (E).
func (l *LocalDB) CreateSale(s Sale, items []SaleItem, payments []SalePayment) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	if s.SaleUUID == "" {
		uid, err := NewULID()
		if err != nil {
			return 0, err
		}
		s.SaleUUID = uid
	}
	if s.Currency == "" {
		s.Currency = "VES"
	}
	if s.ExchangeRate <= 0 {
		s.ExchangeRate = 1
		if s.RateSource == "" {
			s.RateSource = "SIN-TASA"
		}
	}
	if s.RateSource == "" {
		s.RateSource = "BCV"
	}
	ts := s.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	if ts.Location() == nil {
		ts = ts.Local()
	}
	if s.Timezone == "" {
		s.Timezone = zoneName(ts)
	}

	// Transacción única: si un renglón o un pago falla, la venta NO queda a
	// medias. Se conserva el diseño original (era de lo poco que estaba bien)
	// porque en una caja fiscal no puede existir "venta sin renglones" ni
	// venta sin pagos: con ambas mitades el arqueo y la sync mienten.
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO sales (sale_uuid, terminal_id, timestamp, timezone, sale_date, customer_rif, customer_name,
		 subtotal, tax, total, discount, currency, exchange_rate, rate_source, igtf_amount,
		 status, fiscal_number, fiscal_serial, payment_method, turn_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.SaleUUID, s.TerminalID, ts.Format(time.RFC3339), s.Timezone, ts.Format("2006-01-02"), s.CustomerRIF, s.CustomerName,
		s.Subtotal, s.Tax, s.Total, s.Discount, s.Currency, s.ExchangeRate, s.RateSource, s.IGTFAmount,
		s.Status, s.FiscalNumber, s.FiscalSerial, s.PaymentMethod, s.TurnID,
	)
	if err != nil {
		return 0, fmt.Errorf("insert sale: %w", err)
	}

	localID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("last insert id: %w", err)
	}

	for _, item := range items {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO sale_items (sale_local_id, product_code, description, quantity, unit_price, tax_rate, total)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			localID, item.ProductCode, item.Description, item.Quantity, item.UnitPrice, item.TaxRate, item.Total,
		)
		if err != nil {
			return 0, fmt.Errorf("insert sale item: %w", err)
		}
	}

	for _, payment := range payments {
		applied := payment.Amount
		if applied < 0 {
			applied = 0
		}
		delivered := payment.DeliveredAmount
		if delivered <= 0 {
			delivered = applied
		}
		change := payment.ChangeAmount
		if change < 0 {
			change = 0
		}
		pCurr := payment.Currency
		if pCurr == "" {
			pCurr = s.Currency
		}
		pRate := payment.ExchangeRate
		if pRate <= 0 {
			pRate = s.ExchangeRate
		}
		ref, err := l.seal(payment.Reference)
		if err != nil {
			return 0, fmt.Errorf("cifrando referencia de pago: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO sale_payments (sale_local_id, method, amount, delivered_amount, change_amount,
			 currency, exchange_rate, reference)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			localID, payment.Method, round2Cent(applied), round2Cent(delivered), round2Cent(change), pCurr, pRate, ref,
		)
		if err != nil {
			return 0, fmt.Errorf("insert sale payment: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit transaction: %w", err)
	}
	return localID, nil
}

// round2Cent redondea a céntimos antes de tocar disco: los flotantes que llegan
// de la UI traen colas binarias (45.299999999) y un arqueo discute por céntimos.
func round2Cent(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// zoneName devuelve la zona legible de un instante: nombre IANA si el sistema
// lo conoce ("America/Caracas") y si no, el offset ("UTC-04"). Se guarda para
// poder convertir el timestamp aunque la caja cambie de fuso.
func zoneName(t time.Time) string {
	if loc := t.Location(); loc != nil {
		if name := loc.String(); name != "" && name != "UTC" && name != "Local" && !strings.HasPrefix(name, "UTC") {
			return name
		}
	}
	_, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	return fmt.Sprintf("UTC%s%02d", sign, offset/3600)
}

const saleColumns = `local_id, COALESCE(sale_uuid,''), remote_id, COALESCE(terminal_id,''),
	COALESCE(timestamp,''), COALESCE(timezone,''), COALESCE(sale_date,''), COALESCE(customer_rif,''), COALESCE(customer_name,''),
	COALESCE(subtotal,0), COALESCE(tax,0), COALESCE(total,0), COALESCE(discount,0),
	COALESCE(currency,'VES'), COALESCE(exchange_rate,1), COALESCE(rate_source,''), COALESCE(igtf_amount,0),
	COALESCE(status,'pending'), COALESCE(fiscal_number,''), COALESCE(fiscal_serial,''),
	COALESCE(reprint_count,0), COALESCE(payment_method,''), turn_id`

// scanSale lee una venta. El interfaz rowScanner vive en turnos.go (mismo
// paquete) y permite usar esta misma función con *sql.Row y con *sql.Rows.
func scanSale(row rowScanner) (Sale, error) {
	var s Sale
	var remoteID interface{}
	var tsRaw string
	var reprint int
	err := row.Scan(
		&s.LocalID, &s.SaleUUID, &remoteID, &s.TerminalID,
		&tsRaw, &s.Timezone, &s.SaleDate, &s.CustomerRIF, &s.CustomerName,
		&s.Subtotal, &s.Tax, &s.Total, &s.Discount,
		&s.Currency, &s.ExchangeRate, &s.RateSource, &s.IGTFAmount,
		&s.Status, &s.FiscalNumber, &s.FiscalSerial, &reprint, &s.PaymentMethod,
		&s.TurnID,
	)
	if err != nil {
		return s, err
	}
	s.ReprintCount = reprint
	if rf, ok := remoteID.(int64); ok && rf != 0 {
		s.RemoteID = sql.NullInt64{Int64: rf, Valid: true}
	}
	s.Timestamp = parseSaleTime(tsRaw)
	return s, nil
}

// parseSaleTime lee el timestamp en cualquier layout que la caja haya escrito
// alguna vez: ISO con offset (desde esta reparación) o "YYYY-MM-DD HH:MM:SS"
// heredado en UTC.
func parseSaleTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

func scanSales(rows *sql.Rows) ([]Sale, error) {
	var sales []Sale
	for rows.Next() {
		s, err := scanSale(rows)
		if err != nil {
			return nil, fmt.Errorf("scan sale: %w", err)
		}
		sales = append(sales, s)
	}
	return sales, rows.Err()
}

// GetSaleByLocalID retrieves a sale by its local ID.
func (l *LocalDB) GetSaleByLocalID(localID int64) (Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT `+saleColumns+` FROM sales WHERE local_id = ?`, localID)
	s, err := scanSale(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return s, fmt.Errorf("sale not found: %d", localID)
		}
		return s, fmt.Errorf("get sale: %w", err)
	}
	return s, nil
}

// GetSaleByUUID retrieves a sale by its ULID. Lo usa el endpoint de
// reimpresión cuando el llamador identifica la venta por su identidad buena.
func (l *LocalDB) GetSaleByUUID(uuid string) (Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT `+saleColumns+` FROM sales WHERE sale_uuid = ?`, strings.TrimSpace(uuid))
	s, err := scanSale(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return s, fmt.Errorf("sale not found: %s", uuid)
		}
		return s, fmt.Errorf("get sale by uuid: %w", err)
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
		`SELECT `+saleColumns+` FROM sales
		 WHERE status = 'pending'
		   AND (next_attempt IS NULL OR next_attempt <= ?)
		 ORDER BY local_id`,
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

// localDatePred es el PREDICADO de "día de la venta" para los reportes.
//
// Forma en OR (y no CASE ... = ?) a propósito: el primer término es exacto
// sobre la columna sale_date y SQLite puede usar idx_sales_sale_date; el
// segundo solo corre para las filas HEREDADAS que nacieron sin columna, donde
// hay que derivar el día local desde el timestamp UTC. Con CASE la condición
// no es sargable y la caja escanearía todo el histórico en cada consulta de la
// UI (F-G).
const localDatePred = `(sale_date = ? OR
	(COALESCE(sale_date,'') = '' AND strftime('%Y-%m-%d', timestamp, 'localtime') = ?))`

// GetSalesByDate retrieves all sales of a given LOCAL calendar date
// (YYYY-MM-DD as the cashier sees it).
func (l *LocalDB) GetSalesByDate(date string) ([]Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT `+saleColumns+` FROM sales WHERE `+localDatePred+`
		 ORDER BY timestamp`,
		date, date,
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

// GetSalesSummary returns the count and total of sales for a given LOCAL date
// (YYYY-MM-DD) using the same definition of "day" as GetSalesByDate.
func (l *LocalDB) GetSalesSummary(date string) (count int, total float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT COALESCE(COUNT(*), 0), COALESCE(SUM(total), 0)
		 FROM sales WHERE `+localDatePred+` AND status != 'cancelled'`,
		date, date,
	)
	err = row.Scan(&count, &total)
	if err != nil {
		return 0, 0, fmt.Errorf("get sales summary: %w", err)
	}
	return count, total, nil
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

// MarkSaleReprinted incrementa el contador de reimpresiones y estampa el
// momento. Es el rastro de auditoría de cada copia emitida (F-10).
func (l *LocalDB) MarkSaleReprinted(localID int64, at time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE sales SET reprint_count = COALESCE(reprint_count,0) + 1, reprint_at = ? WHERE local_id = ?`,
		at.Format(time.RFC3339), localID,
	)
	if err != nil {
		return fmt.Errorf("mark sale reprinted: %w", err)
	}
	return nil
}

// GetSalePaymentsByLocalID retrieves all payments for a given sale, with the
// reference decrypted and applied/delivered/change separated (F-13, E).
func (l *LocalDB) GetSalePaymentsByLocalID(localID int64) ([]SalePayment, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT id, sale_local_id, method, amount,
		        CASE WHEN COALESCE(delivered_amount,0) > 0 THEN delivered_amount ELSE amount END,
		        COALESCE(change_amount,0),
		        CASE WHEN COALESCE(currency,'') = '' THEN 'VES' ELSE currency END,
		        CASE WHEN COALESCE(exchange_rate,0) > 0 THEN exchange_rate ELSE 1 END,
		        COALESCE(reference,'')
		 FROM sale_payments WHERE sale_local_id = ? ORDER BY id`,
		localID,
	)
	if err != nil {
		return nil, fmt.Errorf("get sale payments: %w", err)
	}
	defer rows.Close()

	var payments []SalePayment
	for rows.Next() {
		var p SalePayment
		var ref string
		if err := rows.Scan(&p.ID, &p.SaleLocalID, &p.Method, &p.Amount, &p.DeliveredAmount,
			&p.ChangeAmount, &p.Currency, &p.ExchangeRate, &ref); err != nil {
			return nil, fmt.Errorf("scan payment: %w", err)
		}
		if p.Reference, err = l.open(ref); err != nil {
			return nil, err
		}
		payments = append(payments, p)
	}
	return payments, rows.Err()
}

// =============================================================================
// Configuración local persistente (tasa BCV conocida, etc.)
// =============================================================================

// SetConfigValue guarda un valor en la configuración local.
func (l *LocalDB) SetConfigValue(key, value string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO local_config (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		key, value)
	if err != nil {
		return fmt.Errorf("guardando config %s: %w", key, err)
	}
	return nil
}

// GetConfigValue lee un valor; ok=false si la clave no existe o está vacía.
func (l *LocalDB) GetConfigValue(key string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	var value string
	err := l.db.QueryRowContext(ctx, `SELECT COALESCE(value,'') FROM local_config WHERE key = ?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("leyendo config %s: %w", key, err)
	}
	if strings.TrimSpace(value) == "" {
		return "", false, nil
	}
	return value, true, nil
}

// SetBCVRate cachea el último tipo de cambio conocido por la caja. La fuente
// es el sync de catálogo: si el ERP manda la tasa junto a los productos, la
// caja la guarda y así puede cobrar en divisa sin preguntarle al cajero.
func (l *LocalDB) SetBCVRate(rate float64) error {
	if rate <= 0 {
		return fmt.Errorf("tasa inválida: %.4f", rate)
	}
	return l.SetConfigValue(bcvRateKey, strconv.FormatFloat(rate, 'f', -1, 64))
}

// BCVRate devuelve la última tasa conocida y si existe.
func (l *LocalDB) BCVRate() (float64, bool) {
	raw, ok, err := l.GetConfigValue(bcvRateKey)
	if err != nil || !ok {
		return 0, false
	}
	rate, err := strconv.ParseFloat(raw, 64)
	if err != nil || rate <= 0 {
		return 0, false
	}
	return rate, true
}

const bcvRateKey = "bcv_rate"

// EnsureSaleUUIDs asigna ULID a todas las ventas antiguas que no tienen
// identificador y los persiste. Se llama una sola vez al arrancar el worker
// (no en cada reintento): la idempotencia ante el ERP exige que el número de
// una venta sea inmutable desde el primer intento.
func (l *LocalDB) EnsureSaleUUIDs() (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx, `SELECT local_id FROM sales WHERE COALESCE(sale_uuid,'') = '' ORDER BY local_id`)
	if err != nil {
		return 0, fmt.Errorf("listando ventas sin identificador: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("listando ventas sin identificador: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	done := 0
	for _, id := range ids {
		if _, err := l.EnsureSaleUUID(id); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

// EnsureSaleUUID devuelve el identificador idempotente de una venta, creándolo
// y persistiéndolo si la venta es antigua y no lo tenía.
//
// Se invoca UNA sola vez por venta (en el primer intento de subida), no en
// cada reintento: si cada reintento generara un número nuevo, el ERP vería
// ventas distintas en cada intento y la idempotencia sería un espejismo.
func (l *LocalDB) EnsureSaleUUID(localID int64) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	var uuid string
	err := l.db.QueryRowContext(ctx, `SELECT COALESCE(sale_uuid,'') FROM sales WHERE local_id = ?`, localID).Scan(&uuid)
	if err != nil {
		return "", fmt.Errorf("leyendo sale_uuid de %d: %w", localID, err)
	}
	if uuid != "" {
		return uuid, nil
	}

	candidate, err := NewULID()
	if err != nil {
		return "", err
	}
	res, err := l.db.ExecContext(ctx,
		`UPDATE sales SET sale_uuid = ? WHERE local_id = ? AND COALESCE(sale_uuid,'') = ''`,
		candidate, localID)
	if err != nil {
		return "", fmt.Errorf("asignando sale_uuid a %d: %w", localID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Alguien (otro ciclo) la ganó: se devuelve la que quedó en disco.
		if err := l.db.QueryRowContext(ctx, `SELECT sale_uuid FROM sales WHERE local_id = ?`, localID).Scan(&uuid); err != nil {
			return "", fmt.Errorf("releyendo sale_uuid de %d: %w", localID, err)
		}
		return uuid, nil
	}
	return candidate, nil
}
