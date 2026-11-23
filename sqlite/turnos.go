package sqlite2

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Turn represents a cash register shift (turno de caja).
//
// Se guarda completo en local, con VES, USD y tarjeta, porque la caja puede
// estar sin red todo el turno. El ERP recibe este mismo contenido al
// reconectar; nada se reconstruye en el servidor a partir de las ventas.
//
// DifferenceCard (F-13): el arqueo comparaba solo efectivo. La tarjeta
// declarada se cuadra ahora contra la tarjeta esperada y viaja al central.
type Turn struct {
	ID             int64      `json:"id"`
	LocalUUID      string     `json:"local_uuid"`
	TerminalID     string     `json:"terminal_id"`
	BranchID       int        `json:"branch_id"`
	UserID         string     `json:"user_id"`
	UserName       string     `json:"user_name"`
	SupervisorID   string     `json:"supervisor_id"`
	SupervisorName string     `json:"supervisor_name"`
	OpenedAt       time.Time  `json:"opened_at"`
	ClosedAt       *time.Time `json:"closed_at"`

	InitialFund    float64 `json:"initial_fund"`
	InitialFundUSD float64 `json:"initial_fund_usd"`

	DeclaredCash    float64 `json:"declared_cash"`
	DeclaredCashUSD float64 `json:"declared_cash_usd"`
	DeclaredCard    float64 `json:"declared_card"`

	// SystemCash/SystemCashUSD son el EFECTIVO ESPERADO en el cajón:
	// fondo inicial + importes APLICADOS en efectivo. No lo entregado.
	SystemCash    float64 `json:"system_cash"`
	SystemCashUSD float64 `json:"system_cash_usd"`
	SystemCard    float64 `json:"system_card"`

	Difference     float64 `json:"difference"`
	DifferenceUSD  float64 `json:"difference_usd"`
	DifferenceCard float64 `json:"difference_card"`

	TotalSales   float64 `json:"total_sales"`
	TotalRefunds float64 `json:"total_refunds"`
	SalesCount   int     `json:"sales_count"`

	Status      string `json:"status"`
	ClosureType string `json:"closure_type"`
	TillPurpose string `json:"till_purpose"`
	Notes       string `json:"notes"`

	// Estado de sincronización con ERPGo. Apertura y cierre se confirman por
	// separado: un turno puede haber subido su apertura y seguir abierto.
	OpenSynced    bool       `json:"open_synced"`
	CloseSynced   bool       `json:"close_synced"`
	RemoteID      string     `json:"remote_id"`
	SyncAttempts  int        `json:"sync_attempts"`
	LastSyncError string     `json:"last_sync_error"`
	NextAttempt   *time.Time `json:"next_attempt"`
}

// turnColumns es el orden exacto que espera scanTurn. Tenerlo en un solo sitio
// evita el clásico "scan argument count mismatch" al añadir una columna.
const turnColumns = `id, COALESCE(local_uuid,''), terminal_id, COALESCE(branch_id,0),
	COALESCE(user_id,''), COALESCE(user_name,''), COALESCE(supervisor_id,''), COALESCE(supervisor_name,''),
	opened_at, closed_at,
	COALESCE(initial_fund,0), COALESCE(initial_fund_usd,0),
	COALESCE(declared_cash,0), COALESCE(declared_cash_usd,0), COALESCE(declared_card,0),
	COALESCE(system_cash,0), COALESCE(system_cash_usd,0), COALESCE(system_card,0),
	COALESCE(difference,0), COALESCE(difference_usd,0), COALESCE(difference_card,0),
	COALESCE(total_sales,0), COALESCE(total_refunds,0), COALESCE(sales_count,0),
	COALESCE(status,'open'), COALESCE(closure_type,''), COALESCE(till_purpose,''), COALESCE(notes,''),
	COALESCE(open_synced,0), COALESCE(close_synced,0), COALESCE(remote_id,''),
	COALESCE(sync_attempts,0), COALESCE(last_sync_error,''), next_attempt`

