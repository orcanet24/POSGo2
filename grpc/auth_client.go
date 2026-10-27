package grpc2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// AuthClient maneja la autenticación del POS contra el central.
type AuthClient struct {
	serverURL  string
	apiKey     string
	terminalID string
	token      string
	expiresAt  time.Time
	userID     string
	username   string
	fullname   string
	level      string
	branchID   int
	branchName string
}

// NewAuthClient crea una nueva instancia del cliente de autenticación.
func NewAuthClient(serverURL, apiKey, terminalID string) *AuthClient {
	return &AuthClient{
		serverURL:  serverURL,
		apiKey:     apiKey,
		terminalID: terminalID,
	}
}

// Login autentica un usuario contra el central.
func (a *AuthClient) Login(username, password string) error {
	reqBody, _ := json.Marshal(map[string]string{
		"username":    username,
		"password":    password,
		"api_key":     a.apiKey,
		"terminal_id": a.terminalID,
	})

	resp, err := http.Post(
		fmt.Sprintf("%s/api/pos/auth/login", a.serverURL),
		"application/json",
		bytes.NewBuffer(reqBody),
	)
	if err != nil {
		return fmt.Errorf("error conectando al servidor: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == 401 {
		return fmt.Errorf("credenciales inválidas")
	}
	if resp.StatusCode == 403 {
		return fmt.Errorf("sin permisos para POS")
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("error del servidor (HTTP %d)", resp.StatusCode)
	}

	var result struct {
		Token      string `json:"token"`
		ExpiresAt  string `json:"expires_at"`
		UserID     string `json:"user_id"`
		Username   string `json:"username"`
		Fullname   string `json:"fullname"`
		Level      string `json:"level"`
		BranchID   int    `json:"branch_id"`
		BranchName string `json:"branch_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("error decodificando respuesta: %w", err)
	}

	a.token = result.Token
	a.userID = result.UserID
	a.username = result.Username
	a.fullname = result.Fullname
	a.level = result.Level
	a.branchID = result.BranchID
	a.branchName = result.BranchName
	a.expiresAt, _ = time.Parse(time.RFC3339, result.ExpiresAt)

	return nil
}

// Logout cierra la sesión en el central.
func (a *AuthClient) Logout() error {
	if a.token == "" {
		return nil
	}

	req, _ := http.NewRequest("POST",
		fmt.Sprintf("%s/api/pos/auth/logout", a.serverURL), nil)
	req.Header.Set("X-POS-Token", a.token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()

	a.token = ""
	return nil
}

// ValidateToken valida el token actual contra el central.
func (a *AuthClient) ValidateToken() error {
	if a.token == "" {
		return fmt.Errorf("no hay token")
	}

	req, _ := http.NewRequest("GET",
		fmt.Sprintf("%s/api/pos/auth/validate", a.serverURL), nil)
	req.Header.Set("X-POS-Token", a.token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("error validando token: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("token inválido")
	}

	return nil
}

// AutorizaSupervisor solicita autorización de supervisor para devoluciones.
// El endpoint acepta barcode, username, password, auth_type y reason.
func (a *AuthClient) AutorizaSupervisor(barcode, username, password, authType, reason string) (map[string]interface{}, error) {
	reqBody, _ := json.Marshal(map[string]interface{}{
		"barcode":    barcode,
		"username":   username,
		"password":   password,
		"auth_type":  authType,
		"reason":     reason,
	})

	resp, err := http.Post(
		fmt.Sprintf("%s/api/pos/auth/supervisor", a.serverURL),
		"application/json",
		bytes.NewBuffer(reqBody),
	)
	if err != nil {
		return nil, fmt.Errorf("error solicitando autorización: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("autorización denegada (HTTP %d)", resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("error decodificando respuesta: %w", err)
	}

	return result, nil
}

// GetToken retorna el token actual.
func (a *AuthClient) GetToken() string {
	return a.token
}

// IsAuthenticated retorna true si hay un token válido.
func (a *AuthClient) IsAuthenticated() bool {
	return a.token != "" && time.Now().Before(a.expiresAt)
}

// GetUserInfo retorna la información del usuario autenticado.
func (a *AuthClient) GetUserInfo() map[string]interface{} {
	return map[string]interface{}{
		"user_id":     a.userID,
		"username":    a.username,
		"fullname":    a.fullname,
		"level":       a.level,
		"branch_id":   a.branchID,
		"branch_name": a.branchName,
	}
}
