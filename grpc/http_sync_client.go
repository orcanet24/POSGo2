package grpc2

// http_sync_client.go — cliente HTTP(S) del POS contra ERPGo.
//
// Todas las llamadas comparten cabeceras (X-API-Key, X-Terminal-ID,
// X-POS-Tenant) y el mismo http.Client, que lleva el TLS configurado en
// config.BuildTLSConfig (CA propia o, en LAN de laboratorio, InsecureSkipVerify).
//
// Los errores se devuelven con el cuerpo del servidor recortado: en una caja sin
// técnico, el mensaje del ERP es la única pista de por qué no sube la cola.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Options agrupa lo que necesita el cliente para hablar con el ERP.
type Options struct {
	BaseURL    string
	APIKey     string
	Tenant     string
	TerminalID string
	Timeout    time.Duration
	TLSConfig  *tls.Config
}

// HTTPClient implementa SyncClient usando HTTP REST directo.
type HTTPClient struct {
	mu         sync.RWMutex
	baseURL    string
	apiKey     string
	tenant     string
	terminalID string
	timeout    time.Duration
	httpClient *http.Client
	closed     bool
}

// NewHTTPClient crea un cliente HTTP con la configuración dada.
func NewHTTPClient(opts Options) (*HTTPClient, error) {
	if strings.TrimSpace(opts.BaseURL) == "" {
		return nil, errors.New("serverURL cannot be empty")
	}
	if strings.TrimSpace(opts.APIKey) == "" {
		return nil, errors.New("apiKey cannot be empty")
	}
	if strings.TrimSpace(opts.TerminalID) == "" {
		return nil, errors.New("terminalID cannot be empty")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 25 * time.Second
	}

	tlsCfg := opts.TLSConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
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
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   true,
	}

	c := &HTTPClient{
		baseURL:    strings.TrimRight(opts.BaseURL, "/"),
		apiKey:     opts.APIKey,
		tenant:     opts.Tenant,
		terminalID: opts.TerminalID,
		timeout:    timeout,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
	}
	return c, nil
}

// SetTenant permite refrescar la empresa sin recrear el cliente (por ejemplo si
// el .env se corrige en caliente).
func (c *HTTPClient) SetTenant(tenant string) {
	c.mu.Lock()
	c.tenant = tenant
	c.mu.Unlock()
}

// BaseURL devuelve la base normalizada.
func (c *HTTPClient) BaseURL() string { return c.baseURL }

// Connect verifica conectividad y certifica la identidad de la caja.
func (c *HTTPClient) Connect(ctx context.Context) error {
	if c.isClosed() {
		return ErrClientClosed
	}
	info, err := c.Ping()
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	if !info.Success {
		return errors.New("connect: el servidor no confirmó el latido")
	}
	return nil
}

// Close libera recursos.
func (c *HTTPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.httpClient.CloseIdleConnections()
	return nil
}

func (c *HTTPClient) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

// ---------------------------------------------------------------------------
// Núcleo HTTP
// ---------------------------------------------------------------------------

// do ejecuta una petición y decodifica la respuesta en out (si no es nil).
func (c *HTTPClient) do(ctx context.Context, method, path string, payload interface{}, out interface{}) error {
	if c.isClosed() {
		return ErrClientClosed
	}

	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", path, err)
		}
		body = bytes.NewReader(raw)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, apiURL(c.baseURL, path), body)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	if c.tenant != "" {
		req.Header.Set("X-POS-Tenant", c.tenant)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", path, ErrTimeout)
		}
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return fmt.Errorf("%s: %v", path, uerr.Err)
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	defer drainBody(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%s: %w", path, ErrUnauthorized)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return errStatus(path, resp.StatusCode, raw)
	}

	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s: decode: %w", path, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Latido e identidad
// ---------------------------------------------------------------------------

// Ping consulta GET /api/pos/ping. Es el latido de la caja: barato (no baja
// catálogo) y devuelve empresa/sucursal/terminal reconocidos por el servidor.
func (c *HTTPClient) Ping() (PingInfo, error) {
	var info PingInfo
	if err := c.do(context.Background(), http.MethodGet, "/api/pos/ping", nil, &info); err != nil {
		return info, err
	}
	if !info.Success {
		return info, errors.New("el servidor no confirmó el latido")
	}
	return info, nil
}

