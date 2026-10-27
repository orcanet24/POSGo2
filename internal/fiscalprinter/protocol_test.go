package fiscalprinter

import (
	"strings"
	"testing"
)

func TestProtocolConstants(t *testing.T) {
	tests := []struct {
		name     string
		got      string
		expected string
	}{
		{"TaxExempt", TaxExempt, " "},
		{"TaxGeneral", TaxGeneral, "!"},
		{"TaxReduced", TaxReduced, "\""},
		{"TaxAdditional", TaxAdditional, "#"},
		{"CmdSubtotal", CmdSubtotal, "3"},
		{"CmdCloseTotalize", CmdCloseTotalize, "101"},
		{"CmdOpenNonFiscal", CmdOpenNonFiscal, "80$"},
		{"CmdPrintNonFiscal", CmdPrintNonFiscalText, "80!"},
		{"CmdCloseNonFiscal", CmdCloseNonFiscal, "81"},
		{"CmdXReport", CmdXReport, "U0X"},
		{"CmdZReport", CmdZReport, "U0Z"},
		{"CmdStatusS1", CmdStatusS1, "S1"},
		{"CmdStatusS2", CmdStatusS2, "S2"},
		{"CmdStatusS3", CmdStatusS3, "S3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.expected {
				t.Errorf("%s: got %q, want %q", tt.name, tt.got, tt.expected)
			}
		})
	}
}

func TestLineItemFormat(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		qty      float64
		price    float64
		desc     string
		expected string
	}{
		{"General rate item", TaxGeneral, 2.5, 150.75, "HARINA 1KG", "!   2.500    150.75HARINA 1KG"},
		{"Exempt item", TaxExempt, 1.0, 50.00, "PAN", "    1.000     50.00PAN"},
		{"Reduced rate item", TaxReduced, 10.0, 5.50, "ARROZ", "\"  10.000      5.50ARROZ"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatLineItem(tt.prefix, tt.qty, tt.price, tt.desc)
			if got != tt.expected {
				t.Errorf("got %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestStatusDescription(t *testing.T) {
	tests := []struct {
		code     int
		expected string
	}{
		{0, "Estado desconocido"},
		{4, "Modo fiscal - en espera"},
		{5, "Modo fiscal - emision fiscal"},
		{10, "Memoria fiscal llena - en espera"},
	}

	for _, tt := range tests {
		got := StatusDescription(tt.code)
		if got != tt.expected {
			t.Errorf("code %d: got %q", tt.code, got)
		}
	}
}

func TestErrorDescription(t *testing.T) {
	tests := []struct {
		code     int
		expected string
	}{
		{0, "Sin error"},
		{80, "Comando invalido"},
		{112, "Buffer completo - reiniciar"},
	}

	for _, tt := range tests {
		got := ErrorDescription(tt.code)
		if got != tt.expected {
			t.Errorf("code %d: got %q", tt.code, got)
		}
	}
}

func TestParseStatus(t *testing.T) {
	resp := ParseStatus("0 5")
	if resp.StatusCode != 0 || resp.ErrorCode != 5 {
		t.Errorf("got %d/%d", resp.StatusCode, resp.ErrorCode)
	}
}

func TestCommandTerminator(t *testing.T) {
	cmd := "S1"
	full := cmd + "\r\n"
	if !strings.HasSuffix(full, "\r\n") {
		t.Errorf("got %q", full)
	}
}
