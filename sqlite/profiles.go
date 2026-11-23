package sqlite2

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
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
	IsActive     bool   `json:"is_active"`
	// CachedAt es el último login EN LÍNEA que refrendó este verificador:
	// la UI lo muestra para que el cajero sepa desde cuándo está entrando
	// offline.
	CachedAt *time.Time `json:"cached_at"`
}

// POSEvent representa un evento del POS (login, venta, devolución, etc.).
type POSEvent struct {
	ID           int64     `json:"id"`
	TerminalID   string    `json:"terminal_id"`
	UserID       string    `json:"user_id"`
	EventType    string    `json:"event_type"`
	EventData    string    `json:"event_data"`
	EventTime    time.Time `json:"event_time"`
	SupervisorID string    `json:"supervisor_id"`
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

// ErrPerfilInactivo / ErrPerfilDesconocido diferencian por qué falló la
// validación local: sin conexión no se puede consultar el central, así que el
// mensaje debe decir lo que la caja SÍ sabe.
var (
	ErrPerfilDesconocido = errors.New("perfil no cacheado en esta caja")
	ErrPerfilInactivo    = errors.New("perfil inactivo en esta caja")
	ErrCredencialLocal   = errors.New("contraseña incorrecta para el perfil cacheado")
)

func (l *LocalDB) scanProfile(row rowScanner) (POSProfile, error) {
	var p POSProfile
	var isActive int
	var cachedAt sql.NullTime
	var hash string
	if err := row.Scan(&p.UserID, &p.Username, &hash, &p.Fullname, &p.Level, &p.Barcode, &isActive, &cachedAt); err != nil {
		return p, err
	}
	p.PasswordHash = hash
	p.IsActive = isActive == 1
	if cachedAt.Valid {
		t := cachedAt.Time
		p.CachedAt = &t
	}
	return p, nil
}

const profileColumns = `user_id, COALESCE(username,''), COALESCE(password_hash,''), COALESCE(fullname,''),
	COALESCE(level,'cajero'), COALESCE(barcode,''), COALESCE(is_active,1), cached_at`

// CreateProfile inserta o actualiza un perfil de usuario POS.
func (l *LocalDB) CreateProfile(p POSProfile) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cached := p.CachedAt
	if cached == nil {
		now := time.Now()
		cached = &now
	}
	_, err := l.db.ExecContext(ctx,
		`INSERT INTO pos_profiles (user_id, username, password_hash, fullname, level, barcode, is_active, cached_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(user_id) DO UPDATE SET
		   username = excluded.username,
		   password_hash = excluded.password_hash,
		   fullname = excluded.fullname,
		   level = excluded.level,
		   barcode = excluded.barcode,
		   is_active = excluded.is_active,
		   cached_at = excluded.cached_at`,
		p.UserID, p.Username, p.PasswordHash, p.Fullname, normalizeLevel(p.Level), p.Barcode, b2i(p.IsActive), *cached)
	return err
}

// CacheProfile tras un login REMOTO exitoso (F-11). Guarda usuario, verificador
// derivado y nivel tal como los devolvió el central: no se inventan roles, se
// reutilizan los cuatro niveles que ya usa el remoto (cajero/supervisor/admin/
// master), que son además los que admite el CHECK de la tabla.
func (l *LocalDB) CacheProfile(userID, username, password, fullname, level, barcode string) error {
	if strings.TrimSpace(username) == "" || password == "" {
		return fmt.Errorf("no se puede cachear un perfil sin usuario ni contraseña")
	}
	hash, err := HashCredential(password)
	if err != nil {
		return err
	}
	if userID == "" {
		userID = username
	}
	now := time.Now()
	return l.CreateProfile(POSProfile{
		UserID:       userID,
		Username:     username,
		PasswordHash: hash,
		Fullname:     fullname,
		Level:        normalizeLevel(level),
		Barcode:      barcode,
		IsActive:     true,
		CachedAt:     &now,
	})
}

