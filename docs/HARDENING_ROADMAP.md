# ERPGo POS — Hoja de Ruta de Endurecimiento
## Cómo convertir los riesgos detectados en fortalezas del proyecto

> Fecha: 2026-10-29
> Alcance: los 5 hallazgos críticos del análisis del repositorio, con plan de
> remediación paso a paso, código de referencia y criterios de aceptación.

---

## Índice

1. [Riesgo A — API HTTP local sin autenticación](#riesgo-a)
2. [Riesgo B — Repositorio contaminado (binarios, BDs, secretos)](#riesgo-b)
3. [Riesgo C — Credenciales débiles expuestas en claro](#riesgo-c)
4. [Riesgo D — Baja cobertura de tests en áreas financieras](#riesgo-d)
5. [Riesgo E — Portabilidad de build (`replace` relativo, go.mod)](#riesgo-e)
6. [Orden de ejecución sugerido y Definition of Done global](#orden)

---

<a name="riesgo-a"></a>
## Riesgo A — La API HTTP local no exige sesión en endpoints de negocio

### Situación actual (verificada)

En `main.go` (~línea 232, `startUIServer`) se registran ~15 rutas:

```go
mux.HandleFunc("/api/auth/login", p.handleAuthLogin)      // ✔ abre sesión
mux.HandleFunc("/api/sale/create", p.handleSaleCreate)    // ✘ sin guarda
mux.HandleFunc("/api/shift/open",  p.handleShiftOpen)     // ✘ sin guarda
mux.HandleFunc("/api/config",      p.handleConfig)        // ✘ sin guarda
// ... igual para /api/printer/*, /api/sync/now, etc.
```

Solo `handleAuthSession` y `handleAuthLogout` consultan `p.auth.IsAuthenticated()`.
Cualquier proceso local (o página web visitada desde la caja, vía DNS rebinding /
CSRF simple POST) puede **registrar ventas falsas, abrir/cerrar turnos, expulsar
la gaveta o imprimir reportes Z** sin credenciales. El token que devuelve
`/api/auth/login` se entrega al navegador pero **ningún endpoint lo verifica**.

### Por qué es una oportunidad

Implementar una sesión local propia (no depender del token remoto) permite además:
trazar qué usuario hizo cada operación offline, bloquear el doble turno, y aplicar
niveles de permiso (`cajero / supervisor / admin / master`, que ya existen en
`pos_profiles.level`).

### Plan de remediación

**Paso 1 — Crear el paquete de sesión local** (`internal/session/session.go`):

```go
package session

import (
    "crypto/rand"
    "encoding/hex"
    "net/http"
    "sync"
    "time"
)

type Session struct {
    UserID   string
    Username string
    Level    string
    ExpireAt time.Time
}

type Store struct {
    mu       sync.RWMutex
    sessions map[string]*Session
}

func NewStore() *Store { return &Store{sessions: map[string]*Session{}} }

func (s *Store) Create(userID, username, level string, ttl time.Duration) (string, *Session) {
    b := make([]byte, 32)
    rand.Read(b) // token de 256 bits, nunca predecible
    id := hex.EncodeToString(b)
    s.mu.Lock()
    defer s.mu.Unlock()
    sess := &Session{userID, username, level, time.Now().Add(ttl)}
    s.sessions[id] = sess
    return id, sess
}

func (s *Store) Get(id string) (*Session, bool) {
    s.mu.RLock()
    defer s.mu.RUnlock()
    sess, ok := s.sessions[id]
    if !ok || time.Now().After(sess.ExpireAt) {
        return nil, false
    }
    return sess, true
}

func (s *Store) Delete(id string) {
    s.mu.Lock(); defer s.mu.Unlock(); delete(s.sessions, id)
}

// Middleware: rechaza 401 si no hay cookie de sesión válida.
func (s *Store) Require(next http.HandlerFunc, levels ...string) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        c, err := r.Cookie("pos_session")
        if err != nil {
            http.Error(w, `{"error":"no autenticado"}`, http.StatusUnauthorized)
            return
        }
        sess, ok := s.Get(c.Value)
        if !ok {
            http.SetCookie(w, &http.Cookie{Name: "pos_session", MaxAge: -1})
            http.Error(w, `{"error":"sesión expirada"}`, http.StatusUnauthorized)
            return
        }
        if len(levels) > 0 && !anyOf(sess.Level, levels) {
            http.Error(w, `{"error":"permiso insuficiente"}`, http.StatusForbidden)
            return
        }
        next(w, r)
    }
}
```

**Paso 2 — Emitir la cookie en login y limpiarla en logout** (`main.go`):

```go
// en handleAuthLogin, tras p.auth.Login(...) exitoso:
sid, sess := p.sessions.Create(userID, req.Username, level, 8*time.Hour)
http.SetCookie(w, &http.Cookie{
    Name: "pos_session", Value: sid,
    Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
    // Secure: true cuando la UI sirva por HTTPS (terminal dedicada)
})
// dejar de devolver el token en el JSON de respuesta:
writeJSON(w, map[string]interface{}{"status": "ok", "user": info, "tenant": p.config.Tenant})
```

> Nota: eliminar `"token": p.auth.GetToken()` de la respuesta de login. El token
> remoto no debe salir nunca del proceso; hoy queda expuesto en DevTools y en
> cualquier log del navegador.

**Paso 3 — Envolver todas las rutas de negocio** en `startUIServer`:

```go
requireCashier := p.sessions.Require
mux.HandleFunc("/api/sale/create",   requireCashier(p.handleSaleCreate))
mux.HandleFunc("/api/shift/open",    requireCashier(p.handleShiftOpen))
mux.HandleFunc("/api/shift/close",   requireCashier(p.handleShiftClose))
mux.HandleFunc("/api/sync/now",      requireCashier(p.handleSyncNow))
mux.HandleFunc("/api/config",        requireCashier(p.handleConfig, "admin", "master"))
mux.HandleFunc("/api/printer/z-report", requireCashier(p.handleZReport, "supervisor", "admin", "master"))
mux.HandleFunc("/api/printer/drawer",   requireCashier(p.handleDrawer))
```

**Paso 4 — Defensas complementarias del servidor local:**

- Validar encabezado `Origin`/`Host` en todas las mutaciones (mitiga DNS
  rebinding desde un navegador de la misma máquina).
- Añadir `X-Content-Type-Options: nosniff` y `Cache-Control: no-store` a las
  respuestas API (ya existe para la UI; extenderlo).
- Cambiar `jsonError` para que escriba siempre `Content-Type: application/json`.
- Opcional (defensa en profundidad): exigir un header `X-POS-Token` que la UI
  guarde en memoria (double-submit), además de la cookie.

### Criterios de aceptación

- [ ] `curl -X POST localhost:9090/api/sale/create -d '{}'` responde **401**.
- [ ] Login → cookie HttpOnly; logout → sesión invalidada en el servidor.
- [ ] Un cajero no puede abrir `/api/printer/z-report` (403).
- [ ] Test en `internal/session/session_test.go` que cubra expiración y niveles.

---

<a name="riesgo-b"></a>
## Riesgo B — Repositorio con archivos sensibles y binarios versionados

### Situación actual (verificada)

`git ls-files` muestra entre los tracked:

| Archivo | Problema |
|---|---|
| `config.json`, `config_centro.json`, `config_maracaibo.json` | Contienen `api_key` real en claro |
| `data/*.db`, `data_old_20261009_*/...`, `fresh.db` | Bases de datos con ventas, clientes (PII) y hashes |
| `data/e2e_terminal.key` | Clave de cifrado de campo |
| `*.exe` (5 binarios, ~106 MB) | Inflación del historial y riesgo de ejecutar binario desactualizado |
| `pos.log`, `.e2e/mysql-data/erpgo-mysqld.log` | Logs con posible información sensible |
| `BackUp/POSGo_20261021_R1.rar` | Copia completa empaquetada en el repo |
| `_nul` | Artefacto de redirección en Windows |

No existe `.gitignore`.

### Plan de remediación

**Paso 1 — Crear `.gitignore`** (en la raíz):

```gitignore
# Binarios
*.exe
*.dll
*.so
*.dylib
bin/

# Datos locales y bases de datos
data/
data_old_*/
*.db
*.db-shm
*.db-wal
fresh.db

# Configuración real (solo se versiona el .example)
config.json
config_*.json
.env
*.key

# Logs y artefactos
*.log
_nul
.e2e/
BackUp/

# Editor/OS
.vscode/
Thumbs.db
```

**Paso 2 — Desindexar sin borrar del disco:**

```bash
git rm --cached -r data data_old_20261009_110047 BackUp .e2e
git rm --cached *.exe *.db pos.log _nul config.json config_centro.json config_maracaibo.json
git rm --cached data/e2e_terminal.key
git add .gitignore
git commit -m "chore: excluir binarios, datos y secretos del control de versiones"
```

**Paso 3 — Purgar el historial** (obligatorio si el repo se compartió/clonó en
otras máquinas; el `git rm` del paso 2 NO borra los secretos de los commits
anteriores):

```bash
git filter-repo --invert-paths \
  --path-glob '*.exe' --path-glob 'data/*' --path-glob '*.db' \
  --path config.json --path config_centro.json --path config_maracaibo.json \
  --path data/e2e_terminal.key --path-glob '*.log' --path BackUp/POSGo_20261021_R1.rar
# luego: git push --force  (coordinar con todo el equipo; el repo queda reescrito)
```

**Paso 4 — Migrar configuración a `.env` + template.** El proyecto ya tiene
`config/env.go` con `SaveEnv()` y `GenerateEnvFile()`; aprovecharlos:

- Versionar solo `config.example.json` / `.env.example` con valores vacíos.
- Documentar en README que cada terminal genera su `.env` con `-setup`.

**Paso 5 — Proteger el futuro:** añadir pre-commit hook (p. ej. `gitleaks`):

```yaml
# .github/workflows/secret-scan.yml (si se usa GitHub) o hook local
- run: gitleaks detect --source . --verbose
```

### Criterios de aceptación

- [ ] `git ls-files | grep -E '\.(exe|db|log)$'` devuelve vacío.
- [ ] Ningún `api_key` literal aparece en `git log -p` tras el filtro.
- [ ] CI falla si se intenta commitear un secreto (gitleaks).
- [ ] Tamaño del clon fresco reducido (>90 % menos que hoy).

---

<a name="riesgo-c"></a>
## Riesgo C — Credenciales débiles y expuestas

### Situación actual (verificada)

- `config.json` trae `"api_key": "erpgo-pos-main-key-2026"` — débil, legible,
  compartida entre terminales y **commiteada**.
- `handleAuthLogin` delega toda la autenticación al servidor remoto
  (`p.auth.Login`) y **no aplica rate-limit ni bloqueo** local: se pueden
  lanzar intentos ilimitados contra la API central pasando por la caja.
- `pos_profiles.password_hash` existe en el esquema (`sqlite/db.go:171`) pero
  no se encontró uso de bcrypt/argon2 en el código local.

### Plan de remediación

**Paso 1 — Rotación inmediata de la API key comprometida** (es un incidente,
no una mejora): generar una clave fuerte por sucursal/terminal en ERPGo,
distribuirla solo por el asistente `-setup` hacia el `.env`, y revocar la
anterior en el servidor. Formato sugerido: 32 bytes aleatorios en base64url.

**Paso 2 — Almacenamiento seguro.** El proyecto ya dispone de
`config.ProtectSecret/UnprotectSecret` (usado por `sqlite/fieldcrypt.go`).
Usar el mismo mecanismo para `POS_API_KEY` en el `.env`:

```go
sealed, _ := config.ProtectSecret(apiKey)   // AES-256-GCM sellado al equipo
// guardar "POS_API_KEY=enc:<base64>" en .env; desencriptar al cargar
```

**Paso 3 — Rate-limit local de login** (mini-bloom/contador en memoria):

```go
type loginGuard struct {
    mu       sync.Mutex
    fails    map[string][]time.Time // clave: user@ip
}
const maxFails, window = 5, 15*time.Minute

func (g *loginGuard) Allow(key string) bool {
    g.mu.Lock(); defer g.mu.Unlock()
    now := time.Now()
    var recent []time.Time
    for _, t := range g.fails[key] { if now.Sub(t) < window { recent = append(recent, t) } }
    if len(recent) >= maxFails { return false }
    g.fails[key] = append(recent, now)
    return true
}
// En handleAuthLogin, antes de p.auth.Login:
if !p.loginGuard.Allow(req.Username) {
    jsonError(w, "demasiados intentos, espere 15 minutos", http.StatusTooManyRequests)
    return
}
// Solo registrar fallo cuando Login() devuelva error de credenciales.
```

Además registrar cada intento fallido como `POSEvent{EventType: "login_failed"}`
para auditoría (el evento `login` ya se registra).

**Paso 4 — Verificación local robusta para perfiles offline.** Si aún no existe,
implementar el flujo offline de `pos_profiles` con `golang.org/x/crypto/argon2`
(o bcrypt como mínimo), hash de 12+ rounds y comparación con
`subtle.ConstantTimeCompare`. Nunca almacenar contraseñas en claro ni MD5/SHA1.

### Criterios de aceptación

- [ ] La vieja `erpgo-pos-main-key-2026` está revocada en el servidor.
- [ ] Las claves en `.env` aparecen cifradas (`ProtectSecret`).
- [ ] 6 intentos fallidos consecutivos → HTTP 429 durante 15 min.
- [ ] Los eventos `login_failed` quedan auditados en SQLite.

---

<a name="riesgo-d"></a>
## Riesgo D — Cobertura de tests insuficiente en áreas financieras

### Situación actual (verificada)

Tests presentes: `sqlite/fieldcrypt_test.go`, `config/netsec_test.go`,
`config/transport_test.go`. **No hay tests** para: cálculo de venta
(`handleSaleCreate`: subtotal/IVA/descuento/tipo de cambio), apertura/cierre de
turno y cuadre, cola de sincronización, ni reportes X/Z. Todo esto maneja dinero
y fiscalidad venezolana — el área de mayor riesgo del producto. Además, los
handlers viven en `main.go` (62 KB) acoplados a `POS`, lo que dificita testearlos.

### Plan de remediación

**Paso 1 — Extraer la lógica pura de negocio** a `internal/pricing` y hacerla
independiente de HTTP y de la BD:

```go
package pricing

type Line struct{ Qty, UnitPrice, TaxRate float64 }

// Cálculo en centavos enteros para evitar error de coma flotante.
func Compute(lines []Line, discountPct float64) (subtotal, tax, total int64, err error) {
    // 1. toCents(qty*price) con rounding-half-up
    // 2. IVA por línea sobre base neta
    // 3. descuento proporcional, redistribución del redondeo (última línea absorbe)
}
```

Cambiar `SaleItem.unit_price/tax_amount` a INTEGER centavos en el esquema con
migrazione versionada, o mantener float pero validar invariantes.

**Paso 2 — Tests de tabla para money** (`internal/pricing/pricing_test.go`):

```go
func TestCompute(t *testing.T) {
    cases := []struct{ name string; lines []Line; disc float64; wantSub, wantTax, wantTot int64 }{
        {"iva16 exacto", []Line{{2, 1000, 16}}, 0, 2000, 320, 2320},
        {"descuento 10%", ...},
        {"redondeo medio arriba", ...},
        {"cantidad negativa rechazada", ..., wantErr: true},
        {"precio cero permitido (cortesía)", ...},
    }
    for _, c := range cases { t.Run(c.name, func(t *testing.T){ /* ... */ }) }
}
```

**Paso 3 — Tests de handlers con `httptest`.** Primero refactorizar: mover los
handlers de `main.go` a `internal/server/pos.go` (estructura `Server` con
deps inyectadas: `*sql.DB` en memoria, `session.Store`, printer mock). Luego:

```go
func TestSaleCreateRequiresSession(t *testing.T) {
    s := newTestServer(t)                    // SQLite :memory:
    rec := httptest.NewRecorder()
    s.Router().ServeHTTP(rec, authedReq(http.MethodPost, "/api/sale/create", body))
    if rec.Code != 200 { t.Fatalf("esperaba 200, obtuve %d", rec.Code) }
    var saleID int64
    queryRow(s.DB(), "SELECT id FROM sales").Scan(&saleID) // venta persistida
}
```

Casos mínimos: venta feliz, venta sin sesión (401), ítems vacíos (400), monto
negativo (400), turno cerrado (409), cierre de turno descuadrado, reintentos de
sync idempotentes (misma venta no se duplica al reconectar).

**Paso 4 — Pruebas de concurrencia e integridad:**

```go
func TestConcurrentSales(t *testing.T) {
    for i := 0; i < 50; i++ { go postSale(...) } // con WaitGroup
    // asserts: contador de ventas == 50, suma de totales == esperado,
    // numeración fiscal continua sin huecos.
}
```

Correr periódicamente con `-race`: `go test -race ./...`.

**Paso 5 — Métricas y CI:**

```yaml
# .github/workflows/test.yml
- run: go vet ./... && staticcheck ./...
- run: go test -race -coverprofile=c.out ./...
- run: go tool cover -func=c.out | awk '$3+0 < 60 && $1!~/total/ {bad=1} END{exit bad}'
```

Meta incremental: 60 % global, ≥90 % en `internal/pricing`, `sqlite/turnos.go`
y `internal/server` en dos sprints. Publicar badge de cobertura en el README.

### Criterios de aceptación

- [ ] `go test ./...` pasa con `-race` en CI en cada PR.
- [ ] Handlers extraídos a paquete testeable; `main.go` reduced a wiring.
- [ ] Invariantes monetarias probadas (subtotal+iva-descuentos == total).
- [ ] Reporte de cobertura visible y umbral aplicado por CI.

---

<a name="riesgo-e"></a>
## Riesgo E — Build no portable

### Situación actual (verificado)

`go.mod` contiene:

```
go 1.26.5
replace erpgow => ../ERPGo
```

Problemas:
1. Sin el repositorio hermano `../ERPGo` en la misma carpeta padre, **nadie más
   puede compilar** (ni CI, ni una terminal nueva).
2. `go 1.26.5` fija un bugfix exacto: falla si el equipo tiene 1.26.4.
3. Los binarios commiteados (Riesgo B) agravan la confusión sobre qué versión
   es la buena.

### Plan de remediación

**Paso 1 — Publicar/consumir `erpgow` como módulo versionado:**

- Si ERPGo es privado: hosting interno (self-hosted Gitea/GitLab, o
  `GOPRIVATE=git.empresa.com`) y tag semver:

```bash
# en el repo ERPGo
git tag v0.4.1 && git push origin v0.4.1

# en ERPGo-POS
go mod edit -dropreplace erpgow
go mod edit -require erpgow@v0.4.1
go mod tidy
```

- Configurar: `go env -w GOPRIVATE=git.empresa.com/* GOFLAGS=-mod=mod`.
- Alternativa temporal mientras no hay hosting: subir `replace` a un subdirectorio
  vendorizado con `go mod vendor` y commitear `vendor/` (crea revisión explícita).

**Paso 2 — Relajar la directiva Go** a `go 1.26` (sin patch) y declarar la
versión mínima soportada en README.

**Paso 3 — Hacer reproducible el build:**

```makefile
# Makefile (multiplataforma con GOOS/GOARCH)
VERSION ?= $(shell git describe --tags --always)
LDFLAGS  = -X main.version=$(VERSION) -X main.commit=$(shell git rev-parse --short HEAD)

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pos.exe .
windows: ; GOOS=windows GOARCH=amd64 go build -trimpath -o dist/pos-windows.exe .
linux:   ; GOOS=linux   GOARCH=amd64 go build -trimpath -o dist/pos-linux   .
test:    ; go test -race ./...
.PHONY: build windows linux test
```

**Paso 4 — CI de compilación** (matriz):

```yaml
strategy:
  matrix:
    os: [ubuntu-latest, windows-latest]
steps:
  - uses: actions/setup-go@v5
    with: { go-version-file: go.mod }
  - run: go build ./... && go vet ./...
```

**Paso 5 — Versionar el binario**: publicar releases (artefactos fuera del git,
p. ej. Releases de GitHub/Gitea) con checksum SHA-256; nunca `.exe` en el árbol.

### Criterios de aceptación

- [ ] `git clone <repo> && go build ./...` funciona en una máquina limpia.
- [ ] `go.mod` sin `replace` a rutas relativas (o documentado como dev-only con
      build tag / herramienta `go.work` local).
- [ ] Binarios descargables con versión embebida (`pos.exe -version`).

---

<a name="orden"></a>
## Orden de ejecución recomendado

| Sprint | Tarea | Justificación |
|---|---|---|
| **0 (inmediato)** | C-A/Paso1 + C/Paso1: rotar API key y revocar la filtrada | Es un incidente de seguridad activo |
| **0** | B/Pasos 1–2: `.gitignore` + `git rm --cached` | Detiene nueva contaminación |
| **1** | A completo: sesiones locales + middleware | Cierra el vector de ataque principal |
| **1** | B/Pasos 3–5: purga de historial + escáner de secretos | Higiene definitiva del repo |
| **2** | C/Pasos 2–4: secretos cifrados, rate-limit, Argon2 offline | Dureza de credenciales |
| **2** | E/Pasos 1–4: módulo versionado + CI de build | Desbloquea colaboración y CI |
| **3** | D completo: extracción de handlers + suite financiera | Consolida calidad a largo plazo |

### Definition of Done global

El proyecto podrá considerarse endurecido cuando:

1. Ninguna ruta de negocio responda sin sesión válida (prueba automatizada).
2. `git log -p` no contenga secretos; el clon pese <10 MB.
3. Un desconectado de red no pueda operar la caja sin login de cajero.
4. `go build ./...` y `go test -race ./...` pasen en CI en Linux y Windows
   desde un checkout limpio.
5. Cobertura ≥60 % global y ≥90 % en módulos monetarios, con umbral enforced.

---

## Apéndice — Referencias rápidas del código actual

| Elemento | Ubicación |
|---|---|
| Registro de rutas | `main.go:232` (`startUIServer`) |
| Login que filtra token al cliente | `main.go:279` (`handleAuthLogin`) |
| Venta sin guarda | `main.go:492` (`handleSaleCreate`) |
| Turno sin guarda | `main.go:709` (`handleShiftOpen`) |
| Perfiles y niveles | `sqlite/profiles.go` (`pos_profiles.level`) |
| Eventos de auditoría | `sqlite/db.go` (`POSEvent`, ya usado en login/logout) |
| Sellado de secretos existente | `config/secret_windows.go`, `config/secret_other.go` (`ProtectSecret`) |
| Cifrado de campos PII | `sqlite/fieldcrypt.go` (AES-256-GCM) |
| Dependencia problemática | `go.mod:28` (`replace erpgow => ../ERPGo`) |
