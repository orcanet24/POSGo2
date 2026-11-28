package main

// main_test.go — pruebas de los endpoints locales: candado de sesión (F),
// login offline (F-11), reimpresión (F-10) y dinero del cobro (F-12/F-13).
//
// No se levanta un ERP: el AuthClient apunta a un puerto donde nadie escucha,
// que es exactamente el escenario que la auditoría encontró inexistente
// ("sin ERP no hay login"). Con eso se comprueba el fallback local de verdad.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"erpgo-pos/config"
	"erpgo-pos/fiscal"
	grpc2 "erpgo-pos/grpc2"
	sqlite2 "erpgo-pos/sqlite"
)

type testPOS struct {
	pos    *POS
	mux    *http.ServeMux
	writer *sessionStore
}

func newTestPOS(t *testing.T) *testPOS {
	t.Helper()

	db, err := sqlite2.Open(filepath.Join(t.TempDir(), "pos_test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := &config.Config{
		Tenant: "default", TerminalID: "caja-test", BranchID: 3, BranchName: "Centro",
		ServerURL: "http://127.0.0.1:1", APIKey: "k", LogPath: filepath.Join(t.TempDir(), "pos.log"),
		IGTFRate: 0.03, SyncInterval: 30, CatalogInterval: 900, RequestTimeout: 5,
	}
	db.SetTerminalInfo(cfg.TerminalID, cfg.BranchID)

	p := &POS{
		config:    cfg,
		db:        db,
		auth:      grpc2.NewAuthClient(cfg.ServerURL, cfg.APIKey, cfg.Tenant, cfg.TerminalID),
		sessions:  newSessionStore(time.Hour),
		startedAt: time.Now(),
	}
	// Worker sin cliente: SyncNow sale inmediatamente, como una caja sin red.
	w := grpc2.NewSyncWorker(db, cfg, time.Hour)
	p.sync = w

	tp := &testPOS{pos: p}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/login", p.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", p.handleAuthLogout)
	mux.HandleFunc("/api/auth/session", p.handleAuthSession)
	mux.HandleFunc("/api/auth/supervisor", p.requireLocalSession(p.handleAuthSupervisor))
	mux.HandleFunc("/api/sale", p.handleSale)
	mux.HandleFunc("/api/sale/create", p.requireLocalSession(p.handleSaleCreate))
	mux.HandleFunc("/api/sale/{id}/reprint", p.requireLocalSession(p.handleSaleReprint))
	mux.HandleFunc("/api/shift/open", p.requireLocalSession(p.handleShiftOpen))
	mux.HandleFunc("/api/shift/close", p.requireLocalSession(p.handleShiftClose))
	mux.HandleFunc("/api/printer/drawer", p.requireLocalSession(p.handleDrawer))
	mux.HandleFunc("/api/status", p.handleStatus)
	tp.mux = mux
	return tp
}

// loginLocal abre sesión offline sembrando antes el perfil cacheado, que es
// como llegaría una caja real: un login en línea previo ya lo guardó.
func (tp *testPOS) loginLocal(t *testing.T, user, pass, level string) string {
	t.Helper()
	if err := tp.pos.db.CacheProfile("u-"+user, user, pass, strings.ToTitle(user), level, "carne-"+user); err != nil {
		t.Fatalf("CacheProfile: %v", err)
	}
	rec := httptest.NewRecorder()
	body := `{"username":"` + user + `","password":"` + pass + `"}`
	tp.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("login offline = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decodificando login: %v (%s)", err, rec.Body.String())
	}
	tok, _ := out["session"].(string)
	if tok == "" {
		t.Fatalf("el login no emitió token de sesión local: %v", out)
	}
	if off, _ := out["offline_session"].(bool); !off {
		t.Error("la sesión local no se marcó como offline")
	}
	return tok
}

func (tp *testPOS) call(t *testing.T, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Host = "localhost:9090"
	if token != "" {
		req.Header.Set("X-POS-Session", token)
	}
	rec := httptest.NewRecorder()
	tp.mux.ServeHTTP(rec, req)
	return rec
}

func jsonOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var out map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("respuesta no es JSON (%d): %s", rec.Code, rec.Body.String())
	}
	return out
}

// ---------------------------------------------------------------------------
// F: candado local
// ---------------------------------------------------------------------------