type rowScanner interface {
	Scan(dest ...interface{}) error
}

func scanTurn(row rowScanner) (Turn, error) {
	var t Turn
	var closedAt, nextAttempt sql.NullTime
	var openSynced, closeSynced int

	err := row.Scan(
		&t.ID, &t.LocalUUID, &t.TerminalID, &t.BranchID,
		&t.UserID, &t.UserName, &t.SupervisorID, &t.SupervisorName,
		&t.OpenedAt, &closedAt,
		&t.InitialFund, &t.InitialFundUSD,
		&t.DeclaredCash, &t.DeclaredCashUSD, &t.DeclaredCard,
		&t.SystemCash, &t.SystemCashUSD, &t.SystemCard,
		&t.Difference, &t.DifferenceUSD, &t.DifferenceCard,
		&t.TotalSales, &t.TotalRefunds, &t.SalesCount,
		&t.Status, &t.ClosureType, &t.TillPurpose, &t.Notes,
		&openSynced, &closeSynced, &t.RemoteID,
		&t.SyncAttempts, &t.LastSyncError, &nextAttempt,
	)
	if err != nil {
		return t, err
	}
	if closedAt.Valid {
		t.ClosedAt = &closedAt.Time
	}
	if nextAttempt.Valid {
		t.NextAttempt = &nextAttempt.Time
	}
	t.OpenSynced = openSynced != 0
	t.CloseSynced = closeSynced != 0
	return t, nil
}

func scanTurns(rows *sql.Rows) ([]Turn, error) {
	var turns []Turn
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			return nil, fmt.Errorf("scan turn: %w", err)
		}
		turns = append(turns, t)
	}
	return turns, rows.Err()
}

// =============================================================================
// Internal helpers
// =============================================================================

func (l *LocalDB) getActiveTurnInternal(ctx context.Context) (Turn, error) {
	row := l.db.QueryRowContext(ctx,
		`SELECT `+turnColumns+` FROM turnos WHERE status = 'open' ORDER BY opened_at DESC LIMIT 1`)
	return scanTurn(row)
}

func (l *LocalDB) getTurnByIDInternal(ctx context.Context, tx *sql.Tx, turnID int64) (Turn, error) {
	query := `SELECT ` + turnColumns + ` FROM turnos WHERE id = ?`
	var row *sql.Row
	if tx != nil {
		row = tx.QueryRowContext(ctx, query, turnID)
	} else {
		row = l.db.QueryRowContext(ctx, query, turnID)
	}
	t, err := scanTurn(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return Turn{}, fmt.Errorf("turno no encontrado: %d", turnID)
		}
		return Turn{}, fmt.Errorf("get turn by id: %w", err)
	}
	return t, nil
}