// CheckConnection devuelve true si el latido responde.
func (c *HTTPClient) CheckConnection() (bool, error) {
	_, err := c.Ping()
	if err != nil {
		return false, nil
	}
	return true, nil
}

// ValidateAPIKey comprueba la key y devuelve la sucursal.
func (c *HTTPClient) ValidateAPIKey() (bool, BranchInfo, error) {
	var result struct {
		Valid      bool   `json:"valid"`
		BranchID   int    `json:"branch_id"`
		BranchName string `json:"branch_name"`
		Error      string `json:"error"`
	}
	payload := map[string]string{"api_key": c.apiKey}
	if err := c.do(context.Background(), http.MethodPost, "/api/pos/validate-key", payload, &result); err != nil {
		if errors.Is(err, ErrUnauthorized) {
			return false, BranchInfo{}, nil
		}
		return false, BranchInfo{}, err
	}
	info := BranchInfo{
		BranchID:   result.BranchID,
		BranchName: result.BranchName,
		TerminalID: c.terminalID,
	}
	return result.Valid, info, nil
}

// ---------------------------------------------------------------------------
// Ventas
// ---------------------------------------------------------------------------

// SyncSale envía una venta y devuelve el id remoto y el número fiscal.
func (c *HTTPClient) SyncSale(sale SaleData) (string, string, error) {
	var result SyncResponse
	if err := c.do(context.Background(), http.MethodPost, "/api/pos/sync/sale", sale, &result); err != nil {
		return "", "", err
	}
	if !result.Success {
		msg := result.Message
		if msg == "" {
			msg = result.Error
		}
		if msg == "" {
			msg = "rechazada sin motivo"
		}
		return "", "", fmt.Errorf("el servidor rechazó la venta: %s", msg)
	}
	return result.RemoteID, result.FiscalNumber, nil
}

// ---------------------------------------------------------------------------
// Catálogo
// ---------------------------------------------------------------------------

// DownloadProducts baja el catálogo de productos.
func (c *HTTPClient) DownloadProducts() ([]ProductData, error) {
	var products []ProductData
	if err := c.do(context.Background(), http.MethodGet, "/api/pos/products", nil, &products); err != nil {
		return nil, err
	}
	return products, nil
}

// DownloadCustomers baja la lista de clientes.
func (c *HTTPClient) DownloadCustomers() ([]CustomerData, error) {
	var customers []CustomerData
	if err := c.do(context.Background(), http.MethodGet, "/api/pos/customers", nil, &customers); err != nil {
		return nil, err
	}
	return customers, nil
}

// ---------------------------------------------------------------------------
// Turnos (cola offline, autenticada por API key)
// ---------------------------------------------------------------------------

// SyncShiftOpen sube la apertura de un turno.
func (c *HTTPClient) SyncShiftOpen(p ShiftOpenData) (ShiftSyncResult, error) {
	var result ShiftSyncResult
	if err := c.do(context.Background(), http.MethodPost, "/api/pos/sync/shift/open", p, &result); err != nil {
		return result, err
	}
	if !result.Success {
		return result, fmt.Errorf("apertura rechazada: %s", result.Message)
	}
	return result, nil
}

// SyncShiftClose sube el cierre de un turno.
func (c *HTTPClient) SyncShiftClose(p ShiftCloseData) (ShiftSyncResult, error) {
	var result ShiftSyncResult
	if err := c.do(context.Background(), http.MethodPost, "/api/pos/sync/shift/close", p, &result); err != nil {
		return result, err
	}
	if !result.Success {
		return result, fmt.Errorf("cierre rechazado: %s", result.Message)
	}
	return result, nil
}

// ShiftStatus consulta los turnos que el servidor tiene para esta terminal.
func (c *HTTPClient) ShiftStatus(terminalID string) ([]map[string]interface{}, error) {
	if strings.TrimSpace(terminalID) == "" {
		terminalID = c.terminalID
	}
	path := "/api/pos/sync/shift/status?terminal_id=" + url.QueryEscape(terminalID)
	var result struct {
		Success bool                     `json:"success"`
		Shifts  []map[string]interface{} `json:"shifts"`
	}
	if err := c.do(context.Background(), http.MethodGet, path, nil, &result); err != nil {
		return nil, err
	}
	return result.Shifts, nil
}

// Compile-time check
var _ SyncClient = (*HTTPClient)(nil)