// TestEndpointsDeOperacionExigenSesiónLocal: el bind a loopback NO era
// suficiente (DNS-rebinding alcanza 127.0.0.1 desde el navegador de la tienda).
// Sin token, cobrar / abrir turno / cerrar turno / abrir cajón / reimprimir
// tiene que ser 401.
func TestEndpointsDeOperacionExigenSesionLocal(t *testing.T) {
	tp := newTestPOS(t)

	cases := []struct{ method, path, body string }{
		{http.MethodPost, "/api/sale/create", `{"items":[{"description":"x","quantity":1,"unit_price":1}],"payments":[{"method":"cash","amount":1}]}`},
		{http.MethodPost, "/api/shift/open", `{"user_id":"u1","opening_ves":10}`},
		{http.MethodPost, "/api/shift/close", `{"turn_id":1,"declared_ves":10}`},
		{http.MethodPost, "/api/printer/drawer", ``},
		{http.MethodPost, "/api/sale/1/reprint", ``},
		{http.MethodPost, "/api/auth/supervisor", `{"username":"sup","password":"x"}`},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			rec := tp.call(t, c.method, c.path, c.body, "")
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("sin token: %d %s, want 401", rec.Code, rec.Body.String())
			}
			// Y no se ejecutó nada: la venta no existe, el turno no se abrió.
			if c.path == "/api/sale/create" {
				if n := tp.pos.db.CountPendingSales(); n != 0 {
					t.Errorf("se registró una venta sin sesión (%d pendientes)", n)
				}
			}
			if c.path == "/api/shift/open" && tp.pos.db.HasActiveTurn() {
				t.Error("se abrió un turno sin sesión")
			}
		})
	}

	// Token inválido tampoco vale.
	rec := tp.call(t, http.MethodPost, "/api/printer/drawer", "", "no-existe")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("token inventado: %d, want 401", rec.Code)
	}
}

// TestHostNoLocalRechazado: la barrera anti rebinding. Una petición con Host
// de dominio ajeno se rechaza aunque traiga token válido.
func TestHostNoLocalRechazado(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	req := httptest.NewRequest(http.MethodPost, "/api/printer/drawer", strings.NewReader(""))
	req.Host = "caja-evil.example.com"
	req.Header.Set("X-POS-Session", tok)
	rec := httptest.NewRecorder()
	tp.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Host remoto: %d %s, want 401", rec.Code, rec.Body.String())
	}
}

// TestOriginRemotoRechazadoAunqueElHostSeaLocal: el escenario real de
// DNS-rebinding es una página de otro origen que pega a 127.0.0.1; el navegador
// manda Origin del atacante y por ahí se le caza.
func TestOriginRemotoRechazadoAunqueElHostSeaLocal(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	req := httptest.NewRequest(http.MethodPost, "/api/printer/drawer", strings.NewReader(""))
	req.Host = "localhost:9090"
	req.Header.Set("Origin", "http://evil.example.com")
	req.Header.Set("X-POS-Session", tok)
	rec := httptest.NewRecorder()
	tp.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Origin remoto: %d %s, want 401", rec.Code, rec.Body.String())
	}
}

