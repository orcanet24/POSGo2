package sqlite2

import (
	"context"
	"time"
)

// POSProfile representa un perfil de usuario del POS.
type POSProfile struct {
	UserID       string `json:"user_id"`
	Username     string `json:"username"`
	PasswordHash string `json:"-"` // No exponer en JSON
	Fullname     string `json:"fullname"`
	Level        string `json:"level"` // cajero, supervisor, admin, master
	Barcode      string `json:"barcode"`
	IsActive    bool   `json:"is_active"`
}

// POSEvent representa un evento del POS (login, venta, devolución, etc.).
type POSEvent struct {
	ID            int64     `json:"id"`
	TerminalID    string    `json:"terminal_id"`
	UserID        string    `json:"user_id"`
	EventType     string    `json:"event_type"`
	EventData     string    `json:"event_data"`
	EventTime     time.Time `json:"event_time"`
	SupervisorID  string    `json:"supervisor_id"`
}

// SupervisorAuth representa una autorización de supervisor.
type SupervisorAuth struct {
	ID           int64     `json:"id"`
	EventID      int64     `json:"event_id"`
	SupervisorID string    `json:"supervisor_id"`
	AuthType     string    `json:"auth_type"`
	AuthTime     time.Time `json:"auth_time"`
	BarcodeUsed  string    `json:"barcode_used"`
}

// CreateProfile inserta un perfil de usuario POS.
func (l *LocalDB) CreateProfile(p POSProfile) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO pos_profiles (user_id, username, password_hash, fullname, level, barcode, is_active)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		p.UserID, p.Username, p.PasswordHash, p.Fullname, p.Level, p.Barcode, p.IsActive)
	return err
}

// GetProfileByUsername busca un perfil por username.
func (l *LocalDB) GetProfileByUsername(username string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var p POSProfile
	var isActive int
	err := l.db.QueryRowContext(ctx,
		`SELECT user_id, username, password_hash, fullname, level, barcode, is_active
		 FROM pos_profiles WHERE username = ? AND is_active = 1`,
		username).Scan(&p.UserID, &p.Username, &p.PasswordHash, &p.Fullname, &p.Level, &p.Barcode, &isActive)
	p.IsActive = isActive == 1
	return p, err
}

// GetProfileByBarcode busca un perfil por código de barras.
func (l *LocalDB) GetProfileByBarcode(barcode string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var p POSProfile
	var isActive int
	err := l.db.QueryRowContext(ctx,
		`SELECT user_id, username, password_hash, fullname, level, barcode, is_active
		 FROM pos_profiles WHERE barcode = ? AND is_active = 1`,
		barcode).Scan(&p.UserID, &p.Username, &p.PasswordHash, &p.Fullname, &p.Level, &p.Barcode, &isActive)
	p.IsActive = isActive == 1
	return p, err
}

// GetProfileByID busca un perfil por ID de usuario.
func (l *LocalDB) GetProfileByID(userID string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var p POSProfile
	var isActive int
	err := l.db.QueryRowContext(ctx,
		`SELECT user_id, username, password_hash, fullname, level, barcode, is_active
		 FROM pos_profiles WHERE user_id = ? AND is_active = 1`,
		userID).Scan(&p.UserID, &p.Username, &p.PasswordHash, &p.Fullname, &p.Level, &p.Barcode, &isActive)
	p.IsActive = isActive == 1
	return p, err
}

// GetSupervisors retorna todos los perfiles con nivel supervisor o superior.
func (l *LocalDB) GetSupervisors() ([]POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT user_id, username, password_hash, fullname, level, barcode, is_active
		 FROM pos_profiles WHERE level IN ('supervisor','admin','master') AND is_active = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var profiles []POSProfile
	for rows.Next() {
		var p POSProfile
		var isActive int
		if err := rows.Scan(&p.UserID, &p.Username, &p.PasswordHash, &p.Fullname, &p.Level, &p.Barcode, &isActive); err == nil {
			p.IsActive = isActive == 1
			profiles = append(profiles, p)
		}
	}
	return profiles, rows.Err()
}

// CreateEvent registra un evento POS.
func (l *LocalDB) CreateEvent(e POSEvent) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := l.db.ExecContext(ctx,
		`INSERT INTO pos_events (terminal_id, user_id, event_type, event_data, event_time, supervisor_id)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		e.TerminalID, e.UserID, e.EventType, e.EventData, e.EventTime, e.SupervisorID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetEventsByUser retorna eventos de un usuario.
func (l *LocalDB) GetEventsByUser(userID string, since time.Time) ([]POSEvent, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT id, terminal_id, user_id, event_type, event_data, event_time, supervisor_id
		 FROM pos_events WHERE user_id = ? AND event_time >= ? ORDER BY event_time DESC`,
		userID, since.Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []POSEvent
	for rows.Next() {
		var e POSEvent
		if err := rows.Scan(&e.ID, &e.TerminalID, &e.UserID, &e.EventType, &e.EventData, &e.EventTime, &e.SupervisorID); err == nil {
			events = append(events, e)
		}
	}
	return events, rows.Err()
}

// CreateSupervisorAuth registra una autorización de supervisor.
func (l *LocalDB) CreateSupervisorAuth(a SupervisorAuth) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := l.db.ExecContext(ctx,
		`INSERT INTO supervisor_auth (event_id, supervisor_id, auth_type, auth_time, barcode_used)
		 VALUES (?, ?, ?, ?, ?)`,
		a.EventID, a.SupervisorID, a.AuthType, a.AuthTime, a.BarcodeUsed)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ValidateProfileCredentials valida credenciales de un perfil POS.
func (l *LocalDB) ValidateProfileCredentials(username, passwordHash string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var p POSProfile
	var isActive int
	err := l.db.QueryRowContext(ctx,
		`SELECT user_id, username, password_hash, fullname, level, barcode, is_active
		 FROM pos_profiles WHERE username = ? AND password_hash = ? AND is_active = 1`,
		username, passwordHash).Scan(&p.UserID, &p.Username, &p.PasswordHash, &p.Fullname, &p.Level, &p.Barcode, &isActive)
	p.IsActive = isActive == 1
	return p, err
}

// DesactivateProfile desactiva un perfil.
func (l *LocalDB) DesactivateProfile(userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE pos_profiles SET is_active = 0 WHERE user_id = ?`, userID)
	return err
}
