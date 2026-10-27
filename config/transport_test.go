package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNormalizeServerURL fija el criterio LAN vs internet: la caja tiene que
// poder escribir "192.168.1.10:8080" o "erp.miempresa.com" y que el binario
// decida bien el scheme sin que el técnico tenga que adivinarlo.
func TestNormalizeServerURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"192.168.1.10:8080", "http://192.168.1.10:8080"},
		{"http://192.168.1.10:8080", "http://192.168.1.10:8080"},
		{"http://192.168.1.10:8080/", "http://192.168.1.10:8080"},
		{"localhost:8080", "http://localhost:8080"},
		{"erp.miempresa.com", "https://erp.miempresa.com"},
		{"erp.miempresa.com:443", "https://erp.miempresa.com:443"},
		{"https://erp.miempresa.com", "https://erp.miempresa.com"},
		{"https://erp.miempresa.com:8443/erp", "https://erp.miempresa.com:8443/erp"},
		{"erp.miempresa.com:8080", "http://erp.miempresa.com:8080"},
		{"[::1]:8080", "http://[::1]:8080"},
	}
	for _, c := range cases {
		got, err := NormalizeServerURL(c.in)
		if err != nil {
			t.Fatalf("NormalizeServerURL(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("NormalizeServerURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	for _, bad := range []string{"", "   ", "ftp://host", "://sin-host"} {
		if _, err := NormalizeServerURL(bad); err == nil {
			t.Errorf("NormalizeServerURL(%q) debió fallar", bad)
		}
	}
}

// TestValidateTransport verifica que un http:// a internet se rechaza salvo
// declaración explícita, y que la LAN sigue funcionando sin certificados.
func TestValidateTransport(t *testing.T) {
	t.Setenv("POS_ALLOW_PLAINTEXT", "")
	t.Setenv("PLAIN_HTTP_LAN", "")

	lan := &Config{ServerURL: "http://192.168.1.10:8080"}
	if err := lan.ValidateTransport(); err != nil {
		t.Errorf("LAN por http no debería fallar: %v", err)
	}

	public := &Config{ServerURL: "http://erp.miempresa.com"}
	if err := public.ValidateTransport(); err == nil {
		t.Error("http:// a un host público debió rechazarse")
	}

	t.Setenv("POS_ALLOW_PLAINTEXT", "1")
	if err := public.ValidateTransport(); err != nil {
		t.Errorf("POS_ALLOW_PLAINTEXT=1 debería permitirlo: %v", err)
	}

	t.Setenv("POS_ALLOW_PLAINTEXT", "")
	t.Setenv("PLAIN_HTTP_LAN", "1")
	if err := public.ValidateTransport(); err != nil {
		t.Errorf("PLAIN_HTTP_LAN=1 (alias heredado) debería permitirlo: %v", err)
	}

	https := &Config{ServerURL: "https://erp.miempresa.com"}
	if err := https.ValidateTransport(); err != nil {
		t.Errorf("https no debería fallar: %v", err)
	}
}

// TestUpsertEnvFile comprueba que el .env no se reescribe entero: los
// comentarios y las claves ajenas al POS se conservan.
func TestUpsertEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	initial := "# comentario del técnico\nPOS_SERVER_URL=http://192.168.1.10:8080\nPOS_API_KEY=abc\nPOS_TENANT=vieja\n"
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := UpsertEnvFile(path, map[string]string{
		"POS_TENANT":      "nueva",
		"POS_TERMINAL_ID": "caja-prueba-01",
	}); err != nil {
		t.Fatal(err)
	}

	values, err := ParseEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if values["POS_TENANT"] != "nueva" {
		t.Errorf("POS_TENANT = %q, want nueva", values["POS_TENANT"])
	}
	if values["POS_TERMINAL_ID"] != "caja-prueba-01" {
		t.Errorf("POS_TERMINAL_ID = %q", values["POS_TERMINAL_ID"])
	}
	if values["POS_API_KEY"] != "abc" {
		t.Errorf("POS_API_KEY se perdió: %q", values["POS_API_KEY"])
	}

	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "# comentario del técnico") {
		t.Error("el comentario del .env se perdió")
	}
}

// TestEnsureIdentityPersists prueba el primer arranque: genera terminal, toma
// la empresa y deja ambas en el .env.
func TestEnsureIdentityPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("POS_API_KEY=abc\nPOS_SERVER_URL=http://192.168.1.10:8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{EnvFile: path}
	asked := false
	if err := cfg.EnsureIdentity(func(prompt, def string) string {
		asked = true
		return "miempresa"
	}); err != nil {
		t.Fatal(err)
	}
	if !asked {
		t.Error("no se preguntó la empresa en el primer arranque")
	}
	if cfg.Tenant != "miempresa" {
		t.Errorf("Tenant = %q, want miempresa", cfg.Tenant)
	}
	if cfg.TerminalID == "" {
		t.Error("no se generó TerminalID")
	}

	values, err := ParseEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if values["POS_TENANT"] != "miempresa" {
		t.Errorf("POS_TENANT persistido = %q", values["POS_TENANT"])
	}
	if values["POS_TERMINAL_ID"] != cfg.TerminalID {
		t.Errorf("POS_TERMINAL_ID persistido = %q, want %q", values["POS_TERMINAL_ID"], cfg.TerminalID)
	}
}