// TestLogoutCierraLaSesiónLocal: después de salir, el token deja de valer.
func TestLogoutCierraLaSesiónLocal(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	if rec := tp.call(t, http.MethodPost, "/api/printer/drawer", "", tok); rec.Code == http.StatusUnauthorized {
		t.Skip("sin impresora: drawer devuelve 503, no 401")
	}
	tp.call(t, http.MethodPost, "/api/auth/logout", "", tok)
	rec := tp.call(t, http.MethodPost, "/api/sale/create", `{"items":[{"description":"x","quantity":1,"unit_price":1}]}`, tok)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("token tras logout: %d, want 401", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// B: offline-first
// ---------------------------------------------------------------------------

// TestLoginOfflineAbreSesionLocal: con el ERP caído la caja abre sesión contra
// el perfil cacheado y la marca como local (F-11).
func TestLoginOfflineAbreSesionLocal(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodGet, "/api/auth/session", "", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("session: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if off, _ := out["offline"].(bool); !off {
		t.Errorf("la sesión no se reporta offline: %v", out)
	}

	// Y con esa sesión se PUEDE abrir turno y cobrar: el punto de la
	// auditoría era que sin ERP la caja no vendía.
	rec = tp.call(t, http.MethodPost, "/api/shift/open", `{"opening_ves":20,"opening_usd":5}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("shift/open offline: %d %s", rec.Code, rec.Body.String())
	}
	out = jsonOf(t, rec)
	if o, _ := out["offline"].(bool); !o {
		t.Error("el turno no indica que se abrió en modo local")
	}
	turnID, _ := out["turn_id"].(float64)
	if turnID == 0 {
		t.Fatalf("turno no abierto: %v", out)
	}

	rec = tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"product_code":"A1","description":"Harina","quantity":1,"unit_price":10,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":15}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create offline: %d %s", rec.Code, rec.Body.String())
	}
	out = jsonOf(t, rec)
	if ch, _ := out["change"].(float64); ch != 5 {
		t.Errorf("vuelto = %v, want 5", out["change"])
	}
	if n := tp.pos.db.CountPendingSales(); n != 1 {
		t.Errorf("ventas pendientes de sincronizar = %d, want 1 (la cola offline es el punto)", n)
	}
}

// TestLoginOfflineRechazaClaveErronea: fail-closed. La clave mala no abre la
// caja aunque el servidor esté caído.
func TestLoginOfflineRechazaClaveErronea(t *testing.T) {
	tp := newTestPOS(t)
	if err := tp.pos.db.CacheProfile("u1", "caja1", "s3cret", "Ana", "cajero", ""); err != nil {
		t.Fatalf("CacheProfile: %v", err)
	}

	rec := tp.call(t, http.MethodPost, "/api/auth/login", `{"username":"caja1","password":"mala"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("clave errónea offline: %d %s, want 401", rec.Code, rec.Body.String())
	}

	// Usuario nunca cacheado: tampoco entra.
	rec = tp.call(t, http.MethodPost, "/api/auth/login", `{"username":"fantasma","password":"x"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("usuario sin caché: %d, want 401", rec.Code)
	}
}

// TestSupervisorOfflineFallaCerrado: con red caída y SIN supervisor cacheado
// se niega con mensaje claro; con supervisor cacheado se autoriza.
func TestSupervisorOfflineFallaCerrado(t *testing.T) {
	tp := newTestPOS(t)
	caja := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	// Sin supervisor en el caché: 403 y mensaje que dice por qué.
	rec := tp.call(t, http.MethodPost, "/api/auth/supervisor", `{"username":"nadie","password":"x"}`, caja)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("supervisor sin caché: %d %s, want 403", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sin conexión") {
		t.Errorf("el rechazo no explica que faltaba conexión: %s", rec.Body.String())
	}

	// Un cajero cacheado NO autoriza devoluciones.
	rec = tp.call(t, http.MethodPost, "/api/auth/supervisor", `{"username":"caja1","password":"s3cret"}`, caja)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cajero como supervisor: %d, want 403", rec.Code)
	}

	// Ahora sí: supervisor cacheado, offline.
	if err := tp.pos.db.CacheProfile("s1", "supervisor1", "pin", "Ana Sup", "supervisor", "CARNE1"); err != nil {
		t.Fatalf("CacheProfile supervisor: %v", err)
	}
	rec = tp.call(t, http.MethodPost, "/api/auth/supervisor", `{"username":"supervisor1","password":"pin","reason":"devolucion"}`, caja)
	if rec.Code != http.StatusOK {
		t.Fatalf("supervisor offline: %d %s, want 200", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if off, _ := out["offline"].(bool); !off {
		t.Error("la autorización offline no se marcó como tal")
	}
	if _, _ = out["aviso"].(string); out["aviso"] == nil {
		t.Error("falta el aviso de que el central no refrendó al supervisor")
	}

	// Por código de barras también, y se deja rastro en supervisor_auth.
	rec = tp.call(t, http.MethodPost, "/api/auth/supervisor", `{"barcode":"CARNE1","password":"pin"}`, caja)
	if rec.Code != http.StatusOK {
		t.Fatalf("supervisor por carnet: %d %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := tp.pos.db.GetDB().QueryRow(`SELECT COUNT(*) FROM supervisor_auth`).Scan(&n); err != nil || n < 2 {
		t.Errorf("autorizaciones registradas = %d (err %v), want >= 2", n, err)
	}
}

// ---------------------------------------------------------------------------
// A: dinero honesto del cobro + reimpresión
// ---------------------------------------------------------------------------

// TestVueltoRealCuandoSeEntregaDeMas: pagar 1000 por una factura de 100 debe
// reportar 900 de vuelto y guardar 100 aplicado. (Un tope mal puesto en el
// repartido borraba el vuelto en este caso.)
func TestVueltoRealCuandoSeEntregaDeMas(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Factura","quantity":1,"unit_price":100,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":1000}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if ch, _ := out["change"].(float64); ch != 900 {
		t.Errorf("change = %v, want 900", out["change"])
	}
	pays, err := tp.pos.db.GetSalePaymentsByLocalID(int64(out["local_id"].(float64)))
	if err != nil || len(pays) != 1 {
		t.Fatalf("pagos = %+v (%v)", pays, err)
	}
	if pays[0].Amount != 100 || pays[0].ChangeAmount != 900 {
		t.Errorf("aplicado/vuelto guardados = %.2f/%.2f, want 100/900", pays[0].Amount, pays[0].ChangeAmount)
	}
}

// TestCobroPagosParcialesRepartidos: dos pagos (efectivo + tarjeta) se aplican
// en orden y cada uno guarda su propio aplicado/vuelto.
func TestCobroPagosParcialesRepartidos(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Mezcla","quantity":1,"unit_price":100,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":40},{"method":"card","amount":70,"reference":"POS-1"}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if ch, _ := out["change"].(float64); ch != 10 {
		t.Errorf("change = %v, want 10", out["change"])
	}
	if pm, _ := out["payment"].(string); pm != "mixed" {
		t.Errorf("payment = %q, want mixed", out["payment"])
	}

	pays, err := tp.pos.db.GetSalePaymentsByLocalID(int64(out["local_id"].(float64)))
	if err != nil || len(pays) != 2 {
		t.Fatalf("pagos = %+v (%v)", pays, err)
	}
	if pays[0].Amount != 40 || pays[0].ChangeAmount != 0 {
		t.Errorf("primer pago = aplicado %.2f / vuelto %.2f, want 40/0", pays[0].Amount, pays[0].ChangeAmount)
	}
	if pays[1].Amount != 60 || pays[1].ChangeAmount != 10 {
		t.Errorf("segundo pago = aplicado %.2f / vuelto %.2f, want 60/10", pays[1].Amount, pays[1].ChangeAmount)
	}
	// La referencia viaja descifrada al lector del modelo...
	if pays[1].Reference != "POS-1" {
		t.Errorf("reference = %q, want POS-1", pays[1].Reference)
	}
	// ...pero no en claro al disco.
	var raw string
	if err := tp.pos.db.GetDB().QueryRow(`SELECT reference FROM sale_payments WHERE method='card'`).Scan(&raw); err != nil {
		t.Fatalf("leyendo reference crudo: %v", err)
	}
	if raw == "POS-1" {
		t.Error("la referencia de la autorización quedó EN CLARO en disco")
	}
}

// TestCobroRechazadoSiNoCubre: el cobro insuficiente se rechaza con el monto
// exacto, sin registrar la venta a medias.
func TestCobroRechazadoSiNoCubre(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Cara","quantity":1,"unit_price":100,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":30}]}`, tok)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("cobro insuficiente: %d %s, want 400", rec.Code, rec.Body.String())
	}
	if n := tp.pos.db.CountPendingSales(); n != 0 {
		t.Errorf("se registró una venta incompleta (%d)", n)
	}
}

// TestCobroGuardaAplicadoYVuelto (F-13): el pago se guarda aplicado, con el
// vuelto en su columna, y el arqueo cuadra.
func TestCobroGuardaAplicadoYVuelto(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")
	if rec := tp.call(t, http.MethodPost, "/api/shift/open", `{"opening_ves":0}`, tok); rec.Code != http.StatusOK {
		t.Fatalf("shift/open: %d %s", rec.Code, rec.Body.String())
	}

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Caja de arroz","quantity":1,"unit_price":90,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":100}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	id := int64(out["local_id"].(float64))

	pays, err := tp.pos.db.GetSalePaymentsByLocalID(id)
	if err != nil || len(pays) != 1 {
		t.Fatalf("pagos = %+v (%v)", pays, err)
	}
	if pays[0].Amount != 90 {
		t.Errorf("aplicado = %.2f, want 90 (antes se guardaba 100 = cobro inflado)", pays[0].Amount)
	}
	if pays[0].DeliveredAmount != 100 || pays[0].ChangeAmount != 10 {
		t.Errorf("entregado/vuelto = %.2f/%.2f, want 100/10", pays[0].DeliveredAmount, pays[0].ChangeAmount)
	}

	// El estado fiscal se reporta honesto: sin impresora configurada no se
	// promete "impresa".
	if st, _ := out["fiscal_state"].(string); st != "no_aplicada" {
		t.Errorf("fiscal_state = %q, want no_aplicada", st)
	}
	if msg, _ := out["message"].(string); strings.Contains(msg, "impresa") {
		t.Errorf("el mensaje sigue prometiendo impresión: %q", msg)
	}

	// El cierre del turno debe cuadrar con 90, no con 100.
	rec = tp.call(t, http.MethodPost, "/api/shift/close", `{"declared_ves":90,"declared_usd":0,"declared_card":0}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("shift/close: %d %s", rec.Code, rec.Body.String())
	}
	out = jsonOf(t, rec)
	if d, _ := out["difference_ves"].(float64); d != 0 {
		t.Errorf("difference_ves = %v, want 0 (el vuelto ya no infla el cajón)", out["difference_ves"])
	}
}

// TestCobroEnDivisaCalculaIGTF (F-12): con pago en USD la caja guarda la tasa,
// la fuente y el IGTF, y los manda en el payload.
func TestCobroEnDivisaCalculaIGTF(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	// 100 VES cobrados con 2.5 USD a 40 → 100 VES en divisa aplicada → IGTF 3.
	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Aceite","quantity":1,"unit_price":100,"tax_rate":0}],
		  "payments":[{"method":"cash_usd","amount":2.5,"ves_amount":100}],"exchange_rate":40}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if r, _ := out["exchange_rate"].(float64); r != 40 {
		t.Errorf("exchange_rate = %v, want 40", out["exchange_rate"])
	}
	if src, _ := out["rate_source"].(string); src != "MANUAL" {
		t.Errorf("rate_source = %q, want MANUAL", src)
	}
	igtf, _ := out["igtf_amount"].(float64)
	if igtf < 2.99 || igtf > 3.01 {
		t.Errorf("igtf_amount = %v, want 3.00 (3%% de 100 cobrados en divisa)", out["igtf_amount"])
	}

	sale, err := tp.pos.db.GetSaleByLocalID(int64(out["local_id"].(float64)))
	if err != nil {
		t.Fatalf("GetSaleByLocalID: %v", err)
	}
	if sale.Currency != "VES" || sale.ExchangeRate != 40 || sale.IGTFAmount != igtf {
		t.Errorf("venta guardada = %q/%.2f/%.2f", sale.Currency, sale.ExchangeRate, sale.IGTFAmount)
	}
	if sale.RateSource != "MANUAL" {
		t.Errorf("rate_source guardado = %q, want MANUAL", sale.RateSource)
	}
}

// TestTarjetaEnBolivaresNoPagaIGTF: criterio fiscal. El IGTF grava los pagos
// en DIVISA; una tarjeta procesada en bolívares no lo paga. Si se contara
// "todo lo que no sea efectivo VES", la caja retendría de más (error fiscal
// en el otro sentido) y el central recibiría un pasivo inventado.
func TestTarjetaEnBolivaresNoPagaIGTF(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"TV","quantity":1,"unit_price":500,"tax_rate":0}],
		  "payments":[{"method":"card","amount":500,"reference":"TDD-9"}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if ig, _ := out["igtf_amount"].(float64); ig != 0 {
		t.Errorf("igtf_amount = %v, want 0 (tarjeta en VES no paga IGTF)", out["igtf_amount"])
	}

	// Y la mezcla si: 1 USD (divisa) + tarjeta en VES → IGTF solo sobre el USD.
	rec = tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Mezcla","quantity":1,"unit_price":100,"tax_rate":0}],
		  "payments":[{"method":"card","amount":60},{"method":"cash_usd","amount":1,"ves_amount":40}],"exchange_rate":40}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create mezcla: %d %s", rec.Code, rec.Body.String())
	}
	out = jsonOf(t, rec)
	ig, _ := out["igtf_amount"].(float64)
	if ig < 1.19 || ig > 1.21 {
		t.Errorf("igtf_amount = %v, want 1.20 (3%% de los 40 cobrados en divisa)", out["igtf_amount"])
	}
}

// TestVentaSinTasaQuedaMarcada: si hay divisa y nadie informó la tasa, se
// guarda 1.0 pero marcado SIN-TASA y avisado en la respuesta.
func TestVentaSinTasaQuedaMarcada(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Café","quantity":1,"unit_price":40,"tax_rate":0}],
		  "payments":[{"method":"cash_usd","amount":40}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if src, _ := out["rate_source"].(string); src != "SIN-TASA" {
		t.Errorf("rate_source = %q, want SIN-TASA", out["rate_source"])
	}
	if av, _ := out["aviso"].(string); av == "" {
		t.Error("no se avisó a la UI de la falta de tasa")
	}
}

// TestReprintSinDocumentoEmitidoFallaClaro (F-10 punto 3): no se puede
// reimprimir lo que nunca se emitió, y se dice por qué.
func TestReprintSinDocumentoEmitidoFallaClaro(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Pan","quantity":1,"unit_price":5,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":5}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	id := int64(jsonOf(t, rec)["local_id"].(float64))

	// Sin impresora configurada: 503 con motivo.
	rec = tp.call(t, http.MethodPost, "/api/sale/"+strconv.FormatInt(id, 10)+"/reprint", "", tok)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("reprint sin impresora: %d %s, want 503", rec.Code, rec.Body.String())
	}
}

// TestSaleListadoMarcaReimprimible: la UI necesita saber dónde tiene sentido
// el botón, y solo se habilita con documento fiscal emitido.
func TestSaleListadoMarcaReimprimible(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Leche","quantity":1,"unit_price":8,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":8}]}`, tok)
	id := int64(jsonOf(t, rec)["local_id"].(float64))
	if err := tp.pos.db.UpdateFiscalNumber(id, "4471"); err != nil {
		t.Fatalf("UpdateFiscalNumber: %v", err)
	}

	rec = tp.call(t, http.MethodGet, "/api/sale?date="+time.Now().Format("2006-01-02"), "", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale: %d %s", rec.Code, rec.Body.String())
	}
	var rows []map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("lista de ventas: %v (%s)", err, rec.Body.String())
	}
	if len(rows) != 1 {
		t.Fatalf("filas = %d, want 1", len(rows))
	}
	if can, _ := rows[0]["can_reprint"].(bool); !can {
		t.Error("una venta con fiscal #4471 no se marca como reimprimible")
	}
	if pr, _ := rows[0]["printer_available"].(bool); pr {
		t.Error("printer_available=true sin impresora configurada")
	}
	// El listado lleva la identidad buena, no solo el autoincrement.
	if uid, _ := rows[0]["sale_uuid"].(string); len(uid) != 26 {
		t.Errorf("sale_uuid en el listado = %q, want ULID de 26", rows[0]["sale_uuid"])
	}
}

