package sqlite2

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestCipher construye un cifrador con clave fija conocida.
func newTestCipher(t *testing.T) *fieldCipher {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	f, err := newFieldCipher(key)
	if err != nil {
		t.Fatalf("newFieldCipher: %v", err)
	}
	return f
}

func TestFieldCipherRoundTrip(t *testing.T) {
	f := newTestCipher(t)

	cases := []string{
		"Av. Principal, Edificio Azul, piso 4",
		"+58 414-1234567",
		"cliente@correo.com",
		"REF-88421",
		"ñ á é unicode ✔",
		"a", // mínimo no vacío
	}
	for _, plain := range cases {
		sealed, err := f.encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt(%q): %v", plain, err)
		}
		if sealed == plain {
			t.Fatalf("encrypt(%q) devolvió el valor sin cifrar", plain)
		}
		if !strings.HasPrefix(sealed, fieldEncPrefix) {
			t.Fatalf("encrypt(%q) sin prefijo %q: %q", plain, fieldEncPrefix, sealed)
		}
		got, err := f.decrypt(sealed)
		if err != nil {
			t.Fatalf("decrypt(%q): %v", sealed, err)
		}
		if got != plain {
			t.Fatalf("roundtrip = %q, want %q", got, plain)
		}
	}
}

func TestFieldCipherEmptyAndLegacy(t *testing.T) {
	f := newTestCipher(t)

	// Vacío pasa tal cual (no hay nada que proteger).
	sealed, err := f.encrypt("")
	if err != nil || sealed != "" {
		t.Fatalf("encrypt(\"\") = %q, %v; want \"\", nil", sealed, err)
	}
	got, err := f.decrypt("")
	if err != nil || got != "" {
		t.Fatalf("decrypt(\"\") = %q, %v; want \"\", nil", got, err)
	}

	// Un valor heredado sin prefijo se devuelve tal cual: una instalación
	// vieja debe seguir operando aunque la migración esté pendiente.
	legacy := "dato heredado en claro"
	got, err = f.decrypt(legacy)
	if err != nil || got != legacy {
		t.Fatalf("decrypt(legacy) = %q, %v; want %q, nil", got, err, legacy)
	}

	// Cifrar dos veces no re-cifra (idempotencia de la migración).
	once, _ := f.encrypt("x")
	twice, err := f.encrypt(once)
	if err != nil || twice != once {
		t.Fatalf("encrypt sobre valor ya cifrado lo alteró: %q -> %q", once, twice)
	}
}

func TestFieldCipherTamperAndWrongKey(t *testing.T) {
	f := newTestCipher(t)
	sealed, err := f.encrypt("dato sensible")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	// Un valor prefijado que no descifra debe dar error explícito,
	// nunca texto corrupto devuelto como si fuera claro.
	tampered := fieldEncPrefix + "AAAA" + strings.TrimPrefix(sealed, fieldEncPrefix)
	if _, err := f.decrypt(tampered); err == nil {
		t.Fatal("decrypt con ciphertext alterado no devolvió error")
	}

	// Clave distinta (otra estación): mismo resultado, error.
	other := make([]byte, 32)
	for i := range other {
		other[i] = byte(255 - i)
	}
	f2, err := newFieldCipher(other)
	if err != nil {
		t.Fatalf("newFieldCipher: %v", err)
	}
	if _, err := f2.decrypt(sealed); err == nil {
		t.Fatal("decrypt con clave ajena no devolvió error")
	}
}

// openRaw abre la base con el driver directamente, SIN LocalDB, para poder
// inspeccionar cómo quedan los bytes en disco.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_journal_mode=WAL")
	if err != nil {
		t.Fatalf("sql.Open raw: %v", err)
	}
	return db
}

