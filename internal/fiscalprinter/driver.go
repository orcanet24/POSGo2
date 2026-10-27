package fiscalprinter

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Printer represents a connection to a fiscal printer
type Printer struct {
	port     PortConn
	mu       sync.Mutex
	config   Config
	isOpen   bool
}

type Config struct {
	PortName string
	BaudRate int
	Timeout  time.Duration
}

func DefaultConfig(portName string) Config {
	return Config{
		PortName: portName,
		BaudRate: 9600,
		Timeout:  800 * time.Millisecond,
	}
}

func Open(cfg Config) (*Printer, error) {
	port, err := OpenPort(cfg)
	if err != nil {
		return nil, err
	}

	return &Printer{
		port:   port,
		config: cfg,
		isOpen: true,
	}, nil
}

func (p *Printer) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isOpen = false
	return p.port.Close()
}

func (p *Printer) IsOpen() bool {
	return p.isOpen
}

// Send sends a raw ASCII command to the printer and returns the response
func (p *Printer) Send(cmd string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	_ = p.port.ResetInputBuffer()

	command := cmd + "\r\n"
	if _, err := p.port.Write([]byte(command)); err != nil {
		return "", fmt.Errorf("error enviando comando: %w", err)
	}

	return p.readResponse()
}

func (p *Printer) readResponse() (string, error) {
	buf := make([]byte, 256)
	var result []byte
	deadline := time.Now().Add(p.config.Timeout * 2)

	for time.Now().Before(deadline) {
		n, err := p.port.Read(buf)
		if err != nil {
			if len(result) > 0 {
				return strings.TrimSpace(string(result)), nil
			}
			return "", err
		}
		if n > 0 {
			result = append(result, buf[:n]...)
			if strings.Contains(string(result), "\n") {
				return strings.TrimSpace(string(result)), nil
			}
		}
		time.Sleep(5 * time.Millisecond)
	}

	return strings.TrimSpace(string(result)), nil
}

// ---- Fiscal Documents ----

func (p *Printer) OpenInvoice(rif, name, address, phone string) error {
	p.Send("iR*" + rif)
	p.Send("iS*" + name)
	if address != "" {
		p.Send("i01" + address)
	}
	if phone != "" {
		p.Send("i02" + phone)
	}
	return nil
}

func (p *Printer) PrintItem(description string, qty, price, taxRate float64) error {
	prefix := LineItemPrefix(taxRate)
	item := FormatLineItem(prefix, qty, price, description)
	_, err := p.Send(item)
	return err
}

func (p *Printer) PrintComment(comment string) error {
	_, err := p.Send("@COMENTARIO " + comment)
	return err
}

func (p *Printer) Subtotal(print bool) error {
	if print {
		_, err := p.Send("3")
		return err
	}
	_, err := p.Send("4")
	return err
}

func (p *Printer) CloseInvoice() error {
	_, err := p.Send("101")
	return err
}

func (p *Printer) OpenCreditNote(rif, name, address string, invoiceNum, originalDate, fiscalSerial string) error {
	p.Send("iR*" + rif)
	p.Send("iS*" + name)
	if address != "" {
		p.Send("i01" + address)
	}
	if invoiceNum != "" {
		p.Send("iF*" + invoiceNum)
	}
	if originalDate != "" {
		p.Send("iD*" + originalDate)
	}
	if fiscalSerial != "" {
		p.Send("iI*" + fiscalSerial)
	}
	return nil
}

func (p *Printer) PrintCreditNoteItem(description string, qty, price float64, taxType int) error {
	item := FormatCreditNoteItem(taxType, qty, price, description)
	_, err := p.Send(item)
	return err
}

func (p *Printer) OpenDebitNote(rif, name, address string, invoiceNum, originalDate, fiscalSerial string) error {
	p.Send("iR*" + rif)
	p.Send("iS*" + name)
	if address != "" {
		p.Send("i01" + address)
	}
	if invoiceNum != "" {
		p.Send("iF*" + invoiceNum)
	}
	if originalDate != "" {
		p.Send("iD*" + originalDate)
	}
	if fiscalSerial != "" {
		p.Send("iI*" + fiscalSerial)
	}
	return nil
}

func (p *Printer) PrintDebitNoteItem(description string, qty, price float64, taxType int) error {
	item := FormatDebitNoteItem(taxType, qty, price, description)
	_, err := p.Send(item)
	return err
}

func (p *Printer) OpenNonFiscal() error {
	_, err := p.Send("80$")
	return err
}

func (p *Printer) PrintNonFiscalText(text string) error {
	_, err := p.Send("80!" + text)
	return err
}

func (p *Printer) PrintNonFiscalContent(text string) error {
	_, err := p.Send("80*" + text)
	return err
}

func (p *Printer) CloseNonFiscal() error {
	_, err := p.Send("81")
	return err
}

func (p *Printer) PrintXReport() error {
	_, err := p.Send(CmdXReport)
	return err
}

func (p *Printer) PrintZReport() error {
	_, err := p.Send(CmdZReport)
	return err
}

func (p *Printer) OpenDrawer() error {
	_, err := p.Send("0")
	return err
}

func (p *Printer) GetPrinterStatus() (PrinterStatus, error) {
	resp, err := p.Send(CmdStatusS1)
	if err != nil {
		return PrinterStatus{}, err
	}
	return ParseStatus(resp), nil
}