// TestBuildCopyLines: la copia se arma desde lo guardado y se rotula como
// COPIA no fiscal con el número del original.
func TestBuildCopyLines(t *testing.T) {
	sale := sqlite2.Sale{
		LocalID: 17, FiscalNumber: "4471", Subtotal: 90, Tax: 14.4, Total: 104.4,
		Currency: "VES", ExchangeRate: 40, RateSource: "MANUAL", IGTFAmount: 2.4,
		Timestamp: time.Date(2026, 11, 22, 21, 30, 0, 0, time.FixedZone("VET", -4*3600)),
	}
	items := []sqlite2.SaleItem{{Description: "Harina", Quantity: 2, UnitPrice: 45, Total: 90}}
	pays := []sqlite2.SalePayment{{Method: "cash", Amount: 100, ChangeAmount: 5.6, Currency: "VES"}}

	lines := buildCopyLines(sale, items, pays)
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"COPIA", "4471", "Harina", "IGTF 2.40", "VUELTO 5.60", "TASA 40.0000 (MANUAL)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("la copia no contiene %q:\n%s", want, joined)
		}
	}
	if lines[0] != "*** COPIA / REIMPRESION ***" {
		t.Errorf("la copia no se rotula como copia: %q", lines[0])
	}
	// 21:30 -04:00 debe seguir siendo 22 de noviembre en el ticket.
	if !strings.Contains(joined, "2026-11-22 21:30:00") {
		t.Errorf("la hora local de la copia se perdió:\n%s", joined)
	}
}

