package sqlite2

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Turn represents a cash register shift (turno de caja).
type Turn struct {
	ID            int64      `json:"id"`
	TerminalID    string     `json:"terminal_id"`
	BranchID      int        `json:"branch_id"`
	UserID        string     `json:"user_id"`
	UserName      string     `json:"user_name"`
	OpenedAt      time.Time  `json:"opened_at"`
	ClosedAt      *time.Time `json:"closed_at"`
	InitialFund   float64    `json:"initial_fund"`
	DeclaredCash  float64    `json:"declared_cash"`
	DeclaredCard  float64    `json:"declared_card"`
	SystemCash    float64    `json:"system_cash"`
	SystemCard    float64    `json:"system_card"`
	Difference    float64    `json:"difference"`
	TotalSales    float64    `json:"total_sales"`
	TotalRefunds  float64    `json:"total_refunds"`
	SalesCount    int        `json:"sales_count"`
	Status        string     `json:"status"`
	Notes         string     `json:"notes"`
}

// =============================================================================
// Internal helpers
// =============================================================================

// turnFromRow scans a Turn from a sql.Row.
func turnFromRow(row *sql.Row) (Turn, error) {
	var t Turn
	var closedAt sql.NullTime
	var notes sql.NullString
	err := row.Scan(
		&t.ID, &t.TerminalID, &t.BranchID, &t.UserID, &t.UserName,
		&t.OpenedAt, &closedAt, &t.InitialFund, &t.DeclaredCash, &t.DeclaredCard,
		&t.SystemCash, &t.SystemCard, &t.Difference, &t.TotalSales, &t.TotalRefunds,
		&t.SalesCount, &t.Status, &notes,
	)
	if err != nil {
		return t, err
	}
	if closedAt.Valid {
		t.ClosedAt = &closedAt.Time
	}
	if notes.Valid {
		t.Notes = notes.String
	}
	return t, nil
}

// scanTurns scans multiple turns from sql.Rows.
func scanTurns(rows *sql.Rows) ([]Turn, error) {
	var turns []Turn
	for rows.Next() {
		var t Turn
		var closedAt sql.NullTime
		var notes sql.NullString
		if err := rows.Scan(
			&t.ID, &t.TerminalID, &t.BranchID, &t.UserID, &t.UserName,
			&t.OpenedAt, &closedAt, &t.InitialFund, &t.DeclaredCash, &t.DeclaredCard,
			&t.SystemCash, &t.SystemCard, &t.Difference, &t.TotalSales, &t.TotalRefunds,
			&t.SalesCount, &t.Status, &notes,
		); err != nil {
			return nil, fmt.Errorf("scan turn: %w", err)
		}
		if closedAt.Valid {
			t.ClosedAt = &closedAt.Time
		}
		if notes.Valid {
			t.Notes = notes.String
		}
		turns = append(turns, t)
	}
	return turns, rows.Err()
}

// getActiveTurnInternal reads the currently open turn (internal, takes context).
func (l *LocalDB) getActiveTurnInternal(ctx context.Context) (Turn, error) {
	row := l.db.QueryRowContext(ctx,
		`SELECT id, terminal_id, branch_id, user_id, user_name, opened_at, closed_at,
		        initial_fund, declared_cash, declared_card, system_cash, system_card,
		        difference, total_sales, total_refunds, sales_count, status, notes
		 FROM turnos WHERE status = 'open' ORDER BY opened_at DESC LIMIT 1`,
	)
	return turnFromRow(row)
}

// getTurnByIDInternal reads a turn by ID (internal, works within optional transaction).
func (l *LocalDB) getTurnByIDInternal(ctx context.Context, tx *sql.Tx, turnID int64) (Turn, error) {
	var row *sql.Row
	query := `SELECT id, terminal_id, branch_id, user_id, user_name, opened_at, closed_at,
		          initial_fund, declared_cash, declared_card, system_cash, system_card,
		          difference, total_sales, total_refunds, sales_count, status, notes
		   FROM turnos WHERE id = ?`
	if tx != nil {
		row = tx.QueryRowContext(ctx, query, turnID)
	} else {
		row = l.db.QueryRowContext(ctx, query, turnID)
	}
	t, err := turnFromRow(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return Turn{}, fmt.Errorf("turno no encontrado: %d", turnID)
		}
		return Turn{}, fmt.Errorf("get turn by id: %w", err)
	}
	return t, nil
}

