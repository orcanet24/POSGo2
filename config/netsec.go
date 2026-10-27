package config

// netsec.go — criterio de red para el enlace POS↔ERPGo.
//
// El matiz: en la caja de la red local NO hace falta certificado (el POS y el
// ERPGo están detrás del mismo router; http://192.168.x.x es lo normal y no se
// necesita ni un certificado propio). Pero en cuanto la caja sale por internet
// —el ERPGo en el hosting, la caja en la tienda— el enlace lleva la API key,
// ventas y datos de clientes: ahí TLS es OBLIGATORIO, y un http:// en claro es
// una fuga. Este paquete decide, para un server_url dado, si basta http o se
// exige https, y construye el tls.Config del cliente.
//
// Reglas:
//   - Host de bucle o red privada (127.x, ::1, 10.x, 172.16-31.x, 192.168.x,
//     localhost) → se permite http:// sin certificado. Es la LAN.
//   - Cualquier otro host (público) → se EXIGE https://. Un http:// a un host
//     público se rechaza al construir el cliente: no se manda una API key en
//     claro por internet.
//   - Hostname que no resolvemos (no es IP literal ni localhost) → se trata
//     como público (se exige https). Prefiero pedir TLS de más a filtrar una
//     key de menos; quien tenga DNS interno puede usar la IP o el flag
//     POS_ALLOW_PLAINTEXT=1 para declarar explícitamente que es una LAN de
//     confianza (PLAIN_HTTP_LAN=1 se acepta como alias heredado).

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// EsHostLocal dice si un host (sin puerto) apunta a la máquina o a una red
// privada. Acepta IP literal, "localhost" y nombres que resuelvan a IP
// privada (estos últimos rara vez se resuelven aquí; ver nota del paquete).
func EsHostLocal(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" {
		return false
	}
	// Quitar corchetes de IPv6 literal ([::1]).
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")

	if h == "localhost" {
		return true
	}
	// Dominios .local (mDNS, típico de red de oficina/tienda).
	if strings.HasSuffix(h, ".local") {
		return true
	}

	ip := net.ParseIP(h)
	if ip == nil {
		// No es IP literal: no podemos saberlo sin DNS → tratar como público.
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// ServerURLHost extrae el host de un server_url (con o sin scheme, con o sin
// puerto). Devuelve "" si no se pudo parsear.
func ServerURLHost(serverURL string) string {
	s := strings.TrimSpace(serverURL)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		// Sin scheme: asumir autoridad directa (host o host:port).
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Hostname()
}

// ServerURLScheme devuelve el scheme declarado ("http", "https") o "" si el
// server_url no trae scheme explícito.
func ServerURLScheme(serverURL string) string {
	s := strings.TrimSpace(serverURL)
	if !strings.Contains(s, "://") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Scheme)
}

// ExigirTLS decide si este server_url requiere TLS.
//
//   - host local  → no requiere TLS; http permitido.
//   - host público→ requiere TLS; http se rechaza (error).
//   - POS_ALLOW_PLAINTEXT=1 → declara el operador que el destino es una LAN de
//     confianza y se permite http aunque no lo podamos detectar solos.
//     PLAIN_HTTP_LAN=1 se mantiene como alias de instalaciones anteriores.
func ExigirTLS(serverURL string) (requiereTLS bool, err error) {
	host := ServerURLHost(serverURL)
	if host == "" {
		return false, fmt.Errorf("server_url ilegible: %q", serverURL)
	}

	// Host de LAN/bucle detectado → no se exige TLS (http basta).
	if EsHostLocal(host) {
		return false, nil
	}

	// Host que no podemos reconocer como local (público o DNS interno).
	// Si el operador declara explícitamente que es una LAN de confianza, se
	// permite http. Si no, TLS obligatorio.
	if plaintextAllowed() {
		return false, nil
	}

	return true, nil
}

// plaintextAllowed centraliza el flag que permite http hacia un host que no
// podemos clasificar como LAN. Hay dos nombres históricos; ambos valen.
func plaintextAllowed() bool {
	if os.Getenv("POS_ALLOW_PLAINTEXT") == "1" {
		return true
	}
	return os.Getenv("PLAIN_HTTP_LAN") == "1"
}

// BuildTLSConfig construye el tls.Config del cliente HTTP.
//
//   - caCertFile (opcional): ruta a un PEM con la CA del servidor — permite
//     confiar en un certificado propio/auto-firmado del ERPGo sin bajar la
//     verificación. Es el "créate uno propio" del matiz, para quien lo quiera.
//   - insecureSkipVerify: SOLO tiene sentido en una LAN con auto-firmado; se
//     aplica aquí con MinVersion TLS1.2 igualmente.
func BuildTLSConfig(caCertFile string, insecureSkipVerify bool) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecureSkipVerify,
	}
	if caCertFile != "" {
		pem, err := os.ReadFile(caCertFile)
		if err != nil {
			return nil, fmt.Errorf("leyendo CA cert %s: %w", caCertFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA cert %s sin PEMs válidos", caCertFile)
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}
