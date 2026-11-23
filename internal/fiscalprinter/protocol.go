package fiscalprinter

import (
	"fmt"
)

// Protocol constants for TFHKA (The Factory HKA) fiscal printers
// Based on TFHKA Venezuela VB SDK v1.3 and manual

// Tax type prefixes for line items
const (
	TaxExempt     = " "  // 0x20 - Producto Exento
	TaxGeneral    = "!"  // 0x21 - Tasa General (12%)
	TaxReduced    = "\"" // 0x22 - Tasa Reducida
	TaxAdditional = "#"  // 0x23 - Tasa Adicional
)

// Fiscal document commands
const (
	CmdSubtotal       = "3"   // Imprimir subtotal
	CmdSubtotalSilent = "4"   // Subtotal sin imprimir
	CmdTotalTender    = "100" // Aplicar importe pagado (seguido de "BS%.2f")
	CmdCloseTotalize  = "101" // Totalizar y cerrar
	CmdOpenDrawer     = "0"   // Abrir gaveta
)

// Non-fiscal document commands
const (
	CmdOpenNonFiscal      = "80$" // Abrir documento no fiscal
	CmdPrintNonFiscalText = "80!" // Texto no fiscal
	CmdPrintNonFiscalCnt  = "80*" // Contenido no fiscal
	CmdCloseNonFiscal     = "81"  // Cerrar no fiscal
)

// Report commands
const (
	CmdXReport  = "U0X" // Reporte X actual
	CmdX2Report = "U1X" // Reporte X2
	CmdZReport  = "U0Z" // Reporte Z
	CmdZ2Report = "U1Z" // Reporte Z2
)

// Status commands
const (
	CmdStatusS1  = "S1"  // Parametros generales
	CmdStatusS2  = "S2"  // Montos documento en curso
	CmdStatusS3  = "S3"  // Configuracion tasas
	CmdStatusS4  = "S4"  // Medios de pago
	CmdStatusS5  = "S5"  // Memoria auditoria
	CmdStatusS6  = "S6"  // Modo SLIP
	CmdStatusS7  = "S7"  // Modo SLIP MICR
	CmdStatusS8E = "S8E" // Encabezados (8 lineas)
	CmdStatusS8P = "S8P" // Pie ticket (8 lineas)
)

// Credit/Debit note tax type prefix (Chr(96) = backtick)
const CBTaxPrefix = "`"

// LineItemPrefix returns the prefix character for a tax type
func LineItemPrefix(taxRate float64) string {
	switch {
	case taxRate == 0:
		return TaxExempt
	case taxRate < 12:
		return TaxReduced
	case taxRate >= 12:
		return TaxAdditional
	default:
		return TaxGeneral
	}
}

// FormatLineItem formats a line item: Prefix(1) + Qty(8.3) + Price(10.2) + Desc
func FormatLineItem(prefix string, qty, price float64, description string) string {
	qtyStr := fmt.Sprintf("%8.3f", qty)
	priceStr := fmt.Sprintf("%10.2f", price)
	return prefix + qtyStr + priceStr + description
}

// FormatCreditNoteItem formats a line item for credit notes (d + tax type)
func FormatCreditNoteItem(taxType int, qty, price float64, description string) string {
	qtyStr := fmt.Sprintf("%8.3f", qty)
	priceStr := fmt.Sprintf("%10.2f", price)
	return fmt.Sprintf("d%d%s%s%s", taxType, qtyStr, priceStr, description)
}

// FormatDebitNoteItem formats a line item for debit notes (Chr(96) + tax type)
func FormatDebitNoteItem(taxType int, qty, price float64, description string) string {
	qtyStr := fmt.Sprintf("%8.3f", qty)
	priceStr := fmt.Sprintf("%10.2f", price)
	return fmt.Sprintf("`%d%s%s%s", taxType, qtyStr, priceStr, description)
}

// StatusDescription returns the description for a status code (Anexo 1)
func StatusDescription(code int) string {
	switch code {
	case 0x00:
		return "Estado desconocido"
	case 0x01:
		return "Modo prueba - en espera"
	case 0x02:
		return "Modo prueba - emision fiscal"
	case 0x03:
		return "Modo prueba - emision no fiscal"
	case 0x04:
		return "Modo fiscal - en espera"
	case 0x05:
		return "Modo fiscal - emision fiscal"
	case 0x06:
		return "Modo fiscal - emision no fiscal"
	case 0x07:
		return "Fiscal casi llena - en espera"
	case 0x08:
		return "Fiscal casi llena - emision fiscal"
	case 0x09:
		return "Fiscal casi llena - emision no fiscal"
	case 0x0A:
		return "Memoria fiscal llena - en espera"
	case 0x0B:
		return "Memoria fiscal llena - emision fiscal"
	case 0x0C:
		return "Memoria fiscal llena - emision no fiscal"
	default:
		return fmt.Sprintf("Estado desconocido (0x%02X)", code)
	}
}

// ErrorDescription returns the description for an error code (Anexo 2)
func ErrorDescription(code int) string {
	switch code {
	case 0x00:
		return "Sin error"
	case 0x01:
		return "Fin papel"
	case 0x02:
		return "Error mecanico papel"
	case 0x03:
		return "Fin papel + error mecanico"
	case 0x50:
		return "Comando invalido"
	case 0x54:
		return "Tasa invalida"
	case 0x58:
		return "Sin directivas"
	case 0x5C:
		return "Comando invalido"
	case 0x60:
		return "Error fiscal"
	case 0x64:
		return "Error memoria fiscal"
	case 0x6C:
		return "Memoria fiscal llena"
	case 0x70:
		return "Buffer completo - reiniciar"
	case 0x80:
		return "Error comunicacion"
	case 0x89:
		return "Sin respuesta"
	case 0x90:
		return "Error LRC"
	case 0x91:
		return "Error interno API"
	case 0x99:
		return "Error apertura archivo"
	default:
		return fmt.Sprintf("Error desconocido (0x%02X)", code)
	}
}
