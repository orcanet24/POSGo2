package grpc2

// auth_client.go — sesión del cajero contra ERPGo.
//
// Diferencias con la versión anterior:
//   - user_id se decodifica como número o texto (el ERP lo manda como entero;
//     el struct anterior usaba string y el login fallaba con
//     "cannot unmarshal number into Go struct field").
//   - Se envía X-POS-Tenant y el campo "tenant": sin él, el ERP busca el
//     usuario en la base equivocada y responde 401/403.
//   - /api/pos/auth/validate es POST, no GET.
//   - Usa el mismo TLS configurado que el resto de la sincronización.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AuthClient maneja la sesión del cajero contra el central.
//
// Puede estar en dos modos (F-11): remoto (token del ERP) o LOCAL (el token lo
// inventó la caja porque el central no respondió). Los dos sostienen la misma
// interfaz para el resto del terminal, pero el modo se expone en
// IsOffline() para que la UI y los eventos digan la verdad.
type AuthClient struct {
	mu         sync.RWMutex
	serverURL  string
	apiKey     string
	tenant     string
	terminalID string
	timeout    time.Duration
	httpClient *http.Client

	token      string
	expiresAt  time.Time
	userID     string
	username   string
	fullname   string
	level      string
	branchID   int
	branchName string
	// local es el modo offline: el token es de la caja, no del central.
	local bool
}

// NewAuthClient crea el cliente de autenticación.
func NewAuthClient(serverURL, apiKey, tenant, terminalID string) *AuthClient {
	return &AuthClient{
		serverURL:  strings.TrimRight(serverURL, "/"),
		apiKey:     apiKey,
		tenant:     tenant,
		terminalID: terminalID,
		timeout:    20 * time.Second,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        5,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     90 * time.Second,
				DialContext: (&net.Dialer{
					Timeout:   10 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			},
		},
	}
}

// SetTLSConfig reemplaza el transporte con el TLS de la estación (CA propia).
func (a *AuthClient) SetTLSConfig(cfg *tls.Config) {
	if cfg == nil {
		return
	}
	tr := a.httpClient.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = cfg
	a.httpClient.Transport = tr
}

// SetTenant actualiza la empresa usada en las cabeceras.
func (a *AuthClient) SetTenant(tenant string) {
	a.mu.Lock()
	a.tenant = tenant
	a.mu.Unlock()
}

// do ejecuta una petición con las cabeceras de la estación.
func (a *AuthClient) do(ctx context.Context, method, path string, payload interface{}, extraHeaders map[string]string) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	// El timeout lo aplica http.Client (a.timeout). No se deriva un context
	// con cancel porque la respuesta se devuelve al llamador y el cancel
	// quedaría sin ejecutar hasta que venciera el temporizador.
	req, err := http.NewRequestWithContext(ctx, method, apiURL(a.serverURL, path), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.apiKey != "" {
		req.Header.Set("X-API-Key", a.apiKey)
	}
	if a.terminalID != "" {
		req.Header.Set("X-Terminal-ID", a.terminalID)
	}
	a.mu.RLock()
	tenant := a.tenant
	a.mu.RUnlock()
	if tenant != "" {
		req.Header.Set("X-POS-Tenant", tenant)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, ErrTimeout
		}
		return nil, err
	}
	return resp, nil
}

// ErrServidorNoDisponible significa que el central NO RESPONDIÓ (red caída,
// timeout, DNS, 5xx): la credencial no se juzgó. Es la distinción que permite
// el login offline (F-11): con el servidor ausente se puede validar contra lo
// cacheado; con un 401 NO, porque allí el central sí dijo "esta clave está
// mal" y contradecirlo abriría la caja a una contraseña cambiada.
var ErrServidorNoDisponible = errors.New("el servidor ERPGo no respondió")

// EsFalloDeServidor clasifica el error de un intento de autenticación.
func EsFalloDeServidor(err error) bool {
	return errors.Is(err, ErrServidorNoDisponible) || errors.Is(err, ErrTimeout)
}

