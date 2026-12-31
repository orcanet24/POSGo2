package grpc2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPClientPingEnviaAPIKeyYTerminal(t *testing.T) {
	var gotKey, gotTerminal, gotTenant string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pos/ping" {
			t.Errorf("ruta inesperada: %s", r.URL.Path)
		}
		gotKey = r.Header.Get("X-API-Key")
		gotTerminal = r.Header.Get("X-Terminal-ID")
		gotTenant = r.Header.Get("X-POS-Tenant")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PingInfo{
			Success:    true,
			APIVersion: 1,
			Tenant:     "default",
			BranchID:   3,
			BranchName: "Casa central",
			TerminalID: gotTerminal,
		})
	}))
	defer srv.Close()

	client, err := NewHTTPClient(Options{
		BaseURL:    srv.URL,
		APIKey:     "erpgo-clave-de-prueba",
		Tenant:     "default",
		TerminalID: "caja-01",
		Timeout:    5 * time.Second,
		TLSConfig:  nil,
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	defer client.Close()

	info, err := client.Ping()
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if !info.Success || info.TerminalID != "caja-01" || info.BranchID != 3 {
		t.Errorf("respuesta inesperada de ping: %+v", info)
	}
	if gotKey != "erpgo-clave-de-prueba" {
		t.Errorf("X-API-Key enviada %q", gotKey)
	}
	if gotTerminal != "caja-01" {
		t.Errorf("X-Terminal-ID enviado %q", gotTerminal)
	}
	if gotTenant != "default" {
		t.Errorf("X-POS-Tenant enviado %q", gotTenant)
	}
}

func TestNewHTTPClientExigeAPIKeyYTerminal(t *testing.T) {
	casos := []struct {
		nombre string
		opts   Options
	}{
		{"sin url", Options{APIKey: "k", TerminalID: "t"}},
		{"sin key", Options{BaseURL: "http://127.0.0.1:1", APIKey: "  ", TerminalID: "t"}},
		{"sin terminal", Options{BaseURL: "http://127.0.0.1:1", APIKey: "k", TerminalID: ""}},
	}
	for _, c := range casos {
		if cli, err := NewHTTPClient(c.opts); err == nil {
			_ = cli.Close()
			t.Errorf("%s: esperaba error y devolvió cliente", c.nombre)
		}
	}
}

func TestAuthClientLoginEnviaAPIKeyYTerminal(t *testing.T) {
	var gotKey, gotTerminal, gotTenant string
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pos/auth/login" {
			t.Errorf("ruta inesperada: %s", r.URL.Path)
		}
		gotKey = r.Header.Get("X-API-Key")
		gotTerminal = r.Header.Get("X-Terminal-ID")
		gotTenant = r.Header.Get("X-POS-Tenant")
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body inválido: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       "tok-prueba",
			"expires_at":  "2030-01-01T00:00:00Z",
			"user_id":     7,
			"username":    "cajero",
			"fullname":    "Cajero de Prueba",
			"level":       "cajero",
			"branch_id":   3,
			"branch_name": "Casa central",
			"tenant":      "default",
		})
	}))
	defer srv.Close()

	auth := NewAuthClient(srv.URL, "erpgo-clave-de-prueba", "default", "caja-01")
	if err := auth.Login("cajero", "secreta"); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if gotKey != "erpgo-clave-de-prueba" {
		t.Errorf("X-API-Key enviada %q", gotKey)
	}
	if gotTerminal != "caja-01" {
		t.Errorf("X-Terminal-ID enviado %q", gotTerminal)
	}
	if gotTenant != "default" {
		t.Errorf("X-POS-Tenant enviado %q", gotTenant)
	}
	for campo, esperado := range map[string]string{
		"username":    "cajero",
		"password":    "secreta",
		"api_key":     "erpgo-clave-de-prueba",
		"terminal_id": "caja-01",
		"tenant":      "default",
	} {
		if body[campo] != esperado {
			t.Errorf("body[%q] = %q, esperaba %q", campo, body[campo], esperado)
		}
	}
	if auth.GetToken() != "tok-prueba" {
		t.Errorf("token guardado %q", auth.GetToken())
	}
	if got, _ := auth.GetUserInfo()["username"].(string); got != "cajero" {
		t.Errorf("usuario guardado %q", got)
	}
}
