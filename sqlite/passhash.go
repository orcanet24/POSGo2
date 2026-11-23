package sqlite2

// passhash.go — verificador de credenciales para el login OFFLINE (F-11).
//
// POR QUÉ EXISTE: el login del terminal era 100 % remoto (main.go:299 ->
// auth_client.go:154). Con el ERP caído la caja no abría sesión, no abría
// turno y no vendía, aunque el README prometiera offline-first. Para poder
// validar localmente hace falta guardar un verificador en pos_profiles, y el
// ERP NUNCA devuelve el hash de la contraseña en la respuesta de login
// (interfaces/web/pos_auth.go:259-271): lo único que la caja puede guardar es
// un derivado de la contraseña que el usuario acaba de demostrar EN LÍNEA.
//
// QUÉ SE GUARDA: PBKDF2-HMAC-SHA256, 210 000 iteraciones, sal aleatoria de
// 16 bytes POR CREDENCIAL. Formato autodescriptivo:
//
//	pbkdf2-sha256$210000$<sal b64>$<hash b64>
//
// La sal por credencial (y no fija por instalación) es lo que obliga a que la
// comprobación se haga en Go y no con igualdad SQL: ValidateProfileCredentials
// ahora busca por usuario y verifica con comparación en tiempo constante.
//
// LÍMITE HONESTO: si el central cambia la contraseña o da de baja a un
// usuario, el verificador cacheado en la caja sigue siendo válido hasta que
// ese usuario vuelva a entrar en línea. Eso es el defecto S-2 del ERP
// (dos identidades sin sincronizar), no algo que el terminal pueda cerrar
// solo; por eso la sesión local se marca offline en el evento y en la UI.

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	credPrefix     = "pbkdf2-sha256"
	credIterations = 210000
	credKeyLen     = 32
	credSaltLen    = 16
)

// ErrCredencialHeredada avisa de que el verificador guardado no es PBKDF2:
// puede ser un hash plano de una instalación antigua.
var ErrCredencialHeredada = errors.New("verificador de credencial heredado (sin formato PBKDF2)")

// HashCredential deriva el verificador que se guarda en pos_profiles.
func HashCredential(password string) (string, error) {
	if password == "" {
		return "", fmt.Errorf("credencial vacía: no hay nada que derivar")
	}
	salt := make([]byte, credSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generando sal de credencial: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, credIterations, credKeyLen)
	if err != nil {
		return "", fmt.Errorf("pbkdf2: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s", credPrefix, credIterations,
		base64.StdEncoding.EncodeToString(salt), base64.StdEncoding.EncodeToString(dk)), nil
}

// VerifyCredential comprueba una contraseña contra el verificador guardado.
// Devuelve (true, nil) solo si coincide; (false, nil) si no; y error si el
// verificador está corrupto (nunca se "pasa" un dato ilegible).
func VerifyCredential(password, stored string) (bool, error) {
	if password == "" || stored == "" {
		return false, nil
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != credPrefix {
		// Heredado: igualdad directa en tiempo constante.
		return subtle.ConstantTimeCompare([]byte(stored), []byte(password)) == 1, ErrCredencialHeredada
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters <= 0 {
		return false, fmt.Errorf("iteraciones inválidas en el verificador")
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return false, fmt.Errorf("sal ilegible en el verificador")
	}
	want, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return false, fmt.Errorf("hash ilegible en el verificador")
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, iters, len(want))
	if err != nil {
		return false, fmt.Errorf("pbkdf2: %w", err)
	}
	return subtle.ConstantTimeCompare(dk, want) == 1, nil
}
