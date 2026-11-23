# Purga de historial POSGo2 — EJECUTADA 2026-11-23 (quedan 3 tareas humanas)

## Estado

La reescritura se corrió y se empujó el 2026-11-23 de mañana, tras el aviso
explícito al dueño (condición que él puso: «avísame antes de empujar la
purga») y su «continúa».

- `git filter-repo` eliminó de TODA la historia: `data/`, `data_old_*/`,
  `BackUp/`, `.e2e/` (incluido el directorio de datos de MySQL), `.freebuff/`,
  `*.exe`, `*.db(-wal/-shm)`, `*.key`, `*.log`, `*.rar`, `config.json`,
  `config_centro.json`, `config_maracaibo.json`, `fresh.db`, `_nul` y un
  .tmp olvidado en `grpc/`.
- Verificación: `git log --all --name-only` sobre esos patrones = **0**
  caminos; `.git` pasó de 108,6 MB a **6,9 MB**; los archivos siguen en el
  disco de la máquina (las bases y configs de las cajas locales no se
  tocaron); árbol de trabajo limpio.
- El remoto `origin/main` quedó forzado al nuevo árbol (6d78932 → 2499d36).

## Respaldo del historial ORIGINAL (no borrar hasta completar lo de abajo)

`C:\Proyectos\GO\POSGo2-ORIGEN-RESPALDO.git` — clon `--mirror` de la historia
vieja (108,7 MB). Contiene TODO lo sensible (PII, claves). Reglas:

- **NUNCA** subirlo a ningún remoto.
- Cuando la rotación de claves esté completa y verificada, se DESTRUYE
  (borrado seguro del directorio). Hasta entonces es el paracaídas por si
  la reescritiva hubiera perdido algo.

## Las 3 tareas que siguen pendientes del dueño

1. **ROTAR LA API KEY `erpgo-pos-main-key-2026` — sigue siendo urgente.**
   La purga borra el pasado, no des-venena lo ya copiado: el repo fue
   accesible con esa clave dentro durante meses. Pasos (se hacen en TU
   ERP productivo, no desde este repo):
   - ERP → Administración → POS → generar clave nueva por sucursal;
     actualizar el `config.json` de cada caja (o su env `POS_API_KEY`);
     verificar una venta sincronizada por caja; SOLO ENTONES dar de baja
     la vieja (`is_active=0` en `api_keys`).
   - Regenerar las `<db>.key` de fieldcrypt en cada caja si alguien pudo
     clonar el repo (la clave vieja descifra los respaldos viejos).
   - Cambiar cualquier contraseña de MySQL/backup que viviera en los
     `.rar`/`.db` purgados.
2. **El ref del PR #1 en GitHub.** `refs/pull/1/*` es ajeno a la
   reescritura: si el PR #1 sigue publicado, SUS commits viejos (con datos)
   siguen servibles por ese ref. Borrar el PR desde la interfaz de GitHub
   (Settings → no borra refs; hay que cerrar/eliminar el PR o abrir ticket
   a GitHub Support pidiendo «remove cached objects for pushed-away
   commits», con el SHA viejo `6d78932...` si aún no hicieron GC).
3. **Re-clonar en todas las máquinas** que tengan un clone viejo del repo:
   un `git pull` en ellos fusionaría la historia vieja de vuelta. Lo
   correcto: descartar el clone y `git clone https://github.com/orcanet24/POSGo2.git`.
   (Para desplegar cajas usar el binario compilado, nunca `git pull`.)

## Comprobación rápida de que la purga se sostuvo

```powershell
git clone https://github.com/orcanet24/POSGo2.git $env:TEMP\poscheck
cd $env:TEMP\poscheck
git log --all --name-only --pretty=format: | Select-String -Pattern '\.db$|\.key$|^data/|config\.json$'
# (debe no imprimir NADA)
```
