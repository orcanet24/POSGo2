package sqlite2

// fieldcrypt.go — cifrado real de campos sensibles de la SQLite local.
//
// El POS corre en la caja con acceso directo al archivo .db; si roban o
// clonan el disco, todo lo que esté en claro viaja con él. Antes existía un
// "dbKey" hardcodeado pasado como _key= al driver modernc, que lo ignoraba:
// cifrado declarado, no implementado. Esto es el reemplazo honesto.
//
// Estrategia: AES-256-GCM sobre las columnas que contienen PII o datos de
// tarjetas, con nonce aleatorio por valor. El archivo completo NO queda
// cifrado (eso exigiría SQLCipher+cgo, incompatible con CGO_ENABLED=0): los
// nombres de tablas, montos, totales y el catálogo quedan en claro por ser
// necesarios para la operación offline y la reimpresión fiscal. Lo cifrado es
// exactamente lo que no puede filtrarse: datos de contacto de clientes y
// referencias de pago.
//
// La clave (32 bytes) se genera una vez por máquina y se guarda sellada con
// Windows DPAPI en "<db>.key" — la misma primitiva que protege la API key en
// config. Un .db + .key copiados a otra estación o cuenta no descifran nada.
// En plataformas sin DPAPI (solo desarrollo) el archivo queda en base64
// simple; no instalar así en producción.
//
// Los valores se marcan con el prefijo "enc:v1:". Un valor sin ese prefijo se
// trata como dato heredado en claro y se devuelve tal cual al leer: una
// instalación existente sigue operando aunque la migración esté pendiente, y
// la migración (idempotente) los cifra al abrir.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"

	"erpgo-pos/config"
)

// fieldEncPrefix marca un valor ya cifrado en la base.
const fieldEncPrefix = "enc:v1:"

// fieldCipher envuelve AES-256-GCM para cifrar/descifrar campos individuales.
type fieldCipher struct {
	aead cipher.AEAD
}

// newFieldCipher construye el cifrador a partir de una clave de 32 bytes.
func newFieldCipher(key []byte) (*fieldCipher, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("gcm: %w", err)
	}
	return &fieldCipher{aead: aead}, nil
}

// encrypt cifra un valor. Vacío → vacío (no hay nada que proteger y no
// ensuciamos la base). Un valor ya prefijado se devuelve tal cual: cifrar dos
// veces rompería la migración idempotente.
func (f *fieldCipher) encrypt(plain string) (string, error) {
	if plain == "" || strings.HasPrefix(plain, fieldEncPrefix) {
		return plain, nil
	}
	nonce := make([]byte, f.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("nonce: %w", err)
	}
	// Seal antepone el nonce al ciphertext: nonce||ct, todo en base64.
	sealed := f.aead.Seal(nonce, nonce, []byte(plain), nil)
	return fieldEncPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// decrypt devuelve el valor en claro. Un valor sin el prefijo "enc:v1:" es un
// dato heredado en claro y se devuelve sin tocar (ver migración en Open).
// Un valor prefijado que no descifra es corrupción o clave ajena: error
// explícito, nunca texto cifrado devuelto como si fuera claro.
func (f *fieldCipher) decrypt(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, fieldEncPrefix) {
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, fieldEncPrefix))
	if err != nil {
		return "", fmt.Errorf("campo cifrado ilegible: %w", err)
	}
	ns := f.aead.NonceSize()
	if len(raw) < ns {
		return "", fmt.Errorf("campo cifrado ilegible: demasiado corto")
	}
	plain, err := f.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("campo cifrado corrupto o clave incorrecta: %w", err)
	}
	return string(plain), nil
}

// loadOrCreateFieldKey lee la clave de campos de keyPath, o la genera la
// primera vez. La clave se guarda sellada con DPAPI: solo la misma cuenta de
// Windows en la misma máquina puede abrirla.
func loadOrCreateFieldKey(keyPath string) ([]byte, error) {
	raw, err := os.ReadFile(keyPath)
	if err == nil {
		plain, uerr := config.UnprotectSecret(strings.TrimSpace(string(raw)))
		if uerr != nil {
			return nil, fmt.Errorf("abriendo clave de campos %s: %w", keyPath, uerr)
		}
		key, derr := base64.StdEncoding.DecodeString(plain)
		if derr != nil || len(key) != 32 {
			return nil, fmt.Errorf("clave de campos inválida en %s", keyPath)
		}
		return key, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("leyendo clave de campos: %w", err)
	}

	// Primera ejecución en esta estación: generamos y sellamos.
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generando clave de campos: %w", err)
	}
	sealed, err := config.ProtectSecret(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		return nil, fmt.Errorf("sellando clave de campos: %w", err)
	}
	if err := os.WriteFile(keyPath, []byte(sealed+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("escribiendo clave de campos: %w", err)
	}
	return key, nil
}

