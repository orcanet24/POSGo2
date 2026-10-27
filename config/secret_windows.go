//go:build windows

package config

// secret_windows.go — protege la API key del terminal con DPAPI.
//
// DPAPI (CryptProtectData de crypt32.dll) cifra un secreto con una clave
// derivada del USUARIO y la MÁQUINA donde se ejecuta el proceso. El resultado
// solo se puede descifrar iniciando sesión en esa misma cuenta de Windows: un
// config.json copiado a otra estación, adjuntado a un correo o subido a un
// servidor de archivos no da la key a nadie. Es la misma primitiva con la que
// Windows guarda credenciales del sistema.
//
// El flujo es transparente para el resto del programa: Config.Load descifra y
// Config.Save cifra. El archivo solo guarda el valor con el prefijo "dpapi:".

import (
	"encoding/base64"
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

var (
	crypt32       = syscall.NewLazyDLL("crypt32.dll")
	kernel32      = syscall.NewLazyDLL("kernel32.dll")
	procProtect   = crypt32.NewProc("CryptProtectData")
	procUnprotect = crypt32.NewProc("CryptUnprotectData")
	procLocalFree = kernel32.NewProc("LocalFree")
)

// cryptProtectUIForbidden evita que Windows muestre un diálogo al descifrar.
const cryptProtectUIForbidden = 0x1

// dataBlob es el BLOB que usa la API de Windows.
type dataBlob struct {
	cbData uint32
	pbData *byte
}

func blobFromBytes(b []byte) dataBlob {
	if len(b) == 0 {
		return dataBlob{}
	}
	return dataBlob{cbData: uint32(len(b)), pbData: &b[0]}
}

func bytesFromBlob(b dataBlob) []byte {
	if b.cbData == 0 || b.pbData == nil {
		return nil
	}
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, b.cbData))
	return out
}

// ProtectSecret sella un secreto con DPAPI. Devuelve "dpapi:<base64>".
// Un secreto vacío se devuelve vacío (terminal sin key configurada todavía).
func ProtectSecret(plain string) (string, error) {
	if plain == "" || strings.HasPrefix(plain, "dpapi:") {
		return plain, nil
	}
	in := blobFromBytes([]byte(plain))
	var out dataBlob
	r, _, err := procProtect.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0,
		cryptProtectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return "", fmt.Errorf("CryptProtectData: %v", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return "dpapi:" + base64.StdEncoding.EncodeToString(bytesFromBlob(out)), nil
}

// UnprotectSecret abre un secreto sellado con DPAPI. Un valor sin el prefijo
// "dpapi:" es una key heredada en texto plano y se devuelve tal cual, para que
// una instalación existente no se quede sin caja: el próximo Save ya la sella.
func UnprotectSecret(sealed string) (string, error) {
	if sealed == "" || !strings.HasPrefix(sealed, "dpapi:") {
		return sealed, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, "dpapi:"))
	if err != nil {
		return "", fmt.Errorf("api key sellada ilegible: %w", err)
	}
	in := blobFromBytes(raw)
	var out dataBlob
	r, _, err := procUnprotect.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0,
		0,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return "", fmt.Errorf("CryptUnprotectData (la key fue sellada en otra cuenta o máquina): %v", err)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return string(bytesFromBlob(out)), nil
}
