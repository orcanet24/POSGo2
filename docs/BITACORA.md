# Bitácora de Desarrollo — ERPGo POS

**Bitácora de desarrollo del módulo POS (Punto de Venta) para ERPGo.**

---

## 2026-10-07 — Sprint de Documentación Inicial

### Avances
- Creación de la estructura de documentación del proyecto POS
- Análisis completo de código fuente existente:
  - `config/config.go` — 239 líneas de carga y validación de configuración
  - `sqlite/db.go` — 199 líneas con esquema completo SQLite (8 tablas, 17 índices)
  - `internal/pos/server.go` — 313 líneas con servidor gRPC y gestión de sesiones
  - `internal/pos/ai.go` — 311 líneas con asistente IA local
  - `internal/fiscalprinter/` — 3,905+ líneas en 8 archivos de drivers fiscales
- Generación de 3 documentos: README.md, docs/PLAN.md, docs/BITACORA.md

### Decisiones

| Decisión | Razón |
|----------|-------|
| Documentación en español | El equipo y los técnicos de instalación son hispanohablantes |
| README como documento orientado a operación | Un técnico de campo necesita instalar sin leer código |
| PLAN orientado a desarrollador | Otro dev necesita entender el estado del proyecto rápidamente |
| BITACORA como registro cronológico | Trazabilidad de decisiones y cambios |

### Estado de Componentes Detectado

| Componente | Estado | Notas |
|------------|--------|-------|
| `config/config.go` | ✅ Completo | Funcional, carga .env y JSON |
| `sqlite/db.go` | ✅ Completo | Esquema con 8 tablas, WAL mode, 17 índices |
| `internal/pos/server.go` | ✅ Parcial (85%) | Sin protoc, sin heartbeat |
| `internal/pos/ai.go` | ✅ Parcial (90%) | Basado en reglas, sin integración con ORC24 |
| `internal/fiscalprinter/driver.go` | ✅ Completo | Interfaz PrinterDriver con 11 métodos |
| `internal/fiscalprinter/factory.go` | ✅ Completo | Soporte para 4 marcas: epson, hasar, bixolon, tfhka |
| `internal/fiscalprinter/epson.go` | ✅ Completo | 870 líneas, protocolo IxBatch |
| `internal/fiscalprinter/hasar.go` | ✅ Completo | 927 líneas, protocolo IxBatch |
| `internal/fiscalprinter/bixolon.go` | ✅ Completo | 1093 líneas, protocolo IxBatch |
| `internal/fiscalprinter/agent.go` | ✅ Completo | AgentHub, registro de agentes fiscales, jobs queue |
| `cmd/main.go` | ❌ No existe | Punto de entrada del binario pendiente |
| Interfaz web | ❌ No existe | UI del terminal POS pendiente |

### Archivos Creados
- `C:/Proyectos/GO/ERPGo/POS/README.md` (21 KB)
- `C:/Proyectos/GO/ERPGo/POS/docs/PLAN.md` (18 KB)
- `C:/Proyectos/GO/ERPGo/POS/docs/BITACORA.md` (este archivo)

---

## 2026-10-07 — Análisis de Dependencias del Proyecto Padre

### Contexto
Se analizó el proyecto padre (`C:/Proyectos/GO/ERPGo`) para entender las integraciones disponibles y patrones de desarrollo establecidos.

### Hallazgos

#### Proyecto Padre (ERPGo)
- **Módulo:** `erpgow` (Go 1.26.5)
- **Dependencias clave:**
  - `glebarez/go-sqlite` v1.23.0 — SQLite alternativo
  - `gorilla/websocket` v1.5.3 — Comunicación en tiempo real
  - `golang.org/x/crypto` v0.57.0 — Utilidades criptográficas
- **110+ archivos Go** en `interfaces/web/` y `internal/`
- **Documentación:** `docs/plan-carga-documentos-fiscales.md` (623 líneas) y `docs/MODULOS-FUTUROS.md` (518 líneas)

#### Integración POS en Proyecto Padre
- `interfaces/web/pos.go` — 352 líneas con rutas POS web (`/pos/*`)
- `interfaces/web/pos_admin.go` — 781 líneas con administración de terminales, API keys, sucursales
- **Rutas POS en proyecto padre:**
  - `GET /pos` — Terminal POS web
  - `GET /pos/product/search` — Búsqueda de productos
  - `POST /pos/cart/add` / `POST /pos/cart/remove` — Gestión de carrito
  - `POST /pos/checkout` — Cobro (inserta en tabla `invoice`, `invoice_details`, `acc_transaction`)
  - `GET /pos/receipt/{id}` — Ver recibo
  - `GET /pos/shift/status` / `POST /pos/shift/open` / `POST /pos/shift/close` — Gestión de turnos

#### Orquestador (`internal/orchestrator/`)
- **orchestrator.go** — 822 líneas, puerta ÚNICA para escritura a BD
- **journal.go** — 403 líneas, cola cifrada en disco (AES-GCM)
- Garantiza: una sola puerta, orden determinista, nunca se pierde trabajo, idempotencia, auditoría obligatoria
- Patrón importante: el POS debería usar este orquestador para sus escrituras

### Decisiones

| Decisión | Razón |
|----------|-------|
| El módulo POS debe usar `orchestrator` para escrituras | Consistencia con el patrón del proyecto padre |
| SQLite POS puede usar `mattn/go-sqlite3` en lugar de `glebarez/go-sqlite` | `mattn` es más maduro y tiene mejor soporte para CGO; el replace directive en go.mod apunta al módulo padre |
| La UI POS puede reutilizar templates del proyecto padre | Ya existe `pos_terminal.html` y lógica de renderizado |
| Las rutas `/pos/*` del proyecto padre se migrarán al binario POS standalone | Desacoplar el POS del servidor central para operación offline |