// encryptField cifra un valor con la clave de la base; error si la base se
// abrió sin cifrador (no debería ocurrir: Open falla antes).
func (l *LocalDB) encryptField(plain string) (string, error) {
	if l.enc == nil {
		return "", fmt.Errorf("cifrador de campos no inicializado")
	}
	return l.enc.encrypt(plain)
}

// decryptField descifra un valor con la clave de la base.
func (l *LocalDB) decryptField(stored string) (string, error) {
	if l.enc == nil {
		return "", fmt.Errorf("cifrador de campos no inicializado")
	}
	return l.enc.decrypt(stored)
}

// encryptedColumns lista las columnas que se cifran a nivel de campo. RIF y
// nombre de cliente quedan en claro: son la clave de búsqueda (LIKE) y el
// identificador fiscal que la impresora y el cierre necesitan leer.
var encryptedColumns = []struct{ table, column string }{
	{"customers", "address"},
	{"customers", "phone"},
	{"customers", "email"},
	{"sale_payments", "reference"},
	{"turn_payments", "reference"},
}

// migrateFieldEncryption cifra los valores heredados en claro de las columnas
// listadas. Idempotente: solo toca valores sin prefijo "enc:v1:", así que se
// puede ejecutar en cada arranque sin costo más allá de una consulta por
// columna.
//
// QUÉ PASA SI FALLA: Open() trata el error como fatal. Antes este comentario
// decía "best-effort: se reporta pero no impide operar la caja", y esa era
// justo la forma en que el cifrado llevaba declarado sin estar conectado:
// nadie llamaba a la función y nadie se enteraba. Preferimos una caja que no
// arranca y lo dice, a una que vende con la PII del cliente en claro en el
// disco sin avisar nunca.
//
// Si se cifró algo, al final se purga el archivo: sin VACUUM + checkpoint,
// las páginas viejas (con la PII en claro) siguen recuperables forensemente
// en el .db y el -wal hasta que la reescritura las sobrescribe.
//
// QUÉ SE DEJA EN CLARO A PROPÓSITO: pos_profiles.password_hash. Es una
// derivación PBKDF2 irreversible (no es la contraseña) y cifrarla obligaría a
// descifrar dentro del SQL para poder compararla, rompiendo la validación
// offline. Los totales y el catálogo también quedan en claro: la operación sin
// red y la reimpresión necesitan leerlos sin clave.
func (l *LocalDB) migrateFieldEncryption() error {
	purged := false
	for _, col := range encryptedColumns {
		type pending struct {
			rowid int64
			value string
		}
		var todo []pending

		rows, err := l.db.Query(fmt.Sprintf(
			`SELECT rowid, %s FROM %s WHERE %s != '' AND %s NOT LIKE '%s%%'`,
			col.column, col.table, col.column, col.column, fieldEncPrefix))
		if err != nil {
			return fmt.Errorf("migración %s.%s: leer: %w", col.table, col.column, err)
		}
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.rowid, &p.value); err != nil {
				rows.Close()
				return fmt.Errorf("migración %s.%s: scan: %w", col.table, col.column, err)
			}
			todo = append(todo, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("migración %s.%s: %w", col.table, col.column, err)
		}
		if len(todo) == 0 {
			continue
		}

		// Cerramos los rows antes de escribir: el pool tiene un solo
		// conector (SQLite) y una query abierta bloquearía el update.
		stmt, err := l.db.Prepare(fmt.Sprintf(
			`UPDATE %s SET %s = ? WHERE rowid = ?`, col.table, col.column))
		if err != nil {
			return fmt.Errorf("migración %s.%s: preparar: %w", col.table, col.column, err)
		}

		for _, p := range todo {
			sealed, err := l.encryptField(p.value)
			if err != nil {
				stmt.Close()
				return fmt.Errorf("migración %s.%s: cifrar: %w", col.table, col.column, err)
			}
			if _, err := stmt.Exec(sealed, p.rowid); err != nil {
				stmt.Close()
				return fmt.Errorf("migración %s.%s: escribir: %w", col.table, col.column, err)
			}
		}
		// Cerrar el stmt antes del VACUUM: con MaxOpenConns(1) una
		// sentencia preparada puede retener el único conector.
		if err := stmt.Close(); err != nil {
			return fmt.Errorf("migración %s.%s: cerrar stmt: %w", col.table, col.column, err)
		}
		purged = true
	}

	if purged {
		// VACUUM reconstruye el archivo sin páginas libres (ahí quedan
		// los valores en claro previos) y el checkpoint trunca el WAL.
		if _, err := l.db.Exec(`VACUUM`); err != nil {
			return fmt.Errorf("migración: purgar páginas: %w", err)
		}
		if _, err := l.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return fmt.Errorf("migración: truncar WAL: %w", err)
		}
	}
	return nil
}
