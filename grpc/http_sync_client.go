package grpc2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// HTTPClient implementa SyncClient usando HTTP REST directo.
type HTTPClient struct {
	mu         sync.RWMutex
	baseURL    string
	apiKey     string
	terminalID string
	httpClient *http.Client
	closed     bool
}

// apiURLHttp construye URL completa desde base, manejando scheme.
func apiURLHttp(baseURL, path string) string {
	base := strings.TrimRight(baseURL, "/")
	if len(base) > 7 && base[:7] == "http://" {
		// ok
	} else if len(base) > 8 && base[:8] == "https://" {
		// ok
	} else {
		base = "http://" + base
	}
	return fmt.Sprintf("%s%s", base, path)
}

// NewHTTPClient crea un nuevo cliente HTTP.
func NewHTTPClient(baseURL, apiKey, terminalID string) (*HTTPClient, error) {
	if baseURL == "" {
		return nil, errors.New("baseURL cannot be empty")
	}
	if apiKey == "" {
		return nil, errors.New("apiKey cannot be empty")
	}
	if terminalID == "" {
		return nil, errors.New("terminalID cannot be empty")
	}

	transport := &http.Transport{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     90 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
	}

	c := &HTTPClient{
		baseURL:    baseURL,
		apiKey:     apiKey,
		terminalID: terminalID,
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
	}

	return c, nil
}

// Connect verifica conectividad con ERPGo.
func (c *HTTPClient) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return errors.New("client is closed")
	}

	ok, err := c.CheckConnection()
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	if !ok {
		return errors.New("server unreachable")
	}
	return nil
}

// Close libera recursos.
func (c *HTTPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true
	c.httpClient.CloseIdleConnections()
	return nil
}

// CheckConnection verifica conectividad con ERPGo.
func (c *HTTPClient) CheckConnection() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := apiURLHttp(c.baseURL, "/api/pos/products")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, nil
	}
	defer drain(resp.Body)

	return resp.StatusCode == http.StatusOK, nil
}

// ValidateAPIKey valida la API key.
func (c *HTTPClient) ValidateAPIKey() (bool, BranchInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	url := apiURLHttp(c.baseURL, "/api/pos/validate-key")
	body := []byte(fmt.Sprintf(`{"api_key":"%s"}`, c.apiKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, BranchInfo{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, BranchInfo{}, fmt.Errorf("validate: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized {
		return false, BranchInfo{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, BranchInfo{}, fmt.Errorf("validate: HTTP %d", resp.StatusCode)
	}

	var info BranchInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return false, BranchInfo{}, err
	}
	return true, info, nil
}

// SyncSale envía una venta a ERPGo.
func (c *HTTPClient) SyncSale(sale SaleData) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	body, err := json.Marshal(sale)
	if err != nil {
		return "", "", fmt.Errorf("marshal: %w", err)
	}

	url := apiURLHttp(c.baseURL, "/api/pos/sync/sale")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("sync sale: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", "", fmt.Errorf("sync sale HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var result SyncResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", fmt.Errorf("decode: %w", err)
	}

	if !result.Success {
		return "", "", fmt.Errorf("server rejected: %s", result.Message)
	}

	return result.RemoteID, result.FiscalNumber, nil
}

// DownloadProducts descarga catálogo de productos.
func (c *HTTPClient) DownloadProducts() ([]ProductData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	url := apiURLHttp(c.baseURL, "/api/pos/products")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download products: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("download products HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var products []ProductData
	if err := json.NewDecoder(resp.Body).Decode(&products); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	return products, nil
}

// DownloadCustomers descarga lista de clientes.
func (c *HTTPClient) DownloadCustomers() ([]CustomerData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	url := apiURLHttp(c.baseURL, "/api/pos/customers")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download customers: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("download customers HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var customers []CustomerData
	if err := json.NewDecoder(resp.Body).Decode(&customers); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	return customers, nil
}

// ShiftOpen abre un turno en ERPGo.
func (c *HTTPClient) ShiftOpen(terminalID string, openingAmount, openingAmountUSD float64) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]interface{}{
		"terminal_id":        terminalID,
		"opening_amount":     openingAmount,
		"opening_amount_usd": openingAmountUSD,
	})

	url := apiURLHttp(c.baseURL, "/api/pos/shift/open")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("shift open: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("shift open HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var result SyncResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode: %w", err)
	}

	if !result.Success {
		return "", fmt.Errorf("server rejected shift open: %s", result.Message)
	}

	return result.RemoteID, nil
}

// ShiftClose cierra un turno en ERPGo.
func (c *HTTPClient) ShiftClose(terminalID string, expectedBalance, expectedBalanceUSD float64, closeNote, closureType, supervisorID, supervisorCode string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]interface{}{
		"terminal_id":          terminalID,
		"expected_balance":     expectedBalance,
		"expected_balance_usd": expectedBalanceUSD,
		"close_note":           closeNote,
		"closure_type":         closureType,
		"supervisor_id":        supervisorID,
		"supervisor_code":      supervisorCode,
	})

	url := apiURLHttp(c.baseURL, "/api/pos/shift/close")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("shift close: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("shift close HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var result SyncResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode: %w", err)
	}

	if !result.Success {
		return "", fmt.Errorf("server rejected shift close: %s", result.Message)
	}

	return result.RemoteID, nil
}

// ShiftStatus consulta el estado del turno.
func (c *HTTPClient) ShiftStatus(terminalID string) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	url := fmt.Sprintf("%s/api/pos/shift/status?terminal_id=%s", c.baseURL, terminalID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("shift status: %w", err)
	}
	defer drain(resp.Body)

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("shift status HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	return result, nil
}

// drain lee y descarta el body.
func drain(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 8*1024))
	_ = body.Close()
}

// Compile-time check
var _ SyncClient = (*HTTPClient)(nil)