### Conexiones Identificadas

```
Proyecto Padre (ERPGo)                    Módulo POS
─────────────────────                     ──────────
pos.go (checkout)        ←─────similar──── pos/server.go (recordSale)
pos_admin.go (API keys)  ←──referencia─── config/config.go (APIKey)
fiscalprinter/*          ←────reuso────── internal/fiscalprinter/*
orchestrator/*           ←──integrar───→ cola de sync y escritura
sync.go (synchronizer)   ←──referencia── sync engine pendiente
```

---

## 2026-10-07 — Diseño de Arquitectura POS Offline-First

### Decisión de Arquitectura

El POS se diseñó como un **binario standalone** que:

1. Funciona completamente offline con SQLite local
2. Se sincroniza con el servidor central cuando hay red
3. Usa su propia lógica de impresión fiscal vía `fiscalprinter`
4. Puede operar independientemente del servidor central ERPGo

### Patrones Aplicados

| Patrón | Dónde | Razón |
|--------|-------|-------|
| **Driver Pattern** | `fiscalprinter/factory.go` | Soportar múltiples marcas de impresora |
| **Interceptor Pattern** | `pos/server.go` | Autenticación gRPC transparente |
| **Repository Pattern** | `sqlite/db.go` | Abstracción de acceso a datos |
| **Queue + Worker** | `sync_queue` tabla | Reintentos de sincronización sin bloqueo |
| **Offline-First** | Arquitectura general | Operación sin dependencia de red |

### Alternativas Descartadas

| Alternativa | Razón de descarte |
|-------------|-------------------|
| POS como módulo interno del binario ERGO | No permite operación standalone |
| Sync en tiempo real (WebSocket) | Demasiado complejo para POS offline |
| JSON files en lugar de SQLite | Sin concurrencia, sin consultas, sin integridad |
| Impresión solo por servidor central | El POS puede estar sin red; necesita impresión local |

---

## 2026-10-07 — Implementación de Documentación

### Archivos Creados

1. **README.md** (21,287 bytes)
   - Descripción del proyecto POS
   - Arquitectura general con diagramas ASCII
   - Instrucción de instalación y configuración
   - Referencia completa de variables de entorno
   - Gestión de API keys
   - Integración con impresoras fiscales (4 marcas)
   - Solución de problemas (6 escenarios)
   - Seguridad y logs

2. **docs/PLAN.md** (18,134 bytes)
   - Estado detallado de 12 componentes
   - Esquema de base de datos con relaciones
   - Especificación del protocolo de sincronización
   - 6 endpoints REST documentados
   - Modelo de amenazas de seguridad
   - Roadmap de 5 fases
   - 9 decisiones de diseño (D1-D9)
   - Dependencias externas

3. **docs/BITACORA.md** (este archivo)
   - Registro cronológico de cambios
   - Decisiones y su justificación
   - Análisis de código existente
   - Estado de componentes

---

## Estado del Proyecto

| Aspecto | Estado |
|---------|--------|
| Documentación | ✅ Completa |
| Código base (config + DB + server + AI + printers) | ✅ 85% |
| Binario standalone (cmd/main.go) | ❌ Pendiente |
| UI web del terminal | ❌ Pendiente |
| Sync engine | ❌ Pendiente |
| Tests | ❌ Pendiente |
| Integración con orquestador | ❌ Pendiente |

### Próximos Pasos

1. Crear `cmd/main.go` con wiring completo
2. Implementar sync engine con backoff exponencial
3. Crear API REST cliente para comunicación con servidor
4. Desarrollar interfaz web del terminal POS
5. Agregar tests unitarios y de integración
6. Integrar con orchestrator del proyecto padre

---

## Decisiones Acumuladas

| # | Fecha | Decisión | Impacto |
|---|-------|----------|---------|
| D1 | 2026-10-07 | Documentación en español | Accesibilidad para técnicos |
| D2 | 2026-10-07 | SQLite con WAL mode | Concurrencia y performance |
| D3 | 2026-10-07 | Binario POS standalone | Operación offline |
| D4 | 2026-10-07 | Drivers fiscales reutilizados | Consistencia con proyecto padre |
| D5 | 2026-10-07 | IA local basada en reglas | Sin dependencias de red |
| D6 | 2026-10-07 | ULID para offline_id | Idempotencia garantizada |
| D7 | 2026-10-07 | API key por terminal | Autenticación simple y rotable |
| D8 | 2026-10-07 | Cola sync_queue separada | Reintentos no bloquean ventas |
| D9 | 2026-10-07 | 5 fases de implementación | Entrega incremental y medible |

---

## Notas y Lecciones Aprendidas

1. **Análisis antes de escribir código:** El proceso de documentación reveló que el 85% del código funcional ya existía. La documentación previa al desarrollo ahorra trabajo duplicado.

2. **Consistencia con el proyecto padre:** Reutilizar los drivers fiscales (`fiscalprinter/*`) y el patrón de orquestador (`orchestrator/`) mantiene coherencia arquitectónica.

3. **Offline-first como requisito no funcional:** La decisión más importante fue desde el día 1: el POS debe operar sin red. Esto condiciona toda la arquitectura (SQLite local, sync queue, ULID, etc.).

4. **Documentación como entregable:** La documentación no es un "extra" — es el mapa que permite a otro desarrollador continuar el trabajo sin el autor original.

---

*Esta bitácora se actualiza al finalizar cada sprint, avance significativo o decisión de arquitectura. Última actualización: 2026-10-07.*