// calculateTurnTotals computes the expected drawer contents and sales totals.
//
// Dos reglas que la auditoría encontró rotas:
//
//  1. El efectivo esperado incluye el FONDO INICIAL: si el cajón abrió con
//     1.000 Bs y vendió 500 en efectivo, al cerrar debe haber 1.500, no 500.
//
//  2. Se suma el importe APLICADO (sale_payments.amount), no lo entregado
//     (F-13). Antes amount guardaba lo entregado, así que cada venta con
//     vuelto marcaba un sobrante falso en el arqueo. change_amount queda
//     registrado aparte para que el cuadre sea auditable.
//
//     Legacy: las ventas anteriores a esta reparación tienen en amount lo
//     entregado (no existe el aplicado); se suman igual y se dejan como
//     están: reescribir dinero histórico sin prueba es peor que el sesgo
//     conocido.
func (l *LocalDB) calculateTurnTotals(ctx context.Context, tx *sql.Tx, turn Turn) (
	systemCash, systemCashUSD, systemCard, totalSales, totalRefunds float64, salesCount int, err error,
) {
	openedAtStr := turn.OpenedAt.UTC().Format(time.RFC3339)

	// POR QUÉ strftime('%s', ...) y no comparación directa de strings:
	// desde la reparación, timestamp se escribe en ISO CON offset y las filas
	// heredadas están en "YYYY-MM-DD HH:MM:SS" (UTC). Comparar los dos
	// layouts lexicográficamente da resultados sin sentido; convertido a
	// epoch, ambos se entienden y la ventana del turno es correcta.
	row := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total), 0), COALESCE(COUNT(*), 0)
		 FROM sales
		 WHERE terminal_id = ?
		   AND (turn_id = ? OR (COALESCE(turn_id, 0) = 0 AND strftime('%s', timestamp) >= strftime('%s', ?)))
		   AND status != 'cancelled'`,
		turn.TerminalID, turn.ID, openedAtStr,
	)
	if err = row.Scan(&totalSales, &salesCount); err != nil {
		return systemCash, 0, 0, 0, 0, 0, fmt.Errorf("query total sales: %w", err)
	}

	row = tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total), 0)
		 FROM sales
		 WHERE terminal_id = ?
		   AND (turn_id = ? OR (COALESCE(turn_id, 0) = 0 AND strftime('%s', timestamp) >= strftime('%s', ?)))
		   AND status = 'cancelled'`,
		turn.TerminalID, turn.ID, openedAtStr,
	)
	if err = row.Scan(&totalRefunds); err != nil {
		return systemCash, 0, 0, 0, 0, 0, fmt.Errorf("query refunds: %w", err)
	}

	rows, qErr := tx.QueryContext(ctx,
		`SELECT LOWER(COALESCE(sp.method,'cash')), COALESCE(SUM(sp.amount), 0), COALESCE(SUM(sp.change_amount), 0)
		 FROM sale_payments sp
		 JOIN sales s ON sp.sale_local_id = s.local_id
		 WHERE s.terminal_id = ?
		   AND (s.turn_id = ? OR (COALESCE(s.turn_id, 0) = 0 AND strftime('%s', s.timestamp) >= strftime('%s', ?)))
		   AND s.status != 'cancelled'
		 GROUP BY LOWER(COALESCE(sp.method,'cash'))`,
		turn.TerminalID, turn.ID, openedAtStr,
	)
	if qErr != nil {
		return systemCash, 0, 0, 0, 0, 0, fmt.Errorf("query payments: %w", qErr)
	}
	defer rows.Close()

	for rows.Next() {
		var method, change float64
		var m string
		if err = rows.Scan(&m, &method, &change); err != nil {
			return systemCash, 0, 0, 0, 0, 0, fmt.Errorf("scan payment: %w", err)
		}
		switch normalizePaymentMethod(m) {
		case "cash_usd":
			systemCashUSD += method
		case "card":
			systemCard += method
		default: // cash, transfer, mobile, otros → efectivo VES
			systemCash += method
		}
	}
	if err = rows.Err(); err != nil {
		return systemCash, 0, 0, 0, 0, 0, err
	}

	systemCash += turn.InitialFund
	systemCashUSD += turn.InitialFundUSD
	return
}

// normalizePaymentMethod reduce las variantes que usan las cajas.
func normalizePaymentMethod(method string) string {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "cash_usd", "efectivo_usd", "usd", "divisa", "cash-usd":
		return "cash_usd"
	case "card", "tarjeta", "debito", "credito", "tdd", "tcc":
		return "card"
	default:
		return "cash"
	}
}

// =============================================================================
// Public API
// =============================================================================

// SetTerminalInfo stores the terminal ID and branch ID used when opening turns.
func (l *LocalDB) SetTerminalInfo(terminalID string, branchID int) {
	l.terminalID = terminalID
	l.branchID = branchID
}

// OpenTurn opens a new cash register shift with only the VES float.
// Kept for compatibility; the POS uses OpenTurnFull.
func (l *LocalDB) OpenTurn(userID, userName string, initialFund float64) (int64, error) {
	return l.OpenTurnFull(userID, userName, "", "", "nuevo", initialFund, 0)
}

