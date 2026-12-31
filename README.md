# ERPGo POS Terminal

**Módulo de Punto de Venta Offline-First para ERPGo**

Versión: 1.0.0
Idioma: Español (Venezuela)

---

## Capturas

| | |
|---|---|
| ![Caja en línea](docs/img/pos-venta.png)<br>**Caja en línea con el ERP** (catálogo, carrito e IVA) | ![Acceso](docs/img/pos-login.png)<br>**Acceso local** (funciona sin red con perfil cacheado) |

## Licencia

El POS es **software libre** bajo **GNU GPLv3**, igual que el servidor central
[ERPGo](https://github.com/orcanet24/ERPGo): puedes usarlo, estudiarlo,
modificarlo y redistribuirlo; si distribuyes el binario o un derivado, el código
va contigo y bajo la misma licencia. Texto completo: [`LICENSE`](LICENSE).

El POS se integra con ERPGo vía gRPC/HTTP y se comunica por una API documentada:
es un programa distinto que habla con el servidor, no un añadido propietario. El
SDK de addons sigue siendo exclusivo del servidor central ERPGo (con su propia
licencia). **Soberanía tecnológica**: si te sirve, aporta; si necesitas
instalación o desarrollo a medida, escríbenos (ver sección de contacto al final).

---

## 1. ¿Qué es esto?

El módulo **POS** (Point of Sale / Punto de Venta) es un terminal de venta diseñado para operar en entornos de retail, mostrador y puntos de venta físicos dentro del ecosistema **ERPGo**. Su diseño sigue una arquitectura **offline-first**: el terminal puede procesar ventas, gestionar turnos, imprimir documentos fiscales y administrar clientes sin conexión permanente al servidor central, sincronizando los datos cuando la red está disponible.

### Características principales

- **Operación offline completa**: Ventas, turnos y productos se almacenan localmente en SQLite
- **Sincronización automática**: Replica ventas al servidor central de ERPGo cuando hay conectividad
- **Integración con impresoras fiscales**: Soporte para Epson TM-2000/3000, Hasar, Bixolon y TFHKA vía protocolo IxBatch (RS-232)
- **Gestión de turnos**: Apertura/cierre de caja con fondo inicial y declaración de efectivo/tarjeta
- **Multi-método de pago**: Efectivo, tarjeta, cheque, crédito, transferencia
- **Asistente IA integrado**: Sugerencias de productos, descuentos, devoluciones y asistencia operativa
- **Cola de sincronización con reintentos**: Backoff exponencial, prioridades, idempotencia por clave única
- **Autenticación por API key**: Cada terminal se registra con una key única emitida desde ERPGo2 (**Configuración → Conectar cajas**, `/pos/connect`), ligada a su `terminal_id`

---

## 2. Arquitectura general

```
┌─────────────────────────────────────────────────────────────────────────┐
│                         TERMINAL POS (Local)                          │
│                                                                         │
│  ┌──────────────┐   ┌──────────────┐   ┌──────────────────────────┐   │
│  │  Interfaz    │   │  Servidor    │   │  Base de datos SQLite    │   │
│  │  Web Local   │──▶│  gRPC/HTTP   │──▶│  (Offline-First)         │   │
│  │  (POS UI)    │   │  internal/pos│   │  products, sales,        │   │
│  └──────────────┘   └──────┬───────┘   │  customers, sync_queue   │   │
│                            │           └──────────────────────────┘   │
│                            │                                           │
│                     ┌──────▼───────┐                                   │
│                     │  Agente      │                                   │
│                     │  Fiscal      │──▶ Impresora fiscal (RS-232)     │
│                     │  fiscalprinter                                    │
│                     └──────┬───────┘                                   │
│                            │                                           │
└────────────────────────────┼───────────────────────────────────────────┘
                             │
                    ┌────────▼────────┐
                    │  SYNC ENGINE    │
                    │  (HTTP REST)    │
                    │  Intervalo: 30s │
                    └────────┬────────┘
                             │ (cuando hay red)
                             ▼
┌─────────────────────────────────────────────────────────────────────────┐
│                    SERVIDOR CENTRAL ERPGo                              │
│                                                                         │
│  ┌─────────────────────────────────────────────────────────────────┐   │
│  │  API REST: /api/pos/*                                           │   │
│  │  - POST /api/pos/sync/sales    → Replicar ventas               │   │
│  │  - GET  /api/pos/products      → Descargar catálogo             │   │
│  │  - GET  /api/pos/customers     → Descargar clientes             │   │
│  │  - POST /api/pos/turns         → Sincronizar turnos             │   │
│  │  - GET  /api/pos/config        → Obtener configuración          │   │
│  └─────────────────────────────────────────────────────────────────┘   │
└─────────────────────────────────────────────────────────────────────────┘
```

### 2.1 Principios de diseño

| Principio | Descripción |
|-----------|-------------|
| **Offline-first** | El terminal funciona completamente sin red; la sincronización es un mecanismo de fondo |
| **Idempotencia** | Cada venta tiene una clave única (`offline_id`); reintentos no duplican |
| **Determinismo** | La misma operación produce el mismo resultado, con o sin conexión |
| **Recuperación automática** | Caídas de red, apagones o reinicios no pierden ventas pendientes |
| **Separación de responsabilidades** | Lógica de negocio en `internal/`, configuración en `config/`, datos en `sqlite/` |

### 2.2 Flujo de una venta offline

```
1. Escaneo de producto → búsqueda en SQLite local
2. Adición al carrito → cálculo de impuestos local
3. Checkout → INSERT en tabla 'sales' (status='pending')
4. Impresión fiscal → envío a impresora vía agente
5. Enqueue → INSERT en sync_queue (priority=5)
6. Sincronización → POST al servidor central
7. Confirmación → UPDATE sales.status='synced', remote_id asignado
```

---

## 3. Estructura del proyecto

```
POS/
├── README.md                  ← Este documento
├── go.mod                     ← Módulo Go: erpgo-pos
├── config/
│   └── config.go              ← Carga y validación de configuración
├── sqlite/
│   └── db.go                  ← Esquema SQLite, conexión, migraciones
├── docs/
│   ├── PLAN.md                ← Plan de implementación detallado
│   └── BITACORA.md            ← Bitácora de desarrollo
└── [pendiente] cmd/
    └── main.go                ← Punto de entrada del binario POS
```

---

## 4. Instalación y configuración

### 4.1 Requisitos previos

- **Go 1.21+** (compilación del módulo)
- **Impresora fiscal** compatible (Epson TM-2000/3000, Hasar, Bixolon, TFHKA)
- **Puerto serie** (RS-232) o adaptador USB-serie
- **Acceso al servidor ERPGo** central (para sincronización)
- **API key** emitida desde ERPGo2 en **Configuración → Conectar cajas** (`/pos/connect`), con usuario maestro

### 4.2 Compilación

```bash
cd C:/Proyectos/GO/POSGo2

# Compilar el POS como binario independiente
go build -o pos-terminal.exe .

# O usar go run para desarrollo
go run .
```

### 4.3 Primera ejecución

1. **Generar archivo `.env`** desde ERPGo2 → **Conectar cajas** → «Añadir caja»
2. Descargar el `.env` de esa caja y copiarlo junto al ejecutable del POS
3. **Ejecutar el binario** por primera vez:
   - Crea la base SQLite automáticamente
   - Inicializa el esquema de tablas
   - Valida la API key y el `terminal_id` contra ERPGo2

### 4.4 Registro del terminal

La caja se registra en ERPGo2 antes de operar:

1. Entrar como usuario maestro a ERPGo2 y abrir **Configuración → Conectar cajas** (`/pos/connect`; también sirve la URL directa `http://<servidor>:<puerto>/pos/connect`)
2. Pulsar **Añadir caja**, indicar nombre, sucursal y `terminal_id` (o dejar el derivado del nombre)
3. Descargar el `.env` generado: trae `POS_SERVER_URL`, `POS_API_KEY`, `POS_TERMINAL_ID`, `POS_BRANCH_ID`, etc.
4. Copiar ese `.env` junto al ejecutable del POS y reiniciar
5. La API key queda ligada a la caja: ERPGo2 rechaza con **403** cualquier petición cuyo `X-Terminal-ID` no coincida con el `terminal_id` de esa key

---

## 5. Configuración

### 5.1 Archivo `.env`

El archivo `.env` vive en el mismo directorio que el binario. Se carga automáticamente al iniciar.

```env
# =============================================
# ERP Go POS Terminal - Variables de Entorno
# =============================================

# --- Campos Requeridos ---
POS_TERMINAL_ID=TERMINAL-001
POS_API_KEY=erpgo_abc123def456ghi789
POS_SERVER_URL=https://erp.ejemplo.com

# --- Información de Sucursal ---
POS_BRANCH_ID=1
POS_BRANCH_NAME=Sucursal Centro

# --- Configuración de Impresora Fiscal ---
POS_PRINTER_PORT=COM1
POS_PRINTER_BRAND=epson
POS_PRINTER_MODEL=TM-2000
POS_BAUD_RATE=9600

# --- Base de Datos y Logs ---
POS_DB_PATH=../data/pos_terminal.db
POS_LOG_PATH=../data/pos.log
POS_SYNC_INTERVAL=30

# --- Flags Operacionales ---
POS_FISCAL_ENABLED=true
POS_OFFLINE_ALLOWED=true
POS_MAX_OFFLINE_SALES=1000
```

### 5.2 Archivo JSON alternativo

También se puede usar un archivo JSON de configuración:

```json
{
  "terminal_id": "TERMINAL-001",
  "branch_id": 1,
  "branch_name": "Sucursal Centro",
  "api_key": "erpgo_abc123def456ghi789",
  "server_url": "https://erp.ejemplo.com",
  "printer_port": "COM3",
  "printer_brand": "epson",
  "printer_model": "TM-2000",
  "baud_rate": 115200,
  "db_path": "C:/Proyectos/GO/ERPGo/data/pos_terminal.db",
  "sync_interval": 30,
  "fiscal_enabled": true,
  "offline_allowed": true,
  "max_offline_sales": 1000
}
```

### 5.3 Prioridad de configuración

```
Variables de entorno (máxima prioridad)
        ↓
Archivo JSON de configuración
        ↓
Valores por defecto (mínima prioridad)
```

### 5.4 Variables de entorno detalladas

| Variable | Requerido | Descripción | Default |
|----------|-----------|-------------|---------|
| `POS_TERMINAL_ID` | **Sí** | Identificador único del terminal | - |
| `POS_API_KEY` | **Sí** | Clave de autenticación con el servidor | - |
| `POS_SERVER_URL` | **Sí** | URL base del servidor ERPGo central | - |
| `POS_BRANCH_ID` | No | ID de la sucursal (branch) | - |
| `POS_BRANCH_NAME` | No | Nombre descriptivo de la sucursal | - |
| `POS_PRINTER_PORT` | No | Puerto serie de la impresora fiscal | `COM1` |
| `POS_PRINTER_BRAND` | No | Marca: `epson`, `hasar`, `bixolon`, `tfhka` | `epson` |
| `POS_PRINTER_MODEL` | No | Modelo de la impresora | `TM-2000` |
| `POS_BAUD_RATE` | No | Velocidad de comunicación (baud) | `9600` |
| `POS_DB_PATH` | No | Ruta al archivo SQLite local | `../data/pos_terminal.db` |
| `POS_LOG_PATH` | No | Ruta al archivo de logs | `../data/pos.log` |
| `POS_SYNC_INTERVAL` | No | Intervalo de sincronización (segundos) | `30` |
| `POS_FISCAL_ENABLED` | No | Habilitar impresora fiscal | `true` |
| `POS_OFFLINE_ALLOWED` | No | Permitir ventas sin conexión | `true` |
| `POS_MAX_OFFLINE_SALES` | No | Máximo de ventas offline antes de bloquear | `1000` |

---

## 6. Gestión de API Keys

### 6.1 Generación

Las API keys se generan en ERPGo2, no en este POS. El usuario maestro entra a:

```
ERPGo2 → Configuración → Conectar cajas → Añadir caja
```

(o directamente a `/pos/connect` en el servidor ERPGo2). El asistente crea la caja, genera la key criptográficamente segura y descarga el `.env` listo para POSGo2. La key queda asociada a una sucursal y a un `terminal_id` concreto (`cash_registers.api_key_id`). Ese mismo `.env` y esa misma clave sirven también para la app móvil **POSGoAPP** (Ajustes → Importar .env). Además, el panel de API de ERPGo2 (**API → Claves de terminales POS**, `/api/panel`, solo maestro) permite **crear, regenerar, revocar y reactivar** la clave de cada caja y volver a copiar/descargar su `.env`; si la regenera, hay que actualizar el `.env` en el POS.

### 6.2 Estructura de una API Key

```
erpgo-<48 hex>
```

Ejemplo: `erpgo-a1b2c3d4e5f6...` (24 bytes aleatorios en hexadecimal).

### 6.3 Seguridad

- La key se guarda en el `.env` del terminal y no se versiona
- POSGo2 la envía en `X-API-Key` y el terminal en `X-Terminal-ID` (nunca en la URL)
- ERPGo2 valida en cada petición que la key esté activa y que el `terminal_id` corresponda a la caja vinculada; si no, responde **401** (key inválida/inactiva) o **403** (terminal ajeno)
- Una key sin caja vinculada (creada por administración antes del asistente) se mantiene válida por compatibilidad
- Para revocar el acceso, desactivar la key o eliminar/regenerar la caja en ERPGo2

### 6.4 Renovación

Si una key se compromete:

1. En ERPGo2 → **Conectar cajas**, crear una caja nueva (o desactivar la key anterior)
2. Descargar el `.env` nuevo
3. Reemplazar el `.env` del terminal
4. Reiniciar el servicio POS

---

## 7. Integración con impresoras fiscales

### 7.1 Marcas soportadas

| Marca | Modelos | Protocolo | Baud rate típico |
|-------|---------|-----------|-----------------|
| **Epson** | TM-2000, TM-3000, TMT-88 | IxBatch | 115200 |
| **Hasar** | 441, 715, 615 | IxBatch | 9600 |
| **Bixolon** | SRP-350, SRP-270 | IxBatch | 9600 |
| **TFHKA** | 441, 615 | Comandos ASCII | 9600 |

### 7.2 Flujo de impresión

```
1. posCheckout() → transacción local completada
2. FiscalAgent.SendJob() → encola trabajo de impresión
3. Agente fiscal → selecciona driver por marca
4. Driver.OpenInvoice() → abre documento fiscal
5. Driver.PrintItem() → imprime cada línea
6. Driver.TotalTender() → registra pago
7. Driver.CloseInvoice() → cierra documento, obtiene número fiscal
8. Retorno → actualiza fiscal_number, fiscal_serial en tabla sales
```

### 7.3 Comandos fiscales soportados

| Operación | Descripción |
|-----------|-------------|
| `OpenInvoice` | Abrir factura fiscal |
| `PrintItem` | Imprimir línea de producto |
| `PrintComment` | Imprimir comentario/no fiscal |
| `Subtotal` | Subtotal (con o sin impresión) |
| `TotalTender` | Pago y cierre |
| `CloseInvoice` | Cerrar factura fiscal |
| `OpenCreditNote` | Abrir nota de crédito |
| `PrintCreditNoteItem` | Línea de nota de crédito |
| `OpenDebitNote` | Abrir nota de débito |
| `PrintDebitNoteItem` | Línea de nota de débito |
| `PrintXReport` | Reporte X (lectura) |
| `PrintZReport` | Reporte Z (cierre diario) |
| `OpenDrawer` | Abrir cajón de dinero |
| `GetStatus` | Obtener estado de impresora |
| `GetPrinterStatus` | Status extendido (S1) |
| `GetDocumentStatus` | Status de documento (S2) |

### 7.4 Estado de la impresora (códigos S1/S3)

El sistema monitorea constantemente:

- **Paper end** → Papel agotado
- **Fiscal memory full** → Memoria fiscal llena (requiere cierre Z)
- **Communication error** → Error de comunicación (reintentos automáticos)
- **Invalid tax** → Tasa de impuesto no válida

---

## 8. Base de datos local (SQLite)

### 8.1 Tablas principales

| Tabla | Descripción |
|-------|-------------|
| `products` | Catálogo local de productos |
| `customers` | Clientes sincronizados del servidor |
| `sales` | Ventas registradas (local y sincronizadas) |
| `sale_items` | Líneas de cada venta |
| `sale_payments` | Métodos de pago por venta |
| `sync_queue` | Cola de sincronización pendiente |
| `local_config` | Configuración local del terminal |
| `terminal_registry` | Registro de terminales y credenciales |

### 8.2 Modo WAL

La base de datos opera en **WAL mode** (Write-Ahead Logging) para permitir:

- Lecturas concurrentes mientras se escribe
- Mejor rendimiento en escritura
- Recuperación ante caídas eléctricas

```
file:pos_terminal.db?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON
```

### 8.3 Pool de conexiones

```go
db.SetMaxOpenConns(1)       // SQLite soporta un escritor a la vez
db.SetMaxIdleConns(1)
db.SetConnMaxLifetime(time.Hour)
```

---

## 9. Sincronización

### 9.1 Protocolo de sincronización

```
Terminal                                    Servidor
   │                                           │
   ├─── GET /api/pos/products ──────────────▶  │  (cada sync_interval)
   │◀── 200 JSON[] productos ────────────────  │
   │                                           │
   ├─── GET /api/pos/customers ─────────────▶  │
   │◀── 200 JSON[] clientes ────────────────  │
   │                                           │
   ├─── POST /api/pos/sync/sales ───────────▶  │  (ventas pendientes)
   │   body: [{local_id, items, payments, ...}] │
   │◀── 200 {synced_ids, remote_ids} ────────  │
   │                                           │
   ├─── POST /api/pos/sync/turns ───────────▶  │  (turnos cerrados)
   │◀── 200 {status: "ok"} ─────────────────  │
   │                                           │
```

### 9.2 Estrategia de reintentos

| Intento | Backoff | Acción |
|---------|---------|--------|
| 1 | 5s | Reintento inmediato |
| 2 | 15s | Reintento corto |
| 3 | 60s | Reintento medio |
| 4 | 300s | Reintento largo |
| 5 | 900s | Último intento |

Después de 5 intentos fallidos, la venta queda en estado `failed` y requiere intervención manual.

### 9.3 Resolución de conflictos

- **Ventas offline**: Gana la primera sincronización exitosa (`remote_id` es asignado por el servidor)
- **Productos/clientes**: Siempre gana la versión del servidor central
- **Turnos**: No se pueden cerrar turnos duplicados (validación por `terminal_id + opened_at`)

---

## 10. Asistente IA del POS

### 10.1 Funcionalidades

El módulo incluye un asistente IA local (`internal/pos/ai.go`) que opera sin conexión a APIs externas:

| Consulta | Respuesta |
|----------|-----------|
| `sugerir`, `recomendar` | Productos complementarios basados en el carrito |
| `descuento`, `promocion` | Sugerencia de descuento por monto o volumen |
| `pago`, `cobrar` | Sugerir división de pago para montos altos |
| `devolucion`, `cambio` | Recordatorio de política + requiere supervisor |
| `impresora`, `fiscal` | Pasos de verificación de impresora fiscal |
| `cliente`, `ayuda` | Orientación general de servicio |

### 10.2 Arquitectura del asistente

```
AIAssistant
├── sessions[]          ← Sesiones por terminal+usuario
├── History[]AIMessage  ← Historial de conversación
└── Context             ← Estado actual del carrito
```

### 10.3 Limpieza de sesiones

Las sesiones inactivas se limpian automáticamente cada 30 minutos (máximo 2 horas de inactividad).

---

## 11. Solución de problemas

### 11.1 El terminal no inicia

**Síntolo**: Error al iniciar "missing required config fields"

**Solución**:
```bash
# Verificar que las 3 variables requeridas estén definidas
echo $POS_TERMINAL_ID
echo $POS_API_KEY
echo $POS_SERVER_URL

# Si falta alguna, editar el archivo .env
```

### 11.2 La impresora no responde

**Pasos de verificación**:
1. Verificar conexión física (cable RS-232 o USB-serie)
2. Verificar puerto en configuración (`POS_PRINTER_PORT`)
3. Verificar baud rate (`POS_BAUD_RATE` — Epson usa 115200)
4. Ejecutar diagnóstico:
   ```bash
   # El agente fiscal puede consultar estado
   # Código de estado S1 indica el problema específico
   ```
5. Revisar papel y memoria fiscal

### 11.3 Ventas no se sincronizan

**Verificar**:
```bash
# 1. Conectividad e identidad de la caja (debe responder 200 con success=true)
curl -s -H "X-API-Key: $POS_API_KEY" -H "X-Terminal-ID: $POS_TERMINAL_ID" \
  "$POS_SERVER_URL/api/pos/ping"

# 2. Si responde 401: key inactiva o inexistente. Si responde 403: el
#    terminal_id no corresponde a la caja dueña de esa key.

# 3. Cola de sincronización
sqlite3 pos_terminal.db "SELECT * FROM sync_queue WHERE attempts > 0;"
```

### 11.4 Error "SQLite database is locked"

**Causa**: Acceso concurrente excede el límite de SQLite (1 escritor).

**Solución**:
- El sistema usa WAL mode y timeout de 5s (`_busy_timeout=5000`)
- Si persiste, verificar que no haya otro proceso usando el archivo `.db`
- En último caso, reiniciar el terminal

### 11.5 Memoria fiscal llena

**Síntoma**: Impresora rechaza facturas, código de error `0x6C`.

**Solución**:
1. Ejecutar cierre Z (Reporte Z) desde el panel o la impresora
2. Verificar que la memoria no esté realmente llena (respaldo y liberación)
3. Contactar al proveedor de la impresora para gestión de memoria fiscal

### 11.6 Ventas offline exceden el límite

**Síntoma**: `max_offline_sales reached`

**Solución**:
- Reducir `POS_MAX_OFFLINE_SALES` o sincronizar manualmente
- Verificar conectividad con el servidor central
- Revisar logs: `tail -f ../data/pos.log`

---

## 12. Seguridad

| Aspecto | Implementación |
|---------|---------------|
| Autenticación | API key + terminal vinculado (`X-API-Key` + `X-Terminal-ID`) |
| Datos en tránsito | HTTPS recomendado para `POS_SERVER_URL` |
| Datos en reposo | SQLite con permisos de archivo restringidos |
| Logs | Sin datos sensibles (no se registran API keys) |
| Impresora | Acceso directo al puerto serie, sin red |

---

## 13. Logs

```
../data/pos.log
```

Niveles registrados: `INFO`, `WARN`, `ERROR`

Ejemplo:
```
2026-10-07 08:30:15 [INFO] Terminal TERMINAL-001 iniciado
2026-10-07 08:30:16 [INFO] SQLite inicializado en ../data/pos_terminal.db
2026-10-07 08:30:17 [INFO] Conectando a https://erp.ejemplo.com
2026-10-07 08:30:18 [INFO] Sincronización exitosa: 245 productos
2026-10-07 08:30:20 [WARN] Impresora no disponible en COM1
```

---

## 14. Ver también

- [Plan de implementación](docs/PLAN.md) — Estado detallado de cada componente
- [Bitácora de desarrollo](docs/BITACORA.md) — Registro de cambios y decisiones
- [Documentación ERPGo](../../../docs/) — Documentación del sistema central
- [Módulos Futuros](../../../docs/MODULOS-FUTUROS.md) — Roadmap de funcionalidades POS

---

## 15. Contacto

¿Instalación, capacitación o desarrollo a medida? Con gusto te atendemos:

- **Marcos Espinoza** — representante de **Orcanet1724 C.A.**
- Celular/WhatsApp: **0412-935-5997**
- Correo: **orcanet1724@gmail.com**

ERPGo y su POS son libres (GPLv3). Usado a diario en nuestros propios negocios
—cárnicos, textil y servicios tecnológicos—: esa es la garantía de que el
proyecto se mantiene, y al ser libre, cualquiera puede aportar.