// calculateTurnTotals computes system-calculated cash, card, sales and refunds
// for a turn based on sales recorded during its time window.
func (l *LocalDB) calculateTurnTotals(ctx context.Context, tx *sql.Tx, turn Turn) (
	systemCash, systemCard, totalSales, totalRefunds float64, salesCount int, err error,
) {
	// Format as SQLite DATETIME string for reliable comparison
	openedAtStr := turn.OpenedAt.UTC().Format("2006-01-02 15:04:05")

	// Total sales (non-cancelled) within the turn window
	row := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total), 0), COALESCE(COUNT(*), 0)
		 FROM sales
		 WHERE terminal_id = ? AND timestamp >= ? AND status != 'cancelled'`,
		turn.TerminalID, openedAtStr,
	)
	if err = row.Scan(&totalSales, &salesCount); err != nil {
		err = fmt.Errorf("query total sales: %w", err)
		return
	}

	// Total refunds (cancelled sales within the turn window)
	row = tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total), 0)
		 FROM sales
		 WHERE terminal_id = ? AND timestamp >= ? AND status = 'cancelled'`,
		turn.TerminalID, openedAtStr,
	)
	if err = row.Scan(&totalRefunds); err != nil {
		err = fmt.Errorf("query refunds: %w", err)
		return
	}

	// Break down payments by method
	rows, qErr := tx.QueryContext(ctx,
		`SELECT sp.method, COALESCE(SUM(sp.amount), 0)
		 FROM sale_payments sp
		 JOIN sales s ON sp.sale_local_id = s.local_id
		 WHERE s.terminal_id = ? AND s.timestamp >= ? AND s.status != 'cancelled'
		 GROUP BY sp.method`,
		turn.TerminalID, openedAtStr,
	)
	if qErr != nil {
		err = fmt.Errorf("query payments: %w", qErr)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var method string
		var amount float64
		if err = rows.Scan(&method, &amount); err != nil {
			err = fmt.Errorf("scan payment: %w", err)
			return
		}
		switch method {
		case "cash", "efectivo":
			systemCash += amount
		case "card", "tarjeta":
			systemCard += amount
		default:
			// Other methods (transfer, mobile payment, etc.) counted as cash by default
			systemCash += amount
		}
	}
	err = rows.Err()
	return
}

// =============================================================================
// Public API
// =============================================================================

// SetTerminalInfo stores the terminal ID and branch ID used when opening turns.
// Call this after Open() so turn records carry the correct terminal/branch.
func (l *LocalDB) SetTerminalInfo(terminalID string, branchID int) {
	l.terminalID = terminalID
	l.branchID = branchID
}

// OpenTurn opens a new cash register shift.
// Returns an error if a turn is already open for this terminal.
func (l *LocalDB) OpenTurn(userID, userName string, initialFund float64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	// Guard: only one active turn per terminal
	existing, err := l.getActiveTurnInternal(ctx)
	if err == nil && existing.Status == "open" {
		return 0, fmt.Errorf("ya hay un turno abierto (ID: %d, usuario: %s)", existing.ID, existing.UserName)
	}

	terminalID, branchID, err := l.resolveTerminalInfo(ctx)
	if err != nil {
		return 0, err
	}

	res, err := l.db.ExecContext(ctx,
		`INSERT INTO turnos (terminal_id, branch_id, user_id, user_name, initial_fund, status)
		 VALUES (?, ?, ?, ?, ?, 'open')`,
		terminalID, branchID, userID, userName, initialFund,
	)
	if err != nil {
		return 0, fmt.Errorf("open turn: %w", err)
	}

	return res.LastInsertId()
}

// resolveTerminalInfo returns the terminal ID and branch ID, preferring
// explicitly-set values, falling back to terminal_registry, then defaults.
func (l *LocalDB) resolveTerminalInfo(ctx context.Context) (string, int, error) {
	if l.terminalID != "" {
		return l.terminalID, l.branchID, nil
	}
	row := l.db.QueryRowContext(ctx,
		`SELECT terminal_id, COALESCE(branch_id, 0) FROM terminal_registry LIMIT 1`,
	)
	var tid string
	var bid int
	if err := row.Scan(&tid, &bid); err == nil && tid != "" {
		return tid, bid, nil
	}
	return "", 0, nil
}

// CloseTurn closes a cash register shift.
// It calculates system totals from actual sales, computes the difference
// between declared and system amounts, and marks the turn as closed.
func (l *LocalDB) CloseTurn(turnID int64, declaredCash, declaredCard float64, notes string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	turn, err := l.getTurnByIDInternal(ctx, tx, turnID)
	if err != nil {
		tx.Rollback()
		return err
	}
	if turn.Status != "open" {
		tx.Rollback()
		return fmt.Errorf("el turno %d ya está cerrado", turnID)
	}

	systemCash, systemCard, totalSales, totalRefunds, salesCount, err :=
		l.calculateTurnTotals(ctx, tx, turn)
	if err != nil {
		tx.Rollback()
		return err
	}

	difference := (declaredCash + declaredCard) - (systemCash + systemCard)
	closedAt := time.Now()

	_, err = tx.ExecContext(ctx,
		`UPDATE turnos SET
			closed_at = ?,
			declared_cash = ?,
			declared_card = ?,
			system_cash = ?,
			system_card = ?,
			difference = ?,
			total_sales = ?,
			total_refunds = ?,
			sales_count = ?,
			status = 'closed',
			notes = ?
		 WHERE id = ?`,
		closedAt, declaredCash, declaredCard, systemCash, systemCard,
		difference, totalSales, totalRefunds, salesCount, notes, turnID,
	)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("close turn: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit close turn: %w", err)
	}
	return nil
}