func (p *Printer) GetDocumentStatus() (DocumentStatus, error) {
	resp, err := p.Send(CmdStatusS2)
	if err != nil {
		return DocumentStatus{}, err
	}
	return ParseDocumentStatus(resp), nil
}

func (p *Printer) GetS1PrinterData() (*S1PrinterData, error) {
	resp, err := p.Send(CmdStatusS1)
	if err != nil {
		return nil, err
	}
	return ParseS1Data(resp), nil
}

func (p *Printer) GetS3PrinterData() (*S3PrinterData, error) {
	resp, err := p.Send(CmdStatusS3)
	if err != nil {
		return nil, err
	}
	return ParseS3Data(resp), nil
}

type PrinterStatus struct {
	StatusCode int    `json:"status_code"`
	StatusDesc string `json:"status_desc"`
	ErrorCode  int    `json:"error_code"`
	ErrorDesc  string `json:"error_desc"`
}

type DocumentStatus struct {
	Condition        int     `json:"condition"`
	TypeDocument     int     `json:"type_document"`
	QuantityArticles int     `json:"quantity_articles"`
	SubTotalBases    float64 `json:"subtotal_bases"`
	SubTotalTax      float64 `json:"subtotal_tax"`
	AmountPayable    float64 `json:"amount_payable"`
	NumberPayments   int     `json:"number_payments"`
}

type S1PrinterData struct {
	MachineNumber   string  `json:"machine_number"`
	RIF             string  `json:"rif"`
	AuditCounter    int     `json:"audit_counter"`
	DailyClosure    int     `json:"daily_closure"`
	LastInvoice     int     `json:"last_invoice"`
	LastCreditNote  int     `json:"last_credit_note"`
	LastDebitNote   int     `json:"last_debit_note"`
	LastNonFiscal   int     `json:"last_non_fiscal"`
	TotalSales      float64 `json:"total_sales"`
	CurrentDateTime string  `json:"current_date_time"`
}

type S3PrinterData struct {
	Tax1     float64 `json:"tax1"`
	Tax2     float64 `json:"tax2"`
	Tax3     float64 `json:"tax3"`
	TypeTax1 int     `json:"type_tax1"`
	TypeTax2 int     `json:"type_tax2"`
	TypeTax3 int     `json:"type_tax3"`
}

func ParseStatus(resp string) PrinterStatus {
	parts := strings.Fields(resp)
	ps := PrinterStatus{}
	if len(parts) >= 1 {
		ps.StatusCode, _ = strconv.Atoi(parts[0])
		ps.StatusDesc = StatusDescription(ps.StatusCode)
	}
	if len(parts) >= 2 {
		ps.ErrorCode, _ = strconv.Atoi(parts[1])
		ps.ErrorDesc = ErrorDescription(ps.ErrorCode)
	}
	return ps
}

func ParseDocumentStatus(resp string) DocumentStatus {
	parts := strings.Fields(resp)
	ds := DocumentStatus{}
	if len(parts) >= 1 {
		ds.Condition, _ = strconv.Atoi(parts[0])
	}
	if len(parts) >= 2 {
		ds.TypeDocument, _ = strconv.Atoi(parts[1])
	}
	if len(parts) >= 3 {
		ds.QuantityArticles, _ = strconv.Atoi(parts[2])
	}
	if len(parts) >= 4 {
		ds.SubTotalBases, _ = strconv.ParseFloat(parts[3], 64)
	}
	if len(parts) >= 5 {
		ds.SubTotalTax, _ = strconv.ParseFloat(parts[4], 64)
	}
	if len(parts) >= 6 {
		ds.AmountPayable, _ = strconv.ParseFloat(parts[5], 64)
	}
	if len(parts) >= 7 {
		ds.NumberPayments, _ = strconv.Atoi(parts[6])
	}
	return ds
}

func ParseS1Data(resp string) *S1PrinterData {
	parts := strings.Fields(resp)
	s1 := &S1PrinterData{}
	if len(parts) >= 1 {
		s1.MachineNumber = parts[0]
	}
	if len(parts) >= 2 {
		s1.RIF = parts[1]
	}
	if len(parts) >= 3 {
		s1.AuditCounter, _ = strconv.Atoi(parts[2])
	}
	if len(parts) >= 4 {
		s1.DailyClosure, _ = strconv.Atoi(parts[3])
	}
	if len(parts) >= 8 {
		s1.LastInvoice, _ = strconv.Atoi(parts[7])
	}
	return s1
}

func ParseS3Data(resp string) *S3PrinterData {
	parts := strings.Fields(resp)
	s3 := &S3PrinterData{}
	if len(parts) >= 1 {
		s3.Tax1, _ = strconv.ParseFloat(parts[0], 64)
	}
	if len(parts) >= 2 {
		s3.Tax2, _ = strconv.ParseFloat(parts[1], 64)
	}
	if len(parts) >= 3 {
		s3.Tax3, _ = strconv.ParseFloat(parts[2], 64)
	}
	if len(parts) >= 4 {
		s3.TypeTax1, _ = strconv.Atoi(parts[3])
	}
	if len(parts) >= 5 {
		s3.TypeTax2, _ = strconv.Atoi(parts[4])
	}
	if len(parts) >= 6 {
		s3.TypeTax3, _ = strconv.Atoi(parts[5])
	}
	return s3
}