// TestReprintEndToEndConSimulador: la ruta completa del endpoint, usando el
// simulador HTTP como impresora. Verifica que la reimpresión NO abre un recibo
// fiscal nuevo (eso duplicaría la numeración ante el SENIAT) y que sí imprime
// la copia rotulada con el número del original.
func TestReprintEndToEndConSimulador(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	var cmds []string
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/state" {
			json.NewEncoder(w).Encode(map[string]interface{}{"fiscal_number": "4471"})
			return
		}
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		cmds = append(cmds, in["command"])
		json.NewEncoder(w).Encode(map[string]interface{}{"response": "@Response|OK|0|ok"})
	}))
	t.Cleanup(sim.Close)

	fw, err := fiscal.NewFiscalWrapper("hasar", sim.URL, 9600)
	if err != nil {
		t.Fatalf("NewFiscalWrapper: %v", err)
	}
	tp.pos.fiscal = fw

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Harina","quantity":2,"unit_price":45,"tax_rate":16}],
		  "payments":[{"method":"cash","amount":105,"reference":"REF-1"}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("sale/create: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	id := int64(out["local_id"].(float64))
	if st, _ := out["fiscal_state"].(string); st != "emitido" {
		t.Fatalf("fiscal_state = %v, want emitido (el simulador devolvió 4471)", out["fiscal_state"])
	}
	if n, _ := out["fiscal_number"].(string); n != "4471" {
		t.Errorf("fiscal_number = %q, want 4471", out["fiscal_number"])
	}

	cmds = nil
	rec = tp.call(t, http.MethodPost, "/api/sale/"+strconv.FormatInt(id, 10)+"/reprint", "", tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("reprint: %d %s", rec.Code, rec.Body.String())
	}
	joined := strings.Join(cmds, " | ")
	if strings.Contains(joined, "OpenFiscalReceipt") || strings.Contains(joined, "CloseFiscalReceipt") {
		t.Errorf("la reimpresión abrió/cerró un documento FISCAL:\n%s", joined)
	}
	if !strings.Contains(joined, "OpenNonFiscalDoc") || !strings.Contains(joined, "CloseNonFiscalDoc") {
		t.Errorf("no se imprimió como documento no fiscal:\n%s", joined)
	}
	if !strings.Contains(joined, "COPIA") || !strings.Contains(joined, "4471") {
		t.Errorf("la copia no se rotula con 'COPIA' ni con el número original:\n%s", joined)
	}

	// El contador de copias queda registrado (rastro de auditoría).
	var rc int
	if err := tp.pos.db.GetDB().QueryRow(`SELECT COALESCE(reprint_count,0) FROM sales WHERE local_id=?`, id).Scan(&rc); err != nil || rc != 1 {
		t.Errorf("reprint_count = %d (err %v), want 1", rc, err)
	}

	// Y el listado ya informa la copia hecha.
	rec = tp.call(t, http.MethodGet, "/api/sale?date="+time.Now().Format("2006-01-02"), "", tok)
	rows := []map[string]interface{}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("listado: %v", err)
	}
	if len(rows) != 1 || rows[0]["reprint_count"].(float64) != 1 {
		t.Errorf("listado no reporta la copia: %v", rows)
	}
}

