package fiscalprinter

import (
	"fmt"
	"strings"
)

// PrinterDriver is the unified interface for all fiscal printer brands.
type PrinterDriver interface {
	Open(port string, baud int) error
	Close() error
	SendCommand(cmd string) (string, error)
	OpenInvoice() error
	PrintItem(desc string, qty, price float64, taxType int) error
	Subtotal() (string, error)
	TotalTender(method int, amount float64) error
	CloseInvoice() (string, error)
	GetStatus() (map[string]interface{}, error)
	PrintXReport() (string, error)
	PrintZReport() (string, error)
	OpenDrawer() error
}

// NewDriver creates a PrinterDriver for the given brand.
func NewDriver(brand string) (PrinterDriver, error) {
	switch strings.ToLower(brand) {
	case "tfhka":
		return &TFHKADriver{}, nil
	case "hasar":
		return &HasarDriver{printer: NewHasarPrinter()}, nil
	case "bixolon":
		return &BixolonDriver{}, nil
	case "epson":
		return &EpsonDriver{}, nil
	default:
		return nil, fmt.Errorf("marca de impresora fiscal no soportada: %s", brand)
	}
}

// ---- TFHKA Adapter ----

type TFHKADriver struct {
	printer *Printer
}

func (d *TFHKADriver) Open(port string, baud int) error {
	cfg := DefaultConfig(port)
	if baud > 0 {
		cfg.BaudRate = baud
	}
	p, err := Open(cfg)
	if err != nil {
		return err
	}
	d.printer = p
	return nil
}

func (d *TFHKADriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *TFHKADriver) SendCommand(cmd string) (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(cmd)
}

func (d *TFHKADriver) OpenInvoice() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	_, err := d.printer.Send("iS*CONSUMIDOR FINAL")
	return err
}

func (d *TFHKADriver) PrintItem(desc string, qty, price float64, taxType int) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	return d.printer.PrintItem(desc, qty, price, float64(taxType))
}

func (d *TFHKADriver) Subtotal() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send("4")
}

func (d *TFHKADriver) TotalTender(method int, amount float64) error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	_, err := d.printer.Send("101")
	return err
}

func (d *TFHKADriver) CloseInvoice() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send("101")
}

func (d *TFHKADriver) GetStatus() (map[string]interface{}, error) {
	if d.printer == nil {
		return nil, fmt.Errorf("impresora no abierta")
	}
	st, err := d.printer.GetPrinterStatus()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": st.StatusCode,
		"status_desc": st.StatusDesc,
		"error_code":  st.ErrorCode,
		"error_desc":  st.ErrorDesc,
		"brand":       "tfhka",
	}, nil
}

func (d *TFHKADriver) PrintXReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(CmdXReport)
}

func (d *TFHKADriver) PrintZReport() (string, error) {
	if d.printer == nil {
		return "", fmt.Errorf("impresora no abierta")
	}
	return d.printer.Send(CmdZReport)
}

func (d *TFHKADriver) OpenDrawer() error {
	if d.printer == nil {
		return fmt.Errorf("impresora no abierta")
	}
	_, err := d.printer.Send("0")
	return err
}

// ---- Hasar Adapter ----

type HasarDriver struct {
	printer *HasarPrinter
}

func (d *HasarDriver) Open(port string, baud int) error {
	if baud == 0 {
		baud = 9600
	}
	return d.printer.Open(port, baud)
}

func (d *HasarDriver) Close() error {
	return d.printer.Close()
}

func (d *HasarDriver) SendCommand(cmd string) (string, error) {
	return d.printer.SendCommand(cmd)
}

func (d *HasarDriver) OpenInvoice() error {
	return d.printer.OpenInvoice()
}

func (d *HasarDriver) PrintItem(desc string, qty, price float64, taxType int) error {
	return d.printer.PrintItem(desc, qty, price, taxType)
}

func (d *HasarDriver) Subtotal() (string, error) {
	return "", d.printer.Subtotal()
}

func (d *HasarDriver) TotalTender(method int, amount float64) error {
	methods := []string{PaymentCash, PaymentCard, PaymentCheck, PaymentCredit, PaymentElectronic}
	m := PaymentCash
	if method >= 0 && method < len(methods) {
		m = methods[method]
	}
	return d.printer.TotalTender(m, amount)
}

func (d *HasarDriver) CloseInvoice() (string, error) {
	return "", d.printer.CloseInvoice()
}

func (d *HasarDriver) GetStatus() (map[string]interface{}, error) {
	st, err := d.printer.Status()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": st.StatusCode,
		"status_desc": st.StatusMessage,
		"error_code":  st.ErrorCode,
		"error_desc":  st.ErrorMessage,
		"brand":       "hasar",
	}, nil
}

func (d *HasarDriver) PrintXReport() (string, error) {
	return "", d.printer.PrintXReport()
}

