# Plan de Implementación — ERPGo POS

**Versión:** 1.0.0
**Fecha:** 2026-10-07
**Estado general:** En desarrollo — Fase 2 (configuración y esquema completados)

---

## 1. Resumen del Estado

| Componente | Estado | Archivo(s) | % Completo |
|------------|--------|-----------|------------|
| Configuración (.env) | ✅ Implementado | `config/config.go` | 100% |
| Base de datos SQLite | ✅ Implementado | `sqlite/db.go` | 100% |
| Servidor gRPC (pos) | ✅ Implementado | `internal/pos/server.go` | 85% |
| Asistente IA local | ✅ Implementado | `internal/pos/ai.go` | 90% |
| Impresoras fiscales | ✅ Implementado | `internal/fiscalprinter/*` | 80% |
| Sincronización offline | 🔄 Parcial | `interfaces/web/sync.go` | 30% |
| CLI / main.go | ❌ Pendiente | `cmd/main.go` | 0% |
| Interfaz web terminal | ❌ Pendiente | (HTML/JS local) | 0% |
| API REST cliente POS | ❌ Pendiente | `interfaces/web/pos_client.go` | 0% |
| Tests automatizados | ❌ Pendiente | `*_test.go` | 0% |
| Documentación | ✅ Implementado | `README.md`, este archivo, `BITACORA.md` | 100% |

### 1.1 Leyenda

- ✅ Implementado — Código funcional, testeable
- 🔄 Parcial — Prototipo o esquema inicial, necesita trabajo
- ❌ Pendiente — No implementado o no existe aún

---

## 2. Componentes Implementados

### 2.1 Carga de Configuración (`config/config.go`)

**Estado:** ✅ Completo

**Funcionalidad:**
- Estructura `Config` con 16 campos (terminal_id, api_key, server_url, printer_*, etc.)
- Prioridad de carga: variables de entorno > archivo JSON > defaults
- Validación de campos requeridos (`TerminalID`, `APIKey`, `ServerURL`)
- Generación de plantilla `.env` para técnicos
- Persistencia con permisos `0600`
- Creación automática de directorios para DB y logs

**Dependencias:**
- Solo Go estándar (encoding/json, os, path/filepath, strconv, strings)

**Pendiente:**
- [ ] Recarga automática de config sin reiniciar (SIGHUP)
- [ ] Integración con `godotenv` del módulo padre

---

### 2.2 Base de Datos SQLite (`sqlite/db.go`)

**Estado:** ✅ Completo

**Esquema de tablas:**

| Tabla | Columnas | Propósito |
|-------|----------|-----------|
| `products` | code, name, price, tax_rate, stock, category, barcode, last_sync | Catálogo local |
| `customers` | rif, name, address, phone, email, credit_limit, last_sync | Clientes sincronizados |
| `sales` | local_id, remote_id, terminal_id, timestamp, customer_rif, subtotal, tax, total, discount, status, fiscal_number, fiscal_serial, payment_method, sync_attempts, last_sync_error, created_at | Ventas registradas |
| `sale_items` | id, sale_local_id, product_code, description, quantity, unit_price, tax_rate, total | Líneas de venta |
| `sale_payments` | id, sale_local_id, method, amount, reference | Pagos por venta |
| `sync_queue` | id, sale_local_id, priority, attempts, next_attempt, created_at | Cola de sincronización |
| `local_config` | key, value, updated_at | Configuración local |
| `terminal_registry` | terminal_id, branch_id, branch_name, api_key, server_url, printer_port, printer_brand, last_sync | Registro de terminal |

**Índices:** 17 índices en columnas de búsqueda frecuente (barcode, status, timestamp, sale_local_id, etc.)

**Características técnicas:**
- WAL mode (`_journal_mode=WAL`) — lecturas concurrentes
- `_busy_timeout=5000` — espera hasta 5s por bloqueo de escritura
- `_foreign_keys=ON` — integridad referencial
- Pool: `MaxOpenConns=1`, `MaxIdleConns=1` (SQLite un solo escritor)

**Pendiente:**
- [ ] Migraciones versionadas (ahora es `CREATE IF NOT EXISTS`)
- [ ] Limpieza automática de ventas sincronizadas antiguas (>90 días)
- [ ] Backup automático periódico