// TestCobroSinNumeroFiscalNoSeDeclaraImpreso: si la impresora cierra sin
// informar número, la venta queda registrada pero el estado dice no_emitido.
// Es el defecto central de F-10 (el «✅ Factura fiscal # impresa» vacío).
func TestCobroSinNumeroFiscalNoSeDeclaraImpreso(t *testing.T) {
	tp := newTestPOS(t)
	tok := tp.loginLocal(t, "caja1", "s3cret", "cajero")

	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/state" {
			// Simulador sin correlativo: la impresora "no dijo" el número.
			json.NewEncoder(w).Encode(map[string]interface{}{})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"response": "@Response|OK|0|ok"})
	}))
	t.Cleanup(sim.Close)

	fw, err := fiscal.NewFiscalWrapper("hasar", sim.URL, 9600)
	if err != nil {
		t.Fatalf("NewFiscalWrapper: %v", err)
	}
	tp.pos.fiscal = fw

	rec := tp.call(t, http.MethodPost, "/api/sale/create",
		`{"items":[{"description":"Pan","quantity":1,"unit_price":5,"tax_rate":0}],
		  "payments":[{"method":"cash","amount":5}]}`, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("la venta debe registrarse aunque la impresión falle: %d %s", rec.Code, rec.Body.String())
	}
	out := jsonOf(t, rec)
	if st, _ := out["fiscal_state"].(string); st != "no_emitido" {
		t.Errorf("fiscal_state = %q, want no_emitido", out["fiscal_state"])
	}
	if n, _ := out["fiscal_number"].(string); n != "" {
		t.Errorf("fiscal_number = %q, want vacío", out["fiscal_number"])
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "NO se emitió") {
		t.Errorf("el mensaje no dice la verdad: %q", msg)
	}
	// Y no se guardó un número vacío como si fuera un emitido.
	var fn string
	if err := tp.pos.db.GetDB().QueryRow(`SELECT COALESCE(fiscal_number,'') FROM sales WHERE local_id=?`, int64(out["local_id"].(float64))).Scan(&fn); err != nil {
		t.Fatalf("leyendo fiscal_number: %v", err)
	}
	if fn != "" {
		t.Errorf("fiscal_number guardado = %q, want vacío", fn)
	}
}

