# Informe de producto — POSGo (2026-11-28)

Evaluación pedida: ¿está POSGo listo para venderse como producto comercial?
Este informe responde con evidencia ejecutada en esa fecha, no con planes.

## Veredicto en una línea

**POSGo es un producto funcional en su núcleo (~80 %) y todavía NO está listo
para venta general.** Lo que falta no es la caja: es la operación alrededor de
la caja (respaldo, instalación, impresoras físicas, devoluciones). Con esos
cinco puntos cerrados sí se puede vender.

Lo que existe es real y está probado: se cobró en vivo contra ERPGo, se apagó el
ERP a mitad de la jornada y la caja siguió vendiendo y sincronizó sola al
volver la red, con facturas y controles fiscales correctos y sin duplicados.

## Qué se verificó el 2026-11-28

| Comprobación | Resultado |
|---|---|
| `go build ./...` | OK |
| `go vet ./...` | OK |
| `go test ./...` | **85 pruebas, todas en verde** |
| Venta en vivo contra ERPGo | 3 ventas: 1 en línea (factura 1000) y 2 con el ERP apagado (1001, 1002) sincronizadas al reconectar, sin duplicar |
| Ticket fiscal con gravado + exento | Impreso completo: `G16` y `EX`, base exenta y total correctos |
| Número fiscal desde el simulador | Leído del cierre (`0|Factura 6|…`), ya no se declara «no emitido» en falso |
| IVA del producto en el POS | Corregido: la tasa viaja desde `product_vat`, no desde el `tax` heredado |
| `go.mod` sin `replace ..` | El módulo compila sin el vecino `../ERPGo`; era vestigial y bloqueaba construir en otra máquina |

## Por área

Porcentaje = juicio de producto, no métrica automática.

| Área | Estado | Nota |
|---|---|---|
| Venta en mostrador (carrito, multi-pago, descuentos, IVA/IGTF, cliente) | 95 % | Probado en vivo y por pruebas |
| Offline + sincronización | 95 % | Corte de red real, cola con backoff, turnos antes que ventas, idempotencia |
| Turnos y arqueo | 90 % | Apertura, cierre, declaración de efectivo/tarjeta, pruebas propias |
| Catálogo, clientes, perfiles, PII cifrada | 85 % | Cifrado en reposo con pruebas de purga forense |
| Impresora fiscal | 55 % | Drivers de 4 marcas; **sólo verificado contra el simulador**, no contra hardware |
| Devoluciones / notas de crédito | 15 % | Hay autorización de supervisor y los drivers saben abrir NC; **no hay flujo de devolución en la caja** |
| Operación (respaldo, log, instalación, actualización) | 20 % | No hay respaldo automático, ni rotación de log, ni instalador |
| Seguridad local | 70 % | Sesión + Host/Origin en lo que muta; lecturas sin guarda |
| Distribución del binario | 40 % | `INICIAR.bat` compila con Go instalado; sin instalador ni servicio |

## Bloqueantes para salir al mercado (P0)

1. **No existe respaldo ni restauración de la base de la caja.**
   Evidencia: no hay una sola referencia a copia de seguridad en el código
   (`grep -rn "backup\|VACUUM INTO\|\.bak" --include=*.go`) y `data/` sólo
   contiene la base, el WAL y la clave. Un disco que falla se lleva el historial
   completo. Hace falta copia automática diaria a una carpeta/segundo disco,
   botón de restaurar y una prueba que lo cubra.

2. **El log crece sin límite.**
   `main.go:176` escribe en `pos.log` en modo anexar con `io.MultiWriter`, sin
   rotación. En un año de caja son cientos de MB. Hace falta rotación por tamaño
   y retención (por ejemplo 10 MB × 5 archivos).

3. **Las impresoras fiscales reales no están verificadas.**
   `internal/fiscalprinter` son ~4.100 líneas para Epson, Hasar, Bixolon y
   TFHKA, con pruebas de protocolo (tramas), no de hardware. Lo único verificado
   de punta a punta es el simulador. Antes de vender hay que probar, por modelo:
   apertura, ítem gravado, ítem exento, pago, cierre con número, reimpresión de
   copia no fiscal y anulación. Sin esa matriz, el primer cliente con una
   impresora distinta es una devolución.

4. **La caja no sabe hacer una devolución.**
   Existe `/api/auth/supervisor` (autoriza) y los drivers abren nota de crédito,
   pero no hay flujo de devolución que emita el documento fiscal, ajuste
   inventario y caja, y lo sincronice. Es la primera función que pide un
   comercio en la segunda semana.

5. **No hay instalador para el cliente final.**
   `INICIAR.bat` compila con `go build`: exige Go en la caja del cliente. Hace
   falta un binario Windows firmado, con instalador (o ZIP con script de
   servicio), arranque automático y una guía de dos páginas.

6. **La clave de cifrado vive junto a la base.**
   `data/*.key` al lado de `pos.db`: quien se lleve el equipo se lleva ambos.
   Hay que definir custodia (passphrase al arrancar o almacén del sistema) y,
   sobre todo, **respaldar la clave**: sin ella la base es ilegible.

## Importantes, no bloqueantes (P1)

7. **Lecturas sin sesión.** `/api/sale` (lista de ventas del día), `/api/products`,
   `/api/config` y `/api/status` responden sin `X-POS-Session`. Están en loopback
   y las mutaciones sí están guardadas, pero cualquier proceso local lee nombres
   de clientes y totales. Envolverlas con `requireLocalSession` una vez
   confirmado que la UI manda el token en todas sus llamadas.
8. **Cola offline sin techo ni aviso.** El backoff existe, pero no hay límite ni
   alerta visible cuando hay cientos de ventas pendientes. Un aviso en cabecera
   («N pendientes, última hace X») evita el susto.
9. **Sin canal de actualización.** El esquema migra de forma idempotente
   (probado), pero no hay mecanismo para actualizar el binario en 20 cajas.
10. **Diagnóstico remoto opcional.** Exportar un ZIP con log + configuración
    (sin claves) para soporte.

## Fuera de alcance para la primera venta (P2)

Crédito al cliente (fiado), promociones, multi-sucursal en una caja, facturación
digital desde el POS, integración con balanzas.

## Criterio de salida

Se puede vender cuando, en una máquina limpia y con una impresora física:

- [ ] Se instala sin Go y arranca solo tras reiniciar.
- [ ] Vende con red, vende sin red y sincroniza al volver, sin duplicar.
- [ ] Emite factura fiscal con número en la impresora del cliente.
- [ ] Hace una devolución con nota de crédito y cuadra el arqueo.
- [ ] Restaura un respaldo del día anterior y la caja sigue operando.
- [ ] 8 horas de caja continua sin fugas de memoria ni bloqueos.

## Lo que este informe NO verificó

- Ninguna impresora física (sólo el simulador).
- Instalación en un equipo limpio sin Go (hoy no es posible sin compilar).
- Concurrencia de varias cajas contra el mismo ERP durante horas.
- Resistencia a corte de energía eléctrica en medio de un cobro (WAL de SQLite
  ayuda, pero no se probó tirando el cable).