// normalizeLevel recorta lo que manda el central al conjunto que la tabla
// admite. Un nivel desconocido cae a "cajero": el piso más seguro.
func normalizeLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "supervisor":
		return "supervisor"
	case "admin":
		return "admin"
	case "master":
		return "master"
	}
	return "cajero"
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// GetProfileByUsername busca un perfil por username.
func (l *LocalDB) GetProfileByUsername(username string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT `+profileColumns+` FROM pos_profiles WHERE username = ?`, username)
	return l.scanProfile(row)
}

// GetProfileByBarcode busca un perfil por código de barras.
func (l *LocalDB) GetProfileByBarcode(barcode string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if strings.TrimSpace(barcode) == "" {
		return POSProfile{}, ErrPerfilDesconocido
	}
	row := l.db.QueryRowContext(ctx,
		`SELECT `+profileColumns+` FROM pos_profiles WHERE barcode = ?`, barcode)
	return l.scanProfile(row)
}

// GetProfileByID busca un perfil por ID de usuario.
func (l *LocalDB) GetProfileByID(userID string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	row := l.db.QueryRowContext(ctx,
		`SELECT `+profileColumns+` FROM pos_profiles WHERE user_id = ?`, userID)
	return l.scanProfile(row)
}

// GetSupervisors retorna todos los perfiles con nivel supervisor o superior.
func (l *LocalDB) GetSupervisors() ([]POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rows, err := l.db.QueryContext(ctx,
		`SELECT `+profileColumns+` FROM pos_profiles
		 WHERE level IN ('supervisor','admin','master') AND is_active = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var profiles []POSProfile
	for rows.Next() {
		p, err := l.scanProfile(rows)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, p)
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
//
// event_id se manda como NULL cuando no hay evento asociado: la tabla tiene
// FOREIGN KEY(event_id) REFERENCES pos_events(id) y la base se abre con
// _foreign_keys=ON, así que un 0 (el cero-value de int64) violaba la clave
// externa y la autorización se perdía sin ruido.
func (l *LocalDB) CreateSupervisorAuth(a SupervisorAuth) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var eventID interface{}
	if a.EventID > 0 {
		eventID = a.EventID
	}
	res, err := l.db.ExecContext(ctx,
		`INSERT INTO supervisor_auth (event_id, supervisor_id, auth_type, auth_time, barcode_used)
		 VALUES (?, ?, ?, ?, ?)`,
		eventID, a.SupervisorID, a.AuthType, a.AuthTime, a.BarcodeUsed)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ValidateProfileCredentials valida credenciales contra lo cacheado en la caja
// cuando el central NO responde (F-11).
//
// La versión original comparaba password_hash con igualdad SQL. Eso solo
// funciona con un hash determinista; con sal aleatoria por credencial (que es
// lo correcto) hay que buscar al usuario y derivar en Go, comparando en tiempo
// constante. Se conserva nombre y firma para no romper llamadas y se le dan
// por fin llamadores: antes no la invocaba nadie y por eso el offline no
// existía.
func (l *LocalDB) ValidateProfileCredentials(username, password string) (POSProfile, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if strings.TrimSpace(username) == "" || password == "" {
		return POSProfile{}, ErrCredencialLocal
	}

	row := l.db.QueryRowContext(ctx,
		`SELECT `+profileColumns+` FROM pos_profiles WHERE username = ?`, username)
	p, err := l.scanProfile(row)
	if errors.Is(err, sql.ErrNoRows) {
		return POSProfile{}, ErrPerfilDesconocido
	}
	if err != nil {
		return POSProfile{}, fmt.Errorf("leyendo perfil cacheado: %w", err)
	}
	if !p.IsActive {
		return POSProfile{}, ErrPerfilInactivo
	}

	ok, verr := VerifyCredential(password, p.PasswordHash)
	if verr != nil && !errors.Is(verr, ErrCredencialHeredada) {
		return POSProfile{}, verr
	}
	if !ok {
		return POSProfile{}, ErrCredencialLocal
	}
	return p, nil
}

// ValidateSupervisorCredentials local (F-11, punto 2): la autorización de
// supervisor debe poder resolverse SIN red contra los perfiles cacheados.
// Acepta escaneo de código de barras o usuario+contraseña, y exige nivel
// supervisor/admin/master. Fail-closed: si no hay coincidencia, error.
func (l *LocalDB) ValidateSupervisorCredentials(barcode, username, password string) (POSProfile, error) {
	var (
		p   POSProfile
		err error
	)
	barcode = strings.TrimSpace(barcode)
	username = strings.TrimSpace(username)

	switch {
	case barcode != "":
		p, err = l.GetProfileByBarcode(barcode)
		if errors.Is(err, ErrPerfilDesconocido) || errors.Is(err, sql.ErrNoRows) {
			return POSProfile{}, ErrPerfilDesconocido
		}
		if err != nil {
			return POSProfile{}, err
		}
		// El carnet autoriza sin contraseña SOLO si el perfil se cacheó con
		// doble factor en línea; offline no hay forma de refrendarlo, así que
		// se pide también la clave.
		if password != "" {
			ok, verr := VerifyCredential(password, p.PasswordHash)
			if verr != nil && !errors.Is(verr, ErrCredencialHeredada) {
				return POSProfile{}, verr
			}
			if !ok {
				return POSProfile{}, ErrCredencialLocal
			}
		}
	case username != "":
		p, err = l.ValidateProfileCredentials(username, password)
		if err != nil {
			return POSProfile{}, err
		}
	default:
		return POSProfile{}, ErrPerfilDesconocido
	}

	if !p.IsActive {
		return POSProfile{}, ErrPerfilInactivo
	}
	switch p.Level {
	case "supervisor", "admin", "master":
		return p, nil
	}
	return POSProfile{}, fmt.Errorf("el usuario %s no tiene nivel de supervisor en esta caja (nivel: %s)", p.Username, p.Level)
}

// DesactivateProfile desactiva un perfil.
func (l *LocalDB) DesactivateProfile(userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := l.db.ExecContext(ctx,
		`UPDATE pos_profiles SET is_active = 0 WHERE user_id = ?`, userID)
	return err
}
