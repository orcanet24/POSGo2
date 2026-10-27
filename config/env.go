package config

// env.go — carga y escritura del .env de la estación.
//
// POR QUÉ UN .env Y NO SOLO config.json.
//
// El técnico que instala la caja necesita UN archivo que pueda editar con el
// Bloc de notas y que sobreviva a actualizaciones del binario. El .env es ese
// archivo: empresa (tenant), API key, URL del servidor, terminal y TLS viven
// ahí. config.json queda como compatibilidad; el .env manda.
//
// El .env NO se sobreescribe entero: se actualizan solo las claves que el POS
// necesita persistir (empresa elegida en el primer arranque, terminal generado,
// sucursal aprendida del servidor). Los comentarios y el resto de claves del
// operador se conservan.

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// ResolveEnvPath devuelve el .env que debe usar la estación.
//
// Orden:
//  1. POS_ENV_FILE (ruta explícita; útil para pruebas y servicios).
//  2. .env junto al ejecutable (lo normal en una instalación de caja).
//  3. .env en el directorio de trabajo.
func ResolveEnvPath() string {
	if v := strings.TrimSpace(os.Getenv("POS_ENV_FILE")); v != "" {
		return v
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), ".env")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		// Si no existe todavía, se creará junto al binario salvo que el
		// directorio de trabajo ya tenga uno.
		if cwd, err := os.Getwd(); err == nil {
			if _, err := os.Stat(filepath.Join(cwd, ".env")); err == nil {
				return filepath.Join(cwd, ".env")
			}
		}
		return candidate
	}
	return ".env"
}

// ParseEnvFile lee un .env sin interpretar nada raro: KEY=VALUE, # comentarios,
// comillas simples o dobles opcionales.
func ParseEnvFile(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		val = strings.TrimSpace(val)
		val = stripInlineComment(val)
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		out[key] = val
	}
	return out, scanner.Err()
}

// stripInlineComment quita " # comentario" solo cuando el valor no está entre
// comillas. Un valor como "clave#1" (sin espacio antes de #) se respeta.
func stripInlineComment(v string) string {
	if len(v) > 0 && (v[0] == '"' || v[0] == '\'') {
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		return strings.TrimSpace(v[:i])
	}
	return v
}

// LoadDotEnv carga el .env en el entorno del proceso SIN pisar variables que ya
// vengan puestas (un servicio o un operador con `set POS_SERVER_URL=...` manda).
func LoadDotEnv(path string) error {
	values, err := ParseEnvFile(path)
	if err != nil {
		return err
	}
	for k, v := range values {
		if _, exists := os.LookupEnv(k); exists {
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			return fmt.Errorf("setenv %s: %w", k, err)
		}
	}
	return nil
}

// UpsertEnvFile actualiza/agrega claves conservando comentarios y el orden.
// Escribe a un temporal y renombra para no dejar un .env a medias si el proceso
// muere a mitad.
func UpsertEnvFile(path string, values map[string]string) error {
	if len(values) == 0 {
		return nil
	}

	lines := []string{}
	if data, err := os.ReadFile(path); err == nil {
		lines = strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	} else if !os.IsNotExist(err) {
		return err
	}

	pending := make(map[string]string, len(values))
	for k, v := range values {
		pending[k] = v
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		body := trimmed
		if strings.HasPrefix(body, "export ") {
			body = strings.TrimSpace(strings.TrimPrefix(body, "export "))
		}
		key, _, ok := strings.Cut(body, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if v, want := pending[key]; want {
			lines[i] = key + "=" + v
			delete(pending, key)
		}
	}

	for k, v := range pending {
		lines = append(lines, k+"="+v)
	}

	content := strings.Join(lines, "\n")
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// GenerateTerminalID crea un identificador estable y único por estación.
//
// No se usa un contador ("caja-01") porque dos tiendas que instalan el POS sin
// coordinarse chocarían y el ERP mezclaría sus ventas. Se deriva del nombre de
// máquina + identificadores de red + un aleatorio de respaldo, y se recorta a
// un tamaño que cabe en las columnas del ERP.
func GenerateTerminalID() string {
	host, _ := os.Hostname()
	host = sanitizeID(host)
	if host == "" {
		host = "pos"
	}
	if len(host) > 18 {
		host = host[:18]
	}

	var material strings.Builder
	material.WriteString(host)
	material.WriteString("|")
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			material.WriteString(iface.HardwareAddr.String())
			material.WriteString(";")
		}
	}
	// Aleatorio: si clonaron una imagen de disco, el hash de hardware sería el
	// mismo en dos cajas. Esto las separa desde el primer arranque.
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		random = []byte(fmt.Sprintf("%d", os.Getpid()))
	}
	material.Write(random)

	sum := sha256.Sum256([]byte(material.String()))
	id := "caja-" + host + "-" + hex.EncodeToString(sum[:4])
	if len(id) > 40 {
		id = id[:40]
	}
	return id
}

func sanitizeID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
