package grpc2

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// FiscalBlockClient gestiona la reserva y consumo de bloques fiscales offline.
// Cada caja recibe bloques exclusivos de números fiscales del servidor central.
type FiscalBlockClient struct {
	serverURL  string
	apiKey     string
	tenant     string
	terminalID string
	httpClient *http.Client
}

// NewFiscalBlockClient crea un cliente de bloques fiscales.
func NewFiscalBlockClient(serverURL, apiKey, terminalID string) *FiscalBlockClient {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 5
	tr.MaxIdleConnsPerHost = 2
	tr.IdleConnTimeout = 90 * time.Second
	return &FiscalBlockClient{
		serverURL:  serverURL,
		apiKey:     apiKey,
		terminalID: terminalID,
		httpClient: &http.Client{Timeout: 10 * time.Second, Transport: tr},
	}
}

// SetTenant fija la empresa que viaja en X-POS-Tenant.
func (f *FiscalBlockClient) SetTenant(tenant string) { f.tenant = tenant }

// SetTLSConfig aplica el TLS de la estación (CA propia o modo inseguro de LAN).
func (f *FiscalBlockClient) SetTLSConfig(cfg *tls.Config) {
	if cfg == nil {
		return
	}
	tr := f.httpClient.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = cfg
	f.httpClient.Transport = tr
}

// headers añade la identidad de la caja a cada petición.
func (f *FiscalBlockClient) headers(req *http.Request) {
	req.Header.Set("X-API-Key", f.apiKey)
	if f.terminalID != "" {
		req.Header.Set("X-Terminal-ID", f.terminalID)
	}
	if f.tenant != "" {
		req.Header.Set("X-POS-Tenant", f.tenant)
	}
}

// ReserveBlockResponse es la respuesta del servidor al reservar un bloque.
type ReserveBlockResponse struct {
	Success    bool   `json:"success"`
	Message    string `json:"message"`
	BlockID    int64  `json:"block_id"`
	BlockStart int64  `json:"block_start"`
	BlockEnd   int64  `json:"block_end"`
	UsedCount  int    `json:"used_count"`
}

// ConsumeNumberResponse es la respuesta al consumir un número fiscal.
type ConsumeNumberResponse struct {
	Success      bool   `json:"success"`
	Message      string `json:"message"`
	FiscalNumber int64  `json:"fiscal_number"`
	ControlNo    string `json:"control_no"`
	BlockID      int64  `json:"block_id"`
}

// ReserveBlock reserva un bloque de números fiscales para esta caja.
func (f *FiscalBlockClient) ReserveBlock(branchID int, series string, blockSize int) (*ReserveBlockResponse, error) {
	if f.serverURL == "" {
		return nil, fmt.Errorf("server URL not configured")
	}

	payload := map[string]interface{}{
		"terminal_id": f.terminalID,
		"branch_id":   branchID,
		"series":      series,
		"block_size":  blockSize,
	}

	body, _ := json.Marshal(payload)
	url := f.serverURL + "/api/pos/fiscal-block/reserve"

	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	f.headers(req)

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reserving block: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(respBody, &errResp)
		msg := errResp.Error
		if msg == "" {
			msg = errResp.Message
		}
		if msg == "" {
			msg = string(respBody)
		}
		return nil, fmt.Errorf("reserving block: servidor respondió %d: %s", resp.StatusCode, msg)
	}

	var result ReserveBlockResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}

	if !result.Success {
		return nil, fmt.Errorf("server rejected: %s", result.Message)
	}

	return &result, nil
}

// ConsumeNumber consume un número fiscal del bloque de la caja.
func (f *FiscalBlockClient) ConsumeNumber(blockID, saleLocalID int64) (*ConsumeNumberResponse, error) {
	if f.serverURL == "" {
		return nil, fmt.Errorf("server URL not configured")
	}

	payload := map[string]interface{}{
		"terminal_id":   f.terminalID,
		"block_id":      blockID,
		"sale_local_id": saleLocalID,
	}

	body, _ := json.Marshal(payload)
	url := f.serverURL + "/api/pos/fiscal-block/consume"

	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	f.headers(req)

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("consuming number: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(respBody, &errResp)
		msg := errResp.Error
		if msg == "" {
			msg = errResp.Message
		}
		if msg == "" {
			msg = string(respBody)
		}
		return nil, fmt.Errorf("consuming number: servidor respondió %d: %s", resp.StatusCode, msg)
	}

	var result ConsumeNumberResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}

	if !result.Success {
		return nil, fmt.Errorf("server rejected: %s", result.Message)
	}

	return &result, nil
}

// GetBlockStatus devuelve el estado del bloque activo de la caja.
func (f *FiscalBlockClient) GetBlockStatus() (map[string]interface{}, error) {
	if f.serverURL == "" {
		return nil, fmt.Errorf("server URL not configured")
	}

	url := fmt.Sprintf("%s/api/pos/fiscal-block/status?terminal_id=%s", f.serverURL, url.QueryEscape(f.terminalID))

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	f.headers(req)

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("getting block status: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	var result map[string]interface{}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}

	return result, nil
}
