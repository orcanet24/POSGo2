// setup_wizard.go — compatibilidad.
//
// Antes había dos wizards (este y setup/wizard.go) con listas de campos
// distintas; el de aquí se quedó sin POS_TENANT y escribía el .env entero.
// Ahora hay uno solo en el paquete setup y esto solo lo llama.
package main

import "erpgo-pos/setup"

// posWizard delega en el asistente único.
func posWizard() error {
	return setup.Run()
}