---

### 2.3 Servidor POS (`internal/pos/server.go`)

**Estado:** ✅ Implementado al 85%

**Modelo de datos:**
- `TerminalSession` — Sesión de terminal (ID, APIKey, User, Role, Token, Config)
- `Turn` — Turno de caja (apertura/cierre, fondo inicial, declaración)
- `Sale` — Venta (items, pagos, total, estado fiscal, offline)
- `SaleItem`, `PaymentMethod` — Sub-estructuras
- `TerminalConfig` — Configuración del terminal

**Funcionalidad:**
- `authInterceptor` — Interceptor gRPC que valida token Bearer
- `streamAuthInterceptor` — Autenticación para streams
- `registerSession` / `unregisterSession` — Gestión de sesiones
- `createTurn` / `closeTurn` — Ciclo de vida de turnos
- `recordSale` / `getSale` — Registro de ventas
- `getSales` — Consulta paginada por terminal

**Pendiente:**
- [ ] Registro real con servicio gRPC generado por `protoc`
- [ ] Implementación de todos los métodos RPC declarados en el proto
- [ ] Heartbeat / keepalive de sesiones
- [ ] Límites de conexiones simultáneas

---

### 2.4 Asistente IA Local (`internal/pos/ai.go`)

**Estado:** ✅ Implementado al 90%

**Funcionalidad:**
- Sugerencias de productos basadas en reglas (pollo→arroz+aceite, leche→pan+cereal, etc.)
- Consejo de descuentos (5% para carritos >$1000, 3% para 5+ items)
- Sugerencia de división de pago para montos >$500
- Recordatorio de política de devoluciones (requiere supervisor)
- Verificación de impresora fiscal (papel, conexión, memoria)
- Orientación al cliente

**Arquitectura:**
- Sin dependencias externas (no requiere API de IA)
- Sesiones por `terminalID_userID`
- Historial de conversación con contexto del carrito
- Limpieza automática de sesiones inactivas (cada 30 min, expiran en 2h)

**Pendiente:**
- [ ] Integración opcional con ORC24 para IA más avanzada
- [ ] Registro de consultas en logs

---

### 2.5 Drivers de Impresoras Fiscales (`internal/fiscalprinter/`)

**Estado:** ✅ Implementado al 80%

**Drivers implementados:**

| Driver | Archivo | Líneas | Estado |
|--------|---------|--------|--------|
| TFHKA | `factory.go` (adaptador) | ~50 | ✅ |
| Hasar | `hasar.go` | ~927 | ✅ |
| Bixolon | `bixolon.go` | ~1093 | ✅ |
| Epson | `epson.go` | ~870 | ✅ |
| Factory | `factory.go` | ~396 | ✅ |
| Protocol base | `protocol.go` | ~382 | ✅ |
| Agent | `agent.go` | ~182 | ✅ |
| Agent tests | `protocol_test.go` | — | ✅ |

**Patrón de diseño:**
- `PrinterDriver` — Interfaz unificada con 11 métodos
- `PrinterFactory` — Crea driver por nombre de marca
- Cada driver implementa: `OpenInvoice`, `PrintItem`, `Subtotal`, `TotalTender`, `CloseInvoice`, `GetStatus`, `PrintXReport`, `PrintZReport`, `OpenDrawer`
- Protocolo **IxBatch** (Bixolon/Hasar) — `@Command|param1|param2\r\n`
- Protocolo **ASCII** (TFHKA/Epson) — comandos ASCII + `\r\n`

**Estados de impresora monitoreados:**
- `PrinterStatus` — StatusCode, StatusDesc, ErrorCode, ErrorDesc
- `DocumentStatus` — Condition, TypeDocument, QuantityArticles, SubTotalBases, SubTotalTax, AmountPayable
- `S1PrinterData` — MachineNumber, RIF, LastInvoice, LastCreditNote, TotalSales
- `S3PrinterData` — Tax1/2/3, TypeTax1/2/3

**Pendiente:**
- [ ] Implementación completa de notas de crédito/débito en Epson
- [ ] Tests de integración con impresoras reales
- [ ] Soporte para impresoras de red (TCP/IP en lugar de serie)
- [ ] Recuperación automática ante desconexión momentánea