// ---------------------------------------------------------------------------
// H: LogPath
// ---------------------------------------------------------------------------

func TestOpenLogFileHonraLaRuta(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs", "pos.log")

	f, err := openLogFile(path)
	if err != nil {
		t.Fatalf("openLogFile: %v", err)
	}
	if _, err := f.WriteString("primera línea\n"); err != nil {
		t.Fatalf("escribiendo: %v", err)
	}
	f.Close()

	// Segunda apertura: anexa, no pisa lo anterior.
	f2, err := openLogFile(path)
	if err != nil {
		t.Fatalf("openLogFile 2: %v", err)
	}
	if _, err := f2.WriteString("segunda línea\n"); err != nil {
		t.Fatalf("escribiendo 2: %v", err)
	}
	f2.Close()

	raw, err := readAll(path)
	if err != nil {
		t.Fatalf("leyendo log: %v", err)
	}
	if !strings.Contains(raw, "primera línea") || !strings.Contains(raw, "segunda línea") {
		t.Errorf("el log no anexa: %q", raw)
	}

	// Ruta vacía o inválida: error claro, no silencio.
	if _, err := openLogFile("   "); err == nil {
		t.Error("openLogFile(\"\") debía fallar")
	}
}

func readAll(path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}

// ---------------------------------------------------------------------------
// Utilidades de Host/Origin
// ---------------------------------------------------------------------------

