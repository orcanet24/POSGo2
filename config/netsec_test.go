package config

import "testing"

func TestEsHostLocal(t *testing.T) {
	local := []string{
		"localhost", "LOCALHOST",
		"127.0.0.1", "127.0.0.53",
		"::1", "[::1]",
		"10.0.0.5", "10.255.255.255",
		"192.168.1.10", "192.168.0.1",
		"172.16.0.1", "172.31.255.254",
		"caja.local", "erpgo.local",
	}
	for _, h := range local {
		if !EsHostLocal(h) {
			t.Errorf("EsHostLocal(%q) = false, want true", h)
		}
	}

	publico := []string{
		"8.8.8.8", "1.1.1.1",
		"172.32.0.1",     // fuera del rango 172.16/12
		"192.169.0.1",    // no es 192.168
		"erpgo.com",      // dominio público
		"miempresa.com",  //
		"2001:4860::8888",// IPv6 público
	}
	for _, h := range publico {
		if EsHostLocal(h) {
			t.Errorf("EsHostLocal(%q) = true, want false", h)
		}
	}
}

func TestExigirTLS(t *testing.T) {
	casos := []struct {
		serverURL   string
		quiereTLS   bool
	}{
		{"http://192.168.1.10:8080", false}, // LAN, http ok
		{"192.168.1.10:8080", false},        // LAN sin scheme
		{"http://localhost:8080", false},
		{"http://127.0.0.1:8080", false},
		{"https://erpgo.com", true},         // público con https
		{"erpgo.com", true},                 // público sin scheme → exigir TLS
		{"http://8.8.8.8", true},            // público con http → exigir TLS (rechazo en cliente)
	}
	for _, c := range casos {
		got, err := ExigirTLS(c.serverURL)
		if err != nil {
			// Un host que no se pueda parsear es error; los de arriba deben parsear.
			t.Errorf("ExigirTLS(%q) devolvió error: %v", c.serverURL, err)
			continue
		}
		if got != c.quiereTLS {
			t.Errorf("ExigirTLS(%q) = %v, want %v", c.serverURL, got, c.quiereTLS)
		}
	}
}

func TestServerURLHostYScheme(t *testing.T) {
	if h := ServerURLHost("https://erpgo.com:8443"); h != "erpgo.com" {
		t.Errorf("ServerURLHost host = %q, want erpgo.com", h)
	}
	if h := ServerURLHost("192.168.1.5:9095"); h != "192.168.1.5" {
		t.Errorf("ServerURLHost sin scheme = %q, want 192.168.1.5", h)
	}
	if s := ServerURLScheme("https://x.com"); s != "https" {
		t.Errorf("ServerURLScheme = %q, want https", s)
	}
	if s := ServerURLScheme("192.168.1.5:9095"); s != "" {
		t.Errorf("ServerURLScheme sin scheme = %q, want vacío", s)
	}
}

func TestBuildTLSConfigMinVersion(t *testing.T) {
	cfg, err := BuildTLSConfig("", false)
	if err != nil {
		t.Fatalf("BuildTLSConfig: %v", err)
	}
	if cfg.MinVersion == 0 || cfg.MinVersion > 0x0303 { // TLS1.2 = 0x0303
		t.Errorf("MinVersion = %v, debe ser TLS1.2 o superior", cfg.MinVersion)
	}
	// CA inexistente debe dar error, no fallar en silencio.
	if _, err := BuildTLSConfig("/no/existe/ca.pem", false); err == nil {
		t.Error("BuildTLSConfig con CA inexistente no devolvió error")
	}
}