---

## 3. Componentes Pendientes

### 3.1 CLI / Punto de Entrada (`cmd/main.go`)

**Estado:** ❌ Pendiente

**Responsabilidades:**
1. Cargar configuración desde `config.Load()`
2. Inicializar SQLite con `sqlite.Open()`
3. Iniciar agente fiscal con `fiscalprinter.NewDriver()`
4. Iniciar servidor gRPC con `pos.Server.Start()`
5. Iniciar bucle de sincronización (goroutine)
6. Iniciar servidor HTTP local para la UI del terminal
7. Manejar señales SIGINT/SIGTERM para graceful shutdown

**Estimación:** 1-2 días

---

### 3.2 Interfaz Web del Terminal (HTML/JS)

**Estado:** ❌ Pendiente

**Responsabilidades:**
- Mostrar POS UI (búsqueda de productos, carrito, checkout)
- Comunicación con el backend local vía WebSocket o HTTP
- Modo pantalla completa (kiosco)
- Teclado numérico táctil para montos
- Lector de código de barras (evento keyboard)

**Estimación:** 3-5 días

---

### 3.3 API REST Cliente — Sincronización

**Estado:** ❌ Pendiente (existe esqueleto en `interfaces/web/sync.go`)

**Endpoints a implementar:**

| Método | Ruta | Descripción |
|--------|------|-------------|
| `POST` | `/api/pos/sync/sales` | Recibe ventas del terminal, devuelve remote_ids |
| `GET` | `/api/pos/products` | Descargar catálogo actualizado |
| `GET` | `/api/pos/customers` | Descargar clientes |
| `POST` | `/api/pos/sync/turns` | Sincronizar turnos cerrados |
| `GET` | `/api/pos/config` | Obtener configuración del terminal |
| `POST` | `/api/pos/auth` | Validar API key y obtener token |

**Estimación:** 2-3 días

---

### 3.4 Cola de Sincronización (Sync Engine)

**Estado:** 🔄 Parcial — esquema de tabla existe, lógica pendiente

**Funcionalidad requerida:**
- Worker que revisa `sync_queue` cada N segundos
- Extraer ventas con `status='pending'` o `status='failed'`
- POST al servidor central con autenticación
- Actualizar `sales.remote_id` y `sales.status='synced'` al confirmar
- Incrementar `sync_attempts` y programar `next_attempt` en caso de error
- Backoff exponencial: 5s → 15s → 60s → 300s → 900s
- Marcar como `failed` después de 5 intentos
- No bloquear ventas nuevas mientras sincroniza

**Estimación:** 1-2 días

---

### 3.5 Tests Automatizados

**Estado:** ❌ Pendiente

**Tests unitarios requeridos:**

| Archivo | Tests |
|---------|-------|
| `config/config.go` | `TestLoadDefaults`, `TestLoadFromJSON`, `TestLoadFromEnv`, `TestValidateMissing`, `TestGenerateEnvFile` |
| `sqlite/db.go` | `TestOpenAndSchema`, `TestCreateSchemaIdempotent` |
| `internal/pos/server.go` | `TestRegisterSession`, `TestCreateTurn`, `TestRecordSale`, `TestAuthInterceptor` |
| `internal/pos/ai.go` | `TestGetAdviceProducts`, `TestGetAdviceDiscount`, `TestCleanupSessions` |
| `internal/fiscalprinter/*` | `TestNewDriverFactory`, `TestTFHKAAdapter`, `TestHasarProtocol` |

**Tests de integración:**

| Test | Descripción |
|------|-------------|
| `TestSaleFlowOffline` | Venta completa sin conexión, verifica sync_queue |
| `TestSaleFlowOnline` | Venta con conexión, verifica remote_id |
| `TestPrinterFlow` | Envío de trabajo a agente fiscal |
| `TestTurnLifecycle` | Apertura, ventas, cierre de turno |

**Estimación:** 3-4 días

---

## 4. Base de Datos — Esquema Detallado

### 4.1 Relaciones

```
terminal_registry (1) ──── (N) sales
                              │
                    ┌─────────┼─────────┐
                    ▼         ▼         ▼
              sale_items  sale_payments  sync_queue
                    │
                    ▼
              products (por product_code)

customers ──── (N) sales (por customer_rif)
```