func (d *HasarDriver) PrintZReport() (string, error) {
	return "", d.printer.PrintZReport()
}

func (d *HasarDriver) OpenDrawer() error {
	return d.printer.OpenDrawer(0)
}

// ---- Bixolon Adapter ----

type BixolonDriver struct {
	printer *BixolonPrinter
}

func (d *BixolonDriver) Open(port string, baud int) error {
	if baud == 0 {
		baud = 9600
	}
	cfg := DefaultBixolonConfig(port)
	cfg.BaudRate = baud
	p, err := NewBixolonPrinter(cfg)
	if err != nil {
		return err
	}
	d.printer = p
	return nil
}

func (d *BixolonDriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *BixolonDriver) SendCommand(cmd string) (string, error) {
	return d.printer.sendCommand(cmd)
}

func (d *BixolonDriver) OpenInvoice() error {
	return d.printer.OpenFiscalReceipt()
}

func (d *BixolonDriver) PrintItem(desc string, qty, price float64, taxType int) error {
	taxStr := "general"
	switch taxType {
	case 0:
		taxStr = "exempt"
	case 1:
		taxStr = "general"
	case 2:
		taxStr = "reduced"
	case 3:
		taxStr = "additional"
	}
	return d.printer.PrintLineItem(desc, qty, price, taxStr, ItemQualifierSale)
}

func (d *BixolonDriver) Subtotal() (string, error) {
	return "", d.printer.Subtotal()
}

func (d *BixolonDriver) TotalTender(method int, amount float64) error {
	methods := []string{PayMethodCash, PayMethodCard, PayMethodCheck, PayMethodCredit}
	m := PayMethodCash
	if method >= 0 && method < len(methods) {
		m = methods[method]
	}
	return d.printer.TotalTender(m, amount)
}

func (d *BixolonDriver) CloseInvoice() (string, error) {
	return "", d.printer.CloseFiscalReceipt()
}

func (d *BixolonDriver) GetStatus() (map[string]interface{}, error) {
	ibr, err := d.printer.StatusRequest(StatusModeGeneral)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": ibr.Code,
		"status_desc": ibr.Message,
		"brand":       "bixolon",
	}, nil
}

func (d *BixolonDriver) PrintXReport() (string, error) {
	return "", d.printer.PrintXReport()
}

func (d *BixolonDriver) PrintZReport() (string, error) {
	return "", d.printer.PrintZReport()
}

func (d *BixolonDriver) OpenDrawer() error {
	return d.printer.OpenDrawer(Drawer1)
}

// ---- Epson Adapter ----

type EpsonDriver struct {
	printer *EpsonPrinter
}

func (d *EpsonDriver) Open(port string, baud int) error {
	if baud == 0 {
		baud = 115200
	}
	cfg := DefaultEpsonConfig(port)
	cfg.BaudRate = baud
	p, err := NewEpsonPrinter(cfg)
	if err != nil {
		return err
	}
	d.printer = p
	return nil
}

func (d *EpsonDriver) Close() error {
	if d.printer == nil {
		return nil
	}
	return d.printer.Close()
}

func (d *EpsonDriver) SendCommand(cmd string) (string, error) {
	return d.printer.Send(cmd)
}

func (d *EpsonDriver) OpenInvoice() error {
	return d.printer.OpenFiscalReceipt()
}

func (d *EpsonDriver) PrintItem(desc string, qty, price float64, taxType int) error {
	return d.printer.PrintLineItem(desc, qty, price, taxType, "")
}

func (d *EpsonDriver) Subtotal() (string, error) {
	return "", d.printer.Subtotal()
}

func (d *EpsonDriver) TotalTender(method int, amount float64) error {
	return d.printer.TotalTender(fmt.Sprintf("%d", method), amount)
}

func (d *EpsonDriver) CloseInvoice() (string, error) {
	return "", d.printer.CloseFiscalReceipt()
}

func (d *EpsonDriver) GetStatus() (map[string]interface{}, error) {
	st, err := d.printer.GetPrinterStatus()
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"status_code": st.StatusCode,
		"status_desc": st.StatusDesc,
		"error_code":  st.ErrorCode,
		"error_desc":  st.ErrorDesc,
		"brand":       "epson",
	}, nil
}

func (d *EpsonDriver) PrintXReport() (string, error) {
	return "", d.printer.PrintXReport()
}

func (d *EpsonDriver) PrintZReport() (string, error) {
	return "", d.printer.PrintZReport()
}

func (d *EpsonDriver) OpenDrawer() error {
	return d.printer.OpenDrawer(0)
}

// ---- Compile-time interface checks ----

var (
	_ PrinterDriver = (*TFHKADriver)(nil)
	_ PrinterDriver = (*HasarDriver)(nil)
	_ PrinterDriver = (*BixolonDriver)(nil)
	_ PrinterDriver = (*EpsonDriver)(nil)
)