// GetActiveTurn returns the currently open turn, or an error if none.
func (l *LocalDB) GetActiveTurn() (Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	turn, err := l.getActiveTurnInternal(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			return Turn{}, fmt.Errorf("no hay un turno abierto")
		}
		return Turn{}, fmt.Errorf("get active turn: %w", err)
	}
	return turn, nil
}

// GetTurnByID retrieves a specific turn by its ID.
func (l *LocalDB) GetTurnByID(turnID int64) (Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	return l.getTurnByIDInternal(ctx, nil, turnID)
}

// GetTurnsByDate returns all turns opened on a given date (YYYY-MM-DD).
func (l *LocalDB) GetTurnsByDate(date string) ([]Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT id, terminal_id, branch_id, user_id, user_name, opened_at, closed_at,
		        initial_fund, declared_cash, declared_card, system_cash, system_card,
		        difference, total_sales, total_refunds, sales_count, status, notes
		 FROM turnos WHERE DATE(opened_at) = ?
		 ORDER BY opened_at DESC`,
		date,
	)
	if err != nil {
		return nil, fmt.Errorf("get turns by date: %w", err)
	}
	defer rows.Close()

	return scanTurns(rows)
}

// AddTurnPayment records an additional payment entry for audit within a turn.
func (l *LocalDB) AddTurnPayment(turnID int64, method string, amount float64, reference string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT INTO turn_payments (turn_id, method, amount, reference)
		 VALUES (?, ?, ?, ?)`,
		turnID, method, amount, reference,
	)
	if err != nil {
		return fmt.Errorf("add turn payment: %w", err)
	}
	return nil
}

// GetTurnSales returns all sales recorded during a turn's time window.
func (l *LocalDB) GetTurnSales(turnID int64) ([]Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	turn, err := l.GetTurnByID(turnID)
	if err != nil {
		return nil, err
	}

	var endTime time.Time
	if turn.ClosedAt != nil {
		endTime = *turn.ClosedAt
	} else {
		endTime = time.Now()
	}

	rows, err := l.db.QueryContext(ctx,
		`SELECT local_id, remote_id, terminal_id, timestamp, customer_rif, customer_name,
		        subtotal, tax, total, discount, status, fiscal_number, fiscal_serial, payment_method
		 FROM sales
		 WHERE terminal_id = ? AND timestamp >= ? AND timestamp <= ?
		 ORDER BY timestamp`,
		turn.TerminalID,
		turn.OpenedAt.UTC().Format("2006-01-02 15:04:05"),
		endTime.UTC().Format("2006-01-02 15:04:05"),
	)
	if err != nil {
		return nil, fmt.Errorf("get turn sales: %w", err)
	}
	defer rows.Close()

	return scanSales(rows)
}

// GetCurrentTurnID returns the ID of the currently open turn, or an error if none.
// Helper for recording sales with turn context.
func (l *LocalDB) GetCurrentTurnID() (int64, error) {
	turn, err := l.GetActiveTurn()
	if err != nil {
		return 0, err
	}
	return turn.ID, nil
}

// EnsureAutoOpenTurn opens a new turn if none is active. Call on POS startup.
// Returns the active turn's ID (existing or newly opened).
func (l *LocalDB) EnsureAutoOpenTurn(userID, userName string, initialFund float64) (int64, error) {
	turn, err := l.GetActiveTurn()
	if err != nil {
		// No active turn — open one
		return l.OpenTurn(userID, userName, initialFund)
	}
	return turn.ID, nil
}

// EnsureTurnosSchema creates the turnos and turn_payments tables if they don't exist.
// Called from db.go's createSchema().
func (l *LocalDB) EnsureTurnosSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS turnos (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			terminal_id TEXT,
			branch_id INTEGER DEFAULT 0,
			user_id TEXT,
			user_name TEXT,
			opened_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			closed_at DATETIME,
			initial_fund REAL DEFAULT 0,
			declared_cash REAL DEFAULT 0,
			declared_card REAL DEFAULT 0,
			system_cash REAL DEFAULT 0,
			system_card REAL DEFAULT 0,
			difference REAL DEFAULT 0,
			total_sales REAL DEFAULT 0,
			total_refunds REAL DEFAULT 0,
			sales_count INTEGER DEFAULT 0,
			status TEXT DEFAULT 'open',
			notes TEXT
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
			return fmt.Errorf("turnos schema exec failed: %w", err)
		}
	}
	return nil
}
