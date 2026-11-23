package main

// session.go — candado local de los endpoints de operación (F de la auditoría).
//
// POR QUÉ EXISTE, CON EL BIND A 127.0.0.1 PUESTO.
// El servidor UI de la caja escucha en loopback, y eso solía considerarse
// suficiente. No lo es: DNS-rebinding hace que una página abierta en el
// navegador de la propia tienda (malvertising, un enlace en un chat) resuelva
// su dominio a 127.0.0.1 y el navegador envíe las peticiones desde LA PROPIA
// MÁQUINA. Desde el punto de vista del socket, el atacante es local. Sin un
// token, ese código puede POST /api/sale/create, abrir el cajón (/drawer) o
// cerrar el turno con lo puesto.
//
// DOS BARRERAS, CADA UNA PARA UN CAMINO:
//  1) Host/Origin: una petición de rebinding lleva Host: dominio-del-atacante
//     (no localhost). Se rechaza. Esto no se puede saltar desde JS porque el
//     navegador pone el Host él solo.
//  2) X-POS-Session: lo emite SOLO el login de la caja (remoto o local) y el
//     navegador del atacante no lo tiene: se guarda en sessionStorage del
//     origen legítimo y no viaja en peticiones cross-origin.
//
// El token es un opaco de 24 bytes aleatorios con crypto/rand, con caducidad.
// No se usa el token del ERP: los endpoints locales tienen que funcionar con
// el central caído (F-11), así que la autoridad local es la que decide aquí.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrSesionLocalAusente se devuelve cuando falta o expiró el token.
var ErrSesionLocalAusente = errors.New("sesión local ausente o expirada")

type posSession struct {
	token     string
	userID    string
	username  string
	fullname  string
	level     string
	offline   bool
	expiresAt time.Time
}

// sessionStore guarda las sesiones locales vivas.
//
// Se permite más de una token activo porque la caja puede tener dos pestañas
// abiertas (UI + impresora de una segunda pantalla); cada una conserva su
// sesión y el logout las cierra todas, que es lo que espera el cajero.
type sessionStore struct {
	mu   sync.RWMutex
	live map[string]*posSession
	ttl  time.Duration
}

func newSessionStore(ttl time.Duration) *sessionStore {
	if ttl <= 0 {
		ttl = 8 * time.Hour
	}
	return &sessionStore{live: map[string]*posSession{}, ttl: ttl}
}

// NewToken emite una sesión local para un usuario ya validado.
func (s *sessionStore) NewToken(userID, username, fullname, level string, offline bool) string {
	buf := make([]byte, 24)
	// crypto/rand no falla en plataformas soportadas; si fallara, es mejor
	// no abrir sesión que abrir una sin token.
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	s.live[token] = &posSession{
		token:     token,
		userID:    userID,
		username:  username,
		fullname:  fullname,
		level:     level,
		offline:   offline,
		expiresAt: time.Now().Add(s.ttl),
	}
	return token
}

// Session devuelve la sesión asociada a un token, si sigue viva.
func (s *sessionStore) Session(token string) (*posSession, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	for live := range s.live {
		// Comparación en tiempo constante: el token es un secreto local.
		if subtle.ConstantTimeCompare([]byte(live), []byte(token)) == 1 {
			sess := s.live[live]
			if sess != nil && time.Now().Before(sess.expiresAt) {
				return sess, true
			}
			return nil, false
		}
	}
	return nil, false
}

// Revoke cierra una sesión concreta (logout con token).
func (s *sessionStore) Revoke(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, strings.TrimSpace(token))
}

// RevokeAll cierra todas las sesiones locales: con el cajero fuera, ninguna
// pestaña abierta puede seguir cobrando.
func (s *sessionStore) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.live {
		delete(s.live, k)
	}
}

// sweepLocked elimina sesiones caducadas. Llamado con s.mu tomado.
func (s *sessionStore) sweepLocked() {
	now := time.Now()
	for k, v := range s.live {
		if v == nil || !now.Before(v.expiresAt) {
			delete(s.live, k)
		}
	}
}

// ActiveCount es para el /api/status: cuántas sesiones locales hay abiertas.
func (s *sessionStore) ActiveCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.live)
}

// ---------------------------------------------------------------------------
// Validación de Host / Origin (anti DNS-rebinding)
// ---------------------------------------------------------------------------

// loopHosts son los nombres por los que la caja acepta trabajo local.
var loopHosts = map[string]bool{
	"localhost": true,
	"127.0.0.1": true,
	"[::1]":     true,
	"::1":       true,
}

// hostName deja el Host sin puerto y en minúscula.
func hostName(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	if h == "" {
		return ""
	}
	if hh, _, err := net.SplitHostPort(h); err == nil {
		return hh
	}
	if strings.Count(h, ":") == 1 && !strings.Contains(h, "]") {
		return strings.SplitN(h, ":", 2)[0]
	}
	return h
}

// EsHostLocal responde si el Host declarado es el de esta estación.
func EsHostLocal(h string) bool {
	name := hostName(h)
	if name == "" {
		return false
	}
	if loopHosts[name] {
		return true
	}
	// Cualquier dirección loopback literal (127.0.0.53, etc.).
	if ip := net.ParseIP(name); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// EsOriginLocal valida el Origin/Referer de un navegador. Un valor vacío no es
// una petición de navegador con credenciales, así que se deja pasar al Host
// hacer el filtro; un valor presente DEBE ser loopback, que es justo el caso
// del rebinding.
func EsOriginLocal(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return EsHostLocal(u.Host)
}

// requireLocalSession es el envoltorio de los handlers de operación.
//
// Orden deliberado: primero Host/Origin (un atacante externo no llega ni a
// tocar el token), luego el token. El fallo siempre es 401 con mensaje claro,
// nunca un "método no permitido" que confunda al técnico.
func (p *POS) requireLocalSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !EsHostLocal(r.Host) {
			jsonError(w, "host no permitido: la caja solo atiende peticiones locales", http.StatusUnauthorized)
			return
		}
		if !EsOriginLocal(r.Header.Get("Origin")) {
			jsonError(w, "origen de petición no permitido", http.StatusUnauthorized)
			return
		}
		sess, ok := p.sessions.Session(r.Header.Get("X-POS-Session"))
		if !ok {
			jsonError(w, "sesión local no válida: inicie sesión en la caja", http.StatusUnauthorized)
			return
		}
		next(w, r.WithContext(withSession(r.Context(), sess)))
	}
}

// sessionFromRequest recupera la sesión dentro del handler.
func sessionFromRequest(r *http.Request) (*posSession, bool) {
	v, ok := r.Context().Value(sessionCtxKey{}).(*posSession)
	return v, ok && v != nil
}

type sessionCtxKey struct{}

func withSession(ctx context.Context, sess *posSession) context.Context {
	return context.WithValue(ctx, sessionCtxKey{}, sess)
}