func TestEsHostLocal(t *testing.T) {
	yes := []string{"localhost:9090", "127.0.0.1:9090", "localhost", "127.0.0.1", "[::1]:9090", "127.0.5.5:1"}
	no := []string{"evil.example.com", "caja.local", "192.168.1.9:9090", "", "localhost.evil.com"}
	for _, h := range yes {
		if !EsHostLocal(h) {
			t.Errorf("EsHostLocal(%q) = false, want true", h)
		}
	}
	for _, h := range no {
		if EsHostLocal(h) {
			t.Errorf("EsHostLocal(%q) = true, want false (DNS-rebinding)", h)
		}
	}
}

func TestEsOriginLocal(t *testing.T) {
	if !EsOriginLocal("http://localhost:9090") || !EsOriginLocal("") {
		t.Error("origen local/ausente debe pasar")
	}
	if EsOriginLocal("http://evil.example") || EsOriginLocal("nonsense") {
		t.Error("origen remoto/deforme debe rechazarse")
	}
}

func TestSessionStoreCaducaYCierra(t *testing.T) {
	s := newSessionStore(50 * time.Millisecond)
	tok := s.NewToken("u1", "caja1", "Ana", "cajero", true)
	if tok == "" {
		t.Fatal("no se emitió token")
	}
	if _, ok := s.Session(tok); !ok {
		t.Fatal("el token recién emitido no valida")
	}
	if s.ActiveCount() != 1 {
		t.Errorf("sesiones = %d, want 1", s.ActiveCount())
	}

	time.Sleep(80 * time.Millisecond)
	if _, ok := s.Session(tok); ok {
		t.Error("el token no caducó: sin expiración un token robado sería una llave maestra")
	}

	s2 := newSessionStore(time.Hour)
	a := s2.NewToken("u1", "a", "", "cajero", false)
	b := s2.NewToken("u2", "b", "", "cajero", false)
	if a == b || a == "" || b == "" {
		t.Fatalf("tokens repetidos o vacíos: %q %q", a, b)
	}
	s2.RevokeAll()
	if _, ok := s2.Session(a); ok {
		t.Error("RevokeAll no cerró las sesiones: el logout debe cerrarlas todas")
	}
}