### 4.2 Flujo de estados de una venta

```
pending ──▶ synced         (éxito en sincronización)
   │
   └──▶ failed             (5 intentos fallidos)
           │
           └──▶ pending    (reintentado manualmente)
```

### 4.3 Flujo de estados en sync_queue

```
pending ──▶ synced (se elimina de la cola)
   │
   └──▶ (se mantiene con attempts++, next_attempt futuro)
```

---

## 5. Protocolo de Sincronización (Especificación)

### 5.1 Autenticación

```
Header: Authorization: Bearer <api_key>
Header: X-Terminal-ID: <terminal_id>
```

### 5.2 Subida de ventas (Terminal → Servidor)

**Request:**
```json
POST /api/pos/sync/sales
Content-Type: application/json
Authorization: Bearer erpgo_abc123...

{
  "terminal_id": "TERMINAL-001",
  "sales": [
    {
      "local_id": 42,
      "offline_id": "01HXYZ...-TERMINAL-001",
      "timestamp": "2026-10-07T14:30:00Z",
      "customer_rif": "V-12345678-9",
      "customer_nombre": "Juan Pérez",
      "subtotal": 100.00,
      "tax": 16.00,
      "total": 116.00,
      "fiscal_number": "000042",
      "fiscal_serial": "ABC123",
      "payment_method": "cash",
      "items": [
        {
          "product_code": "PROD-001",
          "description": "Arroz Premium 1kg",
          "quantity": 2,
          "unit_price": 50.00,
          "tax_rate": 16.0,
          "total": 116.00
        }
      ],
      "payments": [
        {
          "method": "cash",
          "amount": 116.00,
          "reference": ""
        }
      ]
    }
  ]
}
```

**Response:**
```json
200 OK
{
  "synced": [
    {
      "local_id": 42,
      "remote_id": 10042,
      "invoice_id": "INV-2026-10042",
      "status": "synced"
    }
  ],
  "rejected": [],
  "server_time": "2026-10-07T14:30:05Z"
}
```

### 5.3 Descarga de catálogo (Servidor → Terminal)

**Request:**
```
GET /api/pos/products?since=2026-10-06T00:00:00Z
Authorization: Bearer erpgo_abc123...
```

**Response:**
```json
200 OK
{
  "products": [
    {
      "code": "PROD-001",
      "name": "Arroz Premium 1kg",
      "price": 50.00,
      "tax_rate": 16.0,
      "stock": 200,
      "category": "Alimentos",
      "barcode": "7801234567890",
      "updated_at": "2026-10-06T15:00:00Z"
    }
  ],
  "deleted": [],
  "server_time": "2026-10-07T14:30:05Z"
}
```

### 5.4 Idempotencia

Cada venta incluye `offline_id` (ULID generado localmente). Si el servidor recibe un `offline_id` ya procesado:
- **No crea un nuevo registro**
- Devuelve el `remote_id` existente
- Loguea el evento como "duplicate (ignored)"

```sql
-- Servidor central
SELECT id FROM pos_sales WHERE offline_id = ? AND terminal_id = ?
```

### 5.5 Resolución de conflictos

| Escenario | Resolución |
|-----------|------------|
| Venta duplicada (mismo offline_id) | Ignorar, devolver remote_id existente |
| Producto no existe en servidor | Buscar por barcode, si no existe crear genérico |
| Cliente no existe | Asignar "Consumidor Final" |
| Error de red (timeout, 5xx) | Reintentar con backoff |
| Error de autenticación (401) | Detener sync, alertar al operador |

---

## 6. Seguridad

### 6.1 Modelo de amenazas

| Riesgo | Probabilidad | Impacto | Mitigación |
|--------|-------------|---------|------------|
| Robo de API key del archivo .env | Baja | Alto | Permisos 0600, sin logs, rotación manual |
| Interceptación de datos (sin TLS) | Media | Alto | HTTPS obligatorio en producción |
| Inyección SQLite | Baja | Alto | Prepared statements (?), sin SQL libre |
| Duplicación de ventas | Baja | Medio | Idempotencia por offline_id (ULID) |
| Acceso físico al terminal | Media | Alto | Pantalla bloqueo automático, logs de auditoría |
| Manipulación de datos offline | Baja | Medio | Hash chain (orchestrator), auditoría servidor |