func TestOpenEncryptsAtRestAndMigratesLegacy(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pos_test.db")

	// 1. Preparamos una base "heredada" con datos en claro, escritos sin
	// pasar por LocalDB (como una instalación previa a este cifrado).
	raw := openRaw(t, dbPath)
	if _, err := raw.Exec(`CREATE TABLE customers (
		rif TEXT PRIMARY KEY, name TEXT, address TEXT, phone TEXT,
		email TEXT, credit_limit REAL DEFAULT 0, last_sync DATETIME)`); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE sale_payments (
		id INTEGER PRIMARY KEY AUTOINCREMENT, sale_local_id INTEGER,
		method TEXT, amount REAL DEFAULT 0, reference TEXT)`); err != nil {
		t.Fatalf("create legacy sale_payments: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO customers (rif, name, address, phone, email)
		 VALUES ('V-123', 'Maria Perez', 'Calle 5, casa 9', '+584140001112', 'maria@x.com')`); err != nil {
		t.Fatalf("insert legacy customer: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO sale_payments (sale_local_id, method, amount, reference)
		 VALUES (1, 'card', 25.5, 'REF-9988')`); err != nil {
		t.Fatalf("insert legacy payment: %v", err)
	}
	raw.Close()

	// 2. Abrir con LocalDB: debe migrar (cifrar) los valores heredados.
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// 3. En disco los valores sensibles NO deben aparecer en claro.
	inspect := openRaw(t, dbPath)
	defer inspect.Close()
	for _, tc := range []struct{ table, column, secret string }{
		{"customers", "address", "Calle 5, casa 9"},
		{"customers", "phone", "+584140001112"},
		{"customers", "email", "maria@x.com"},
		{"sale_payments", "reference", "REF-9988"},
	} {
		var stored string
		q := "SELECT " + tc.column + " FROM " + tc.table + " LIMIT 1"
		if err := inspect.QueryRow(q).Scan(&stored); err != nil {
			t.Fatalf("leer %s.%s en disco: %v", tc.table, tc.column, err)
		}
		if strings.Contains(stored, tc.secret) {
			t.Errorf("%s.%s quedó en claro en disco: %q", tc.table, tc.column, stored)
		}
		if !strings.HasPrefix(stored, fieldEncPrefix) {
			t.Errorf("%s.%s sin prefijo cifrado en disco: %q", tc.table, tc.column, stored)
		}
	}
	// El RIF y el nombre quedan en claro a propósito (búsqueda y uso fiscal).
	var rif, name string
	if err := inspect.QueryRow(`SELECT rif, name FROM customers LIMIT 1`).Scan(&rif, &name); err != nil {
		t.Fatalf("leer rif/name: %v", err)
	}
	if rif != "V-123" || name != "Maria Perez" {
		t.Errorf("rif/name cambiaron: %q/%q", rif, name)
	}

	// 4. Por el modelo se leen en claro, como siempre.
	c, err := db.GetCustomerByRIF("V-123")
	if err != nil {
		t.Fatalf("GetCustomerByRIF: %v", err)
	}
	if c.Address != "Calle 5, casa 9" || c.Phone != "+584140001112" || c.Email != "maria@x.com" {
		t.Errorf("PII descifrada = %+v", c)
	}
	pays, err := db.GetSalePaymentsByLocalID(1)
	if err != nil {
		t.Fatalf("GetSalePaymentsByLocalID: %v", err)
	}
	if len(pays) != 1 || pays[0].Reference != "REF-9988" {
		t.Errorf("payments = %+v", pays)
	}

	// 5. Purga forense: tras la migración, la PII en claro no debe
	// aparecer NI en los bytes crudos del .db ni en el -wal (las páginas
	// viejas quedarían recuperables sin VACUUM + checkpoint).
	db.Close() // cerramos para que el WAL se checkpointee al archivo
	for _, f := range []string{dbPath, dbPath + "-wal"} {
		rawBytes, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			continue // -wal puede no existir tras el checkpoint
		}
		if err != nil {
			t.Fatalf("leer %s: %v", f, err)
		}
		for _, secret := range []string{"Calle 5, casa 9", "+584140001112", "maria@x.com", "REF-9988"} {
			if strings.Contains(string(rawBytes), secret) {
				t.Errorf("PII en claro recuperable en %s: %q", f, secret)
			}
		}
	}
}

func TestWriteEncryptsAndPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pos_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db.UpsertCustomer(Customer{
		RIF: "V-789", Name: "Juan Lopez",
		Address: "Urb. Norte, apto 3", Phone: "+584241112233", Email: "juan@y.com",
	}); err != nil {
		t.Fatalf("UpsertCustomer: %v", err)
	}
	if _, err := db.CreateSale(
		Sale{TerminalID: "caja-01", CustomerRIF: "V-789", Status: "pending"},
		nil,
		[]SalePayment{{Method: "card", Amount: 10, Reference: "AUTH-555"}},
	); err != nil {
		t.Fatalf("CreateSale: %v", err)
	}
	db.Close()

	// Reabrir: la clave se recarga del .key y lo escrito se lee igual.
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	c, err := db2.GetCustomerByRIF("V-789")
	if err != nil {
		t.Fatalf("GetCustomerByRIF tras reopen: %v", err)
	}
	if c.Address != "Urb. Norte, apto 3" || c.Phone != "+584241112233" {
		t.Errorf("PII tras reopen = %+v", c)
	}

	// Y en disco sigue cifrado.
	inspect := openRaw(t, dbPath)
	defer inspect.Close()
	var stored string
	if err := inspect.QueryRow(`SELECT address FROM customers LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("inspect address: %v", err)
	}
	if !strings.HasPrefix(stored, fieldEncPrefix) || strings.Contains(stored, "Urb. Norte") {
		t.Errorf("address en disco no cifrada: %q", stored)
	}
}

