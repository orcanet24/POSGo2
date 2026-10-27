//go:build !windows

package config

// secret_other.go — sin DPAPI no hay sellado de la API key.
//
// El terminal POS es un binario de Windows (cajas registradoras); este archivo
// existe solo para que `go vet` y las pruebas corran en cualquier SO. En esta
// plataforma la key se guarda en texto plano y NO se debe instalar así.

// ProtectSecret en sistemas sin DPAPI no sella nada: la key queda en claro.
func ProtectSecret(plain string) (string, error) { return plain, nil }

// UnprotectSecret devuelve el secreto tal cual en sistemas sin DPAPI.
func UnprotectSecret(sealed string) (string, error) { return sealed, nil }