// Login autentica un usuario contra el central.
func (a *AuthClient) Login(username, password string) error {
	a.mu.RLock()
	tenant := a.tenant
	a.mu.RUnlock()

	payload := map[string]string{
		"username":    username,
		"password":    password,
		"api_key":     a.apiKey,
		"terminal_id": a.terminalID,
	}
	if tenant != "" {
		payload["tenant"] = tenant
	}

	resp, err := a.do(context.Background(), http.MethodPost, "/api/pos/auth/login", payload, nil)
	if err != nil {
		// Envoltorio con el centinela: el llamador necesita saber si pudo
		// juzgar la credencial o si simplemente no hay servidor.
		return fmt.Errorf("%w: %v", ErrServidorNoDisponible, err)
	}
	defer drainBody(resp.Body)

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return errors.New("credenciales inválidas")
	case http.StatusForbidden:
		return errors.New("sin permisos para el punto de venta")
	case http.StatusTooManyRequests:
		return errors.New("demasiados intentos; espere unos minutos")
	default:
		// 5xx y compañía: el central está caído, no nos está rechazando.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode >= 500 {
			return fmt.Errorf("%w (HTTP %d): %s", ErrServidorNoDisponible, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		return fmt.Errorf("error del servidor (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var result struct {
		Token      string          `json:"token"`
		ExpiresAt  string          `json:"expires_at"`
		UserID     json.RawMessage `json:"user_id"`
		Username   string          `json:"username"`
		Fullname   string          `json:"fullname"`
		FirstName  string          `json:"first_name"`
		LastName   string          `json:"last_name"`
		Level      string          `json:"level"`
		BranchID   int             `json:"branch_id"`
		BranchName string          `json:"branch_name"`
		Tenant     string          `json:"tenant"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("error decodificando respuesta: %w", err)
	}

	fullname := strings.TrimSpace(result.Fullname)
	if fullname == "" {
		fullname = strings.TrimSpace(result.FirstName + " " + result.LastName)
	}
	if fullname == "" {
		fullname = result.Username
	}

	a.mu.Lock()
	a.token = result.Token
	// Un login remoto exitente sale del modo local: si la caja estaba en
	// sesión offline y ahora el central respondió, la sesión pasa a remota.
	a.local = false
	a.userID = decodeJSONNumber(result.UserID)
	a.username = result.Username
	a.fullname = fullname
	a.level = result.Level
	a.branchID = result.BranchID
	a.branchName = result.BranchName
	if result.Tenant != "" {
		a.tenant = result.Tenant
	}
	if t, err := time.Parse(time.RFC3339, result.ExpiresAt); err == nil {
		a.expiresAt = t
	} else {
		a.expiresAt = time.Now().Add(12 * time.Hour)
	}
	a.mu.Unlock()

	return nil
}

// StartLocalSession abre una sesión LOCAL cuando el central no respondió y la
// credencial validó contra lo cacheado (F-11). El token es un opaco de la caja:
// no autoriza nada contra el ERP, solo contra los endpoints locales, y la UI
// lo muestra como sesión sin conexión.
func (a *AuthClient) StartLocalSession(userID, username, fullname, level string, ttl time.Duration) (string, error) {
	if username == "" {
		return "", errors.New("no hay usuario para la sesión local")
	}
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generando token local: %w", err)
	}
	token := "local-" + hex.EncodeToString(buf)

	a.mu.Lock()
	a.token = token
	a.local = true
	a.userID = userID
	a.username = username
	a.fullname = fullname
	a.level = level
	a.expiresAt = time.Now().Add(ttl)
	a.mu.Unlock()
	return token, nil
}

// IsOffline dice si la sesión vigente es local (el central no participó).
func (a *AuthClient) IsOffline() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.local && a.token != "" && time.Now().Before(a.expiresAt)
}

// Logout cierra la sesión en el central.
func (a *AuthClient) Logout() error {
	a.mu.RLock()
	token := a.token
	local := a.local
	a.mu.RUnlock()
	if token == "" {
		return nil
	}
	// Una sesión local no tiene nada que cerrar en el ERP: se borra aquí y
	// ya. Intentar la llamada solo generaría un error falso en el log.
	if local {
		a.mu.Lock()
		a.token = ""
		a.local = false
		a.mu.Unlock()
		return nil
	}

	resp, err := a.do(context.Background(), http.MethodPost, "/api/pos/auth/logout", nil,
		map[string]string{"X-POS-Token": token})
	if err != nil {
		return err
	}
	drainBody(resp.Body)

	a.mu.Lock()
	a.token = ""
	a.local = false
	a.mu.Unlock()
	return nil
}

// ValidateToken valida el token actual contra el central.
func (a *AuthClient) ValidateToken() error {
	a.mu.RLock()
	token := a.token
	local := a.local
	a.mu.RUnlock()
	if token == "" {
		return errors.New("no hay token")
	}
	if local {
		// Una sesión local no existe en el central: validarlo contra él daría
		// 401 y cerraría la caja. Se reporta como válida mientras no expire.
		return nil
	}

	resp, err := a.do(context.Background(), http.MethodPost, "/api/pos/auth/validate", nil,
		map[string]string{"X-POS-Token": token})
	if err != nil {
		return fmt.Errorf("error validando token: %w", err)
	}
	defer drainBody(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return errors.New("token inválido o expirado")
	}
	return nil
}

// AutorizaSupervisor solicita autorización de supervisor para devoluciones.
//
// Distingue "el central no respondió" (ErrServidorNoDisponible) de "el central
// dijo que no" (autorización denegada): el llamador offline solo puede usar lo
// cacheado en el primer caso (F-11, punto 2).
func (a *AuthClient) AutorizaSupervisor(barcode, username, password, authType, reason string) (map[string]interface{}, error) {
	payload := map[string]interface{}{
		"barcode":   barcode,
		"username":  username,
		"password":  password,
		"auth_type": authType,
		"reason":    reason,
	}
	a.mu.RLock()
	token := a.token
	a.mu.RUnlock()
	headers := map[string]string{}
	if token != "" {
		headers["X-POS-Token"] = token
	}

	resp, err := a.do(context.Background(), http.MethodPost, "/api/pos/auth/supervisor", payload, headers)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrServidorNoDisponible, err)
	}
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode >= 500 {
			return nil, fmt.Errorf("%w (HTTP %d): %s", ErrServidorNoDisponible, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		return nil, fmt.Errorf("autorización denegada (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("error decodificando respuesta: %w", err)
	}
	return result, nil
}

// GetToken retorna el token actual.
func (a *AuthClient) GetToken() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.token
}

// IsAuthenticated retorna true si hay un token vigente.
func (a *AuthClient) IsAuthenticated() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.token != "" && time.Now().Before(a.expiresAt)
}

// GetUserInfo retorna la información del usuario autenticado.
//
// "offline" va siempre: la UI necesita distinguir "sesión validada por el
// central" de "sesión local porque el central no respondió" (F-11).
func (a *AuthClient) GetUserInfo() map[string]interface{} {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return map[string]interface{}{
		"user_id":     a.userID,
		"username":    a.username,
		"fullname":    a.fullname,
		"level":       a.level,
		"branch_id":   a.branchID,
		"branch_name": a.branchName,
		"offline":     a.local,
	}
}