// TestKeyFileCreatedAndReused fija la CONVENCIÓN del archivo de clave.
//
// La prueba esperaba "pos_test.key" mientras Open() creaba "<db>.key"
// (pos_test.db.key): dos nombres y, por tanto, dos claves posibles en la
// misma estación. Se decide UNA convención, la que el código ya usaba y la
// que está documentada en fieldcrypt.go: la clave vive junto a la base y se
// llama como ella + ".key". Ventajas: una copia de la base arrastra su propia
// clave (y sigue sin descifrar fuera de la estación, porque está sellada con
// DPAPI), y no se pueden mezclar claves de distintas bases del mismo directorio.
func TestKeyFileCreatedAndReused(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pos_test.db")
	keyPath := dbPath + ".key"

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	db.Close()

	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("el archivo de clave no se creó en la convención <db>.key: %v", err)
	}
	first, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("leer .key: %v", err)
	}

	// Reabrir no debe regenerar la clave (si lo hiciera, los datos
	// previos quedarían ilegibles).
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	db2.Close()
	second, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("leer .key tras reopen: %v", err)
	}
	if string(first) != string(second) {
		t.Error("la clave se regeneró al reabrir; los datos previos serían ilegibles")
	}

	// Y el nombre antiguo NO debe existir: dos claves conviviendo es
	// precisamente el defecto que se corrigió.
	if _, err := os.Stat(filepath.Join(dir, "pos_test.key")); err == nil {
		t.Error("se creó además un 'pos_test.key': la convención debe ser una sola")
	}
}

func TestMigrationIdempotent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "pos_test.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db.UpsertCustomer(Customer{
		RIF: "J-000", Name: "Empresa X",
		Address: "Zona Industrial", Phone: "0212-1234567", Email: "x@empresa.com",
	}); err != nil {
		t.Fatalf("UpsertCustomer: %v", err)
	}
	db.Close()

	// Cada reopening ejecuta migrateFieldEncryption otra vez; no debe
	// re-cifrar valores ya cifrados ni fallar.
	for i := 0; i < 2; i++ {
		db, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen %d: %v", i, err)
		}
		c, err := db.GetCustomerByRIF("J-000")
		if err != nil {
			t.Fatalf("get %d: %v", i, err)
		}
		if c.Address != "Zona Industrial" || c.Phone != "0212-1234567" || c.Email != "x@empresa.com" {
			t.Fatalf("reopen %d: datos alterados = %+v", i, c)
		}
		db.Close()
	}
}
