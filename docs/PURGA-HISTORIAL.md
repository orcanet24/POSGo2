# Purga de historial POSGo2 — PREPARADA, pendiente de aprobación del dueño

Estado: **NADA de esto se ha ejecutado ni empujado.** El commit de higiene
(d726c0f) solo retiró los archivos del índice: **el historial del remoto
sigue conteniendo** las bases con PII (`data/*.db*`), las claves de
cifrado (`data/*.key`), `config.json` con la API key `erpgo-pos-main-key-2026`
y los respaldos `.rar`. Quien tenga el repositorio puede
`git checkout <commit-viejo> -- data/pos_centro.db` hoy mismo.

## Por qué espera

El dueño pidió explícitamente: «sí, pero avísame antes de empujar la
purga». Reescribir historia es lo único que borra de verdad, y rompe a
todos los clones existentes (cada caja con clon debe re-clonar o hacer
`reset --hard` contra el nuevo árbol —por eso las CAJAS SE DEPLOYAN CON
BINARIO, no con git pull—).

## Orden correcto (la rotación va PRIMERO: la clave ya está filtrada)

1. **Rotar la API key del ERP** (esto NO requiere purga y hay que hacerlo sí o sí):
   - ERP → Administración → POS → generar clave nueva (o `api_keys` en la
     base de la empresa), asignarla a cada sucursal.
   - Actualizar `config.json` de cada terminal con la clave nueva y
     reiniciar el servicio (`POSERVICIO.bat` / el lanzador de la caja).
   - Verificar una venta sincronizada por caja.
   - **Desactivar** `erpgo-pos-main-key-2026` (`is_active=0`) solo cuando
     todas las cajas respondan con la nueva.
   - Rotar además: cualquier contraseña de MySQL/backup que apareciera en
     los `.rar`/`.db` del repo, y regenerar las `<db>.key` de fieldcrypt
     si alguien pudo clonar el repo (la key vieja descifra respaldos viejos).
2. **Purga con git filter-repo** (desde una copia fresca, sin worktree sucio):
   ```powershell
   cd C:\Proyectos\GO\POSGo2
   git clone --mirror . ..\POSGo2-mirror-purga   # opcional: respaldo del espejo ANTES
   winget install GitFilterRepo  # o: pip install git-filter-repo
   git filter-repo --invert-paths `
     --path data/ --path-glob 'data_old_*/' --path BackUp/ --path .e2e/ `
     --path .freebuff/ `
     --path-glob '*.exe' --path-glob '*.db' --path-glob '*.db-wal' --path-glob '*.db-shm' `
     --path-glob '*.key' --path-glob '*.log' --path-glob '*.rar' `
     --path config.json --path config_centro.json --path config_maracaibo.json `
     --path fresh.db --path _nul
   ```
   `filter-repo` elimina el remoto por seguridad; volver a añadirlo:
   ```powershell
   git remote add origin https://github.com/orcanet24/POSGo2.git
   git push --force origin main    # ← ESTE es el paso que exige el aviso al dueño
   ```
3. **Avisar en el equipo**: todo clon viejo debe descartarse (re-clonar);
   GitHub KEEPALIVE: los objects purgados quedan en caché del fork/PR
   hasta que soporte los expulsa — tras el force-push, pedir a GitHub el
   "support removal" del push viejo si hubo fork.
4. Comprobar: `git log --all --oneline -- data/ config.json` → vacío;
   tamaño `.git` → de ~108 MB a decenas de MB.

## Riesgo asumido y anotado

- Pierden su historia los archivos purgados (son datos de caja, no código:
  aceptado por el dueño al autorizar la higiene).
- Los commits previos de código NO se tocan (filter-repo reescribe hashes
  de toda la cadena: es normal; los tags/PRs apuntarán a los viejos hasta
  que el remoto los re-sincronice).