### 6.2 Recomendaciones

1. **HTTPS siempre** en `POS_SERVER_URL` en producción
2. **API keys rotativas** cada 90 días (procedimiento manual)
3. **Backups** de SQLite cada 24h (automático)
4. **Logs** enviados al servidor central para auditoría remota
5. **Acceso físico** restringido a los terminales (kiosco mode)

### 6.3 Datos NO almacenados localmente

- Credenciales del usuario del ERP central (solo API key del terminal)
- Historial completo de ventas del servidor (solo ventas locales)
- Información fiscal sensible (números de control, RIFs) — solo lo necesario
- Claves privadas o tokens de sesión del servidor

---

## 7. Roadmap de Implementación

### Fase 1 — Base (✅ Completada)

- [x] Estructura de proyecto y módulo Go
- [x] Configuración .env/JSON con validación
- [x] Base de datos SQLite con esquema completo
- [x] Servidor gRPC básico con autenticación
- [x] Modelo de datos: TerminalSession, Turn, Sale
- [x] Drivers de impresoras fiscales (TFHKA, Hasar, Bixolon, Epson)
- [x] Asistente IA local
- [x] Documentación

### Fase 2 — Integración (🔄 En progreso)

- [ ] `cmd/main.go` — Punto de entrada del binario
- [ ] Sync engine — Worker de sincronización con backoff
- [ ] API REST cliente — Peticiones HTTP al servidor central
- [ ] Autenticación con API key (flujo completo)

### Fase 3 — UI (❌ Pendiente)

- [ ] Interfaz web HTML/JS del terminal
- [ ] Búsqueda de productos (barcode, nombre)
- [ ] Carrito de compras
- [ ] Checkout con múltiples métodos de pago
- [ ] Vista de turno actual
- [ ] Reimpresión de tickets

### Fase 4 — Producción (❌ Pendiente)

- [ ] Tests unitarios (>80% cobertura)
- [ ] Tests de integración con servidor real
- [ ] Tests con impresora fiscal real
- [ ] Configuración de HTTPS
- [ ] Monitoreo y alertas
- [ ] Manual técnico de instalación

### Fase 5 — Mejoras (❌ Futuro)

- [ ] Impresión en red (TCP/IP para impresoras de red)
- [ ] Lector de código de barras integrado
- [ ] Balanza electrónica
- [ ] Display de cliente (LCD secundario)
- [ ] Integración con pagos móviles
- [ ] Dashboard de ventas en tiempo real

---

## 8. Decisiones de Diseño

| # | Decisión | Razón |
|---|----------|-------|
| D1 | SQLite sobre archivos JSON | Concurrencia, integridad referencial, consultas |
| D2 | WAL mode para SQLite | Lecturas concurrentes, mejor rendimiento |
| D3 | gRPC para servidor local | Performance, tipado fuerte, streams |
| D4 | Backoff exponencial en sync | Evitar saturar servidor en caídas prolongadas |
| D5 | ULID para offline_id | Orden cronológico, único sin coordinación |
| D6 | Driver pattern para impresoras | Extensible a nuevas marcas sin cambiar lógica |
| D7 | IA local con reglas | Sin dependencias externas, funciona offline |
| D8 | Tabla sync_queue separada | Reintentos sin bloquear nuevas ventas |
| D9 | status='pending' por defecto | Venta exitosa localmente, sync es secundario |

---

## 9. Dependencias Externas

| Paquete | Versión | Propósito |
|---------|---------|-----------|
| `go.bug.st/serial` | v1.8.0 | Acceso a puertos serie (RS-232) |
| `github.com/mattn/go-sqlite3` | (indirecto) | Driver SQLite para Go |
| `google.golang.org/grpc` | v1.84.0 | Framework gRPC |
| `google.golang.org/protobuf` | v1.36.12 | Serialización protobuf |

---

## 10. Contacto y Responsable

- **Proyecto:** ERPGo POS Module
- **Repositorio:** `C:/Proyectos/GO/ERPGo/POS/`
- **Módulo Go:** `erpgo-pos`
- **Módulo padre:** `erpgow` (reemplazado localmente vía `replace` directive)