// OpenTurnFull abre un turno con fondo en VES y USD y supervisor opcional.
// Devuelve error si ya hay un turno abierto en esta caja.
//
// 100 % local: no consulta la red, así que abrir turno funciona con el ERP
// caído (F-11, punto 3).
func (l *LocalDB) OpenTurnFull(userID, userName, supervisorID, supervisorName, purpose string, initialFundVES, initialFundUSD float64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	existing, err := l.getActiveTurnInternal(ctx)
	if err == nil && existing.Status == "open" {
		return 0, fmt.Errorf("ya hay un turno abierto (ID: %d, usuario: %s)", existing.ID, existing.UserName)
	}
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("comprobando turno activo: %w", err)
	}

	terminalID, branchID, err := l.resolveTerminalInfo(ctx)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(purpose) == "" {
		purpose = "nuevo"
	}
	openedAt := time.Now()

	// Identidad estable del turno (F-14): ULID persistido en la fila. El
	// autoincrement no identifica nada fuera de esta base; si la caja se
	// restaura, el ERP verá turnos "nuevos" que ya existían.
	localUUID, err := NewULID()
	if err != nil {
		return 0, err
	}

	res, err := l.db.ExecContext(ctx,
		`INSERT INTO turnos
			(local_uuid, terminal_id, branch_id, user_id, user_name, supervisor_id, supervisor_name,
			 opened_at, initial_fund, initial_fund_usd, status, till_purpose, open_synced, close_synced)
		 VALUES (?,?,?,?,?,?,?,?,?,?, 'open', ?, 0, 0)`,
		localUUID, terminalID, branchID, userID, userName, supervisorID, supervisorName,
		openedAt.Format(time.RFC3339), initialFundVES, initialFundUSD, purpose,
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

// CloseTurn closes a shift with only VES declared. Kept for compatibility.
func (l *LocalDB) CloseTurn(turnID int64, declaredCash, declaredCard, declaredOther float64, notes string) error {
	_, err := l.CloseTurnFull(turnID, declaredCash, 0, declaredCard, "X", "", "", notes)
	return err
}

// CloseTurnFull cierra un turno y devuelve el turno cerrado completo (lo que
// necesita el payload de sincronización).
//
// Diferencia de tarjeta (F-13): se calcula declared_card - system_card y se
// persiste. Sin esto el arqueo nunca veía la tarjeta.
func (l *LocalDB) CloseTurnFull(turnID int64, declaredVES, declaredUSD, declaredCard float64,
	closureType, supervisorID, supervisorName, notes string) (Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Turn{}, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	turn, err := l.getTurnByIDInternal(ctx, tx, turnID)
	if err != nil {
		return Turn{}, err
	}
	if turn.Status != "open" {
		return Turn{}, fmt.Errorf("el turno %d ya está cerrado", turnID)
	}

	systemCash, systemCashUSD, systemCard, totalSales, totalRefunds, salesCount, err :=
		l.calculateTurnTotals(ctx, tx, turn)
	if err != nil {
		return Turn{}, err
	}

	difference := declaredVES - systemCash
	differenceUSD := declaredUSD - systemCashUSD
	differenceCard := declaredCard - systemCard
	if strings.TrimSpace(closureType) == "" {
		closureType = "X"
	}
	closedAt := time.Now()

	_, err = tx.ExecContext(ctx,
		`UPDATE turnos SET
			closed_at = ?, declared_cash = ?, declared_cash_usd = ?, declared_card = ?,
			system_cash = ?, system_cash_usd = ?, system_card = ?,
			difference = ?, difference_usd = ?, difference_card = ?,
			total_sales = ?, total_refunds = ?, sales_count = ?,
			status = 'closed', closure_type = ?, supervisor_id = ?, supervisor_name = ?, notes = ?,
			next_attempt = NULL, last_sync_error = ''
		 WHERE id = ?`,
		closedAt.Format(time.RFC3339), declaredVES, declaredUSD, declaredCard,
		systemCash, systemCashUSD, systemCard,
		difference, differenceUSD, differenceCard,
		totalSales, totalRefunds, salesCount,
		closureType, supervisorID, supervisorName, notes, turnID,
	)
	if err != nil {
		return Turn{}, fmt.Errorf("close turn: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Turn{}, fmt.Errorf("commit close turn: %w", err)
	}
	return l.GetTurnByID(turnID)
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

// HasActiveTurn dice si hay turno abierto sin construir un error como flujo.
func (l *LocalDB) HasActiveTurn() bool {
	_, err := l.GetActiveTurn()
	return err == nil
}

// GetTurnByID retrieves a specific turn by its ID.
func (l *LocalDB) GetTurnByID(turnID int64) (Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()
	return l.getTurnByIDInternal(ctx, nil, turnID)
}

// GetTurnsByDate returns all turns opened on a given LOCAL date (YYYY-MM-DD).
// Misma definición de "día" que los reportes de venta (F-G).
func (l *LocalDB) GetTurnsByDate(date string) ([]Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT `+turnColumns+` FROM turnos WHERE strftime('%Y-%m-%d', opened_at, 'localtime') = ? ORDER BY opened_at DESC`,
		date,
	)
	if err != nil {
		return nil, fmt.Errorf("get turns by date: %w", err)
	}
	defer rows.Close()
	return scanTurns(rows)
}

// GetPendingTurns devuelve los turnos que aún deben subirse al ERP:
// los que no han confirmado apertura, o los cerrados que no confirmaron cierre.
// Respeta el backoff (next_attempt).
func (l *LocalDB) GetPendingTurns() ([]Turn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	rows, err := l.db.QueryContext(ctx,
		`SELECT `+turnColumns+` FROM turnos
		 WHERE (COALESCE(open_synced,0) = 0 OR (status = 'closed' AND COALESCE(close_synced,0) = 0))
		   AND (next_attempt IS NULL OR next_attempt <= ?)
		 ORDER BY opened_at`,
		now,
	)
	if err != nil {
		return nil, fmt.Errorf("get pending turns: %w", err)
	}
	defer rows.Close()
	return scanTurns(rows)
}

// CountPendingTurns cuenta los turnos pendientes (para la barra de estado).
func (l *LocalDB) CountPendingTurns() int {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	var n int
	_ = l.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM turnos
		 WHERE COALESCE(open_synced,0) = 0 OR (status = 'closed' AND COALESCE(close_synced,0) = 0)`,
	).Scan(&n)
	return n
}

// MarkTurnOpenSynced confirma la apertura en el ERP.
func (l *LocalDB) MarkTurnOpenSynced(turnID int64, remoteID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE turnos SET open_synced = 1, remote_id = ?, next_attempt = NULL, last_sync_error = ''
		 WHERE id = ?`, remoteID, turnID)
	if err != nil {
		return fmt.Errorf("mark turn open synced: %w", err)
	}
	return nil
}

// MarkTurnCloseSynced confirma el cierre en el ERP.
func (l *LocalDB) MarkTurnCloseSynced(turnID int64, remoteID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE turnos SET close_synced = 1, remote_id = ?, next_attempt = NULL, last_sync_error = ''
		 WHERE id = ?`, remoteID, turnID)
	if err != nil {
		return fmt.Errorf("mark turn close synced: %w", err)
	}
	return nil
}

// MarkTurnRetry programa el siguiente intento de subida con backoff.
func (l *LocalDB) MarkTurnRetry(turnID int64, attempts int, errMsg string, next time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE turnos SET sync_attempts = ?, last_sync_error = ?, next_attempt = ? WHERE id = ?`,
		attempts, errMsg, next.UTC().Format("2006-01-02 15:04:05"), turnID)
	if err != nil {
		return fmt.Errorf("mark turn retry: %w", err)
	}
	return nil
}

// AddTurnPayment records an additional payment entry for audit within a turn.
// La referencia va cifrada (E): puede llevar números de autorización.
func (l *LocalDB) AddTurnPayment(turnID int64, method string, amount float64, reference string) error {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	ref, err := l.seal(reference)
	if err != nil {
		return fmt.Errorf("cifrando referencia de pago de turno: %w", err)
	}
	_, err = l.db.ExecContext(ctx,
		`INSERT INTO turn_payments (turn_id, method, amount, reference) VALUES (?, ?, ?, ?)`,
		turnID, method, amount, ref,
	)
	if err != nil {
		return fmt.Errorf("add turn payment: %w", err)
	}
	return nil
}

// GetTurnSales returns all sales recorded during a turn.
// Prefiere el vínculo explícito turn_id; para ventas antiguas sin él, usa la
// ventana temporal del turno.
func (l *LocalDB) GetTurnSales(turnID int64) ([]Sale, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	turn, err := l.GetTurnByID(turnID)
	if err != nil {
		return nil, err
	}

	endTime := time.Now()
	if turn.ClosedAt != nil {
		endTime = *turn.ClosedAt
	}

	rows, err := l.db.QueryContext(ctx,
		`SELECT `+saleColumns+` FROM sales
		 WHERE (turn_id = ?) OR (COALESCE(turn_id,0) = 0 AND terminal_id = ?
		   AND strftime('%s', timestamp) >= strftime('%s', ?) AND strftime('%s', timestamp) <= strftime('%s', ?))
		 ORDER BY timestamp`,
		turnID, turn.TerminalID,
		turn.OpenedAt.UTC().Format(time.RFC3339),
		endTime.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return nil, fmt.Errorf("get turn sales: %w", err)
	}
	defer rows.Close()
	return scanSales(rows)
}

// ExpectedDrawer devuelve lo que debería haber en cajón/tarjeta del turno
// (fondo inicial + importes aplicados), sin cerrarlo. Lo usa la UI antes del
// arqueo y sirve de pista (placeholder), NUNCA de valor precargado: declarar
// por defecto lo que el sistema espera borra el sentido del cuadre (F-13).
func (l *LocalDB) ExpectedDrawer(turnID int64) (ves, usd, card float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), dbTimeout)
	defer cancel()

	tx, err := l.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	turn, err := l.getTurnByIDInternal(ctx, tx, turnID)
	if err != nil {
		return 0, 0, 0, err
	}
	ves, usd, card, _, _, _, err = l.calculateTurnTotals(ctx, tx, turn)
	return ves, usd, card, err
}

// GetCurrentTurnID returns the ID of the currently open turn, or an error if none.
func (l *LocalDB) GetCurrentTurnID() (int64, error) {
	turn, err := l.GetActiveTurn()
	if err != nil {
		return 0, err
	}
	return turn.ID, nil
}

// EnsureAutoOpenTurn opens a new turn if none is active. Call on POS startup.
func (l *LocalDB) EnsureAutoOpenTurn(userID, userName string, initialFund float64) (int64, error) {
	turn, err := l.GetActiveTurn()
	if err != nil {
		return l.OpenTurn(userID, userName, initialFund)
	}
	return turn.ID, nil
}

// EnsureTurnosSchema crea/actualiza las tablas de turnos. Open() ya lo hace;
// se mantiene por compatibilidad con cajas que la llamaban explícitamente.
func (l *LocalDB) EnsureTurnosSchema() error {
	_, err := l.db.Exec(`CREATE TABLE IF NOT EXISTS turnos (id INTEGER PRIMARY KEY AUTOINCREMENT)`)
	if err != nil {
		return fmt.Errorf("turnos schema exec failed: %w", err)
	}
	return l.ensureColumns("turnos", map[string]string{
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
	})
}
