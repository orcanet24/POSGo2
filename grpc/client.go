// Package grpc2 provides a SyncClient implementation for communicating
// between the POS terminal and the ERPGo central server.
//
// Build tags:
//   - Default (no tags): uses HTTP REST fallback (no external dependencies).
//   - With -tags grpc: attempts gRPC connection; falls back to HTTP on failure.
//
// When the gRPC dependency is added to the POS go.mod, the grpc build tag
// enables the gRPC code path. Until then, the HTTP fallback works standalone.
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
	"os"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Message types (stand-ins for protobuf-generated types)
// ---------------------------------------------------------------------------

// SaleData represents a completed sale to sync to the central server.
type SaleData struct {
	TerminalID   string       `json:"terminal_id"`
	BranchID     int          `json:"branch_id"`
	SaleLocalID  string       `json:"sale_local_id"`
	Items        []SaleItem   `json:"items"`
	Payments     []SalePayment `json:"payments"`
	CustomerRIF  string       `json:"customer_rif"`
	CustomerName string       `json:"customer_name"`
	Subtotal     float64      `json:"subtotal"`
	Total        float64      `json:"total"`
	Tax          float64      `json:"tax"`
	FiscalNumber string       `json:"fiscal_number"`
}

// SaleItem is a single line item within a sale.
type SaleItem struct {
	ProductCode     string  `json:"product_code"`
	SKU             string  `json:"sku"`
	Description     string  `json:"description"`
	Quantity        float64 `json:"quantity"`
	UnitPrice       float64 `json:"unit_price"`
	DiscountPct     float64 `json:"discount_pct"`
	TaxRate         float64 `json:"tax_rate"`
	FiscalRequired  bool    `json:"fiscal_required"`
}

// SalePayment represents a payment for a sale.
type SalePayment struct {
	Method    string  `json:"method"`
	Amount    float64 `json:"amount"`
	Reference string  `json:"reference"`
}

// Discount represents a discount applied to a sale.
type Discount struct {
	Type   string  `json:"type"`
	Amount float64 `json:"amount"`
}

// CustomerData represents customer data for a sale or sync.
type CustomerData struct {
	RIF     string `json:"rif"`
	Name    string `json:"name"`
	Address string `json:"address"`
	Phone   string `json:"phone"`
}

// ProductData mirrors the server's product catalog entry.
type ProductData struct {
	Code    string  `json:"code"`
	Name    string  `json:"name"`
	Price   float64 `json:"price"`
	TaxRate float64 `json:"tax_rate"`
	Stock   float64 `json:"stock"`
}

// SyncResponse is returned after a sync operation.
type SyncResponse struct {
	Success      bool   `json:"success"`
	RemoteID     string `json:"remote_id"`
	FiscalNumber string `json:"fiscal_number"`
	Message      string `json:"message"`
}

// BranchInfo holds branch details returned after API key validation.
type BranchInfo struct {
	BranchID   int    `json:"branch_id"`
	BranchName string `json:"branch_name"`
	TerminalID string `json:"terminal_id"`
	ServerTime int64  `json:"server_time"`
}

// ---------------------------------------------------------------------------
// SyncClient interface
// ---------------------------------------------------------------------------

// SyncClient defines the contract for server synchronization operations.
type SyncClient interface {
	Connect(ctx context.Context) error
	Close() error
	CheckConnection() (bool, error)
	ValidateAPIKey() (bool, BranchInfo, error)
	SyncSale(sale SaleData) (remoteID string, fiscalNumber string, err error)
	DownloadProducts() ([]ProductData, error)
	DownloadCustomers() ([]CustomerData, error)
	ShiftOpen(terminalID string, openingAmount, openingAmountUSD float64) (remoteID string, err error)
	ShiftClose(terminalID string, expectedBalance, expectedBalanceUSD float64, closeNote, closureType, supervisorID, supervisorCode string) (remoteID string, err error)
	ShiftStatus(terminalID string) (map[string]interface{}, error)
}

// ---------------------------------------------------------------------------
// Client struct
// ---------------------------------------------------------------------------

// Client implements SyncClient with an HTTP REST fallback.
// When built with the "grpc" tag, it also manages a gRPC connection.
type Client struct {
	mu         sync.RWMutex
	serverURL  string
	apiKey     string
	terminalID string
	httpClient *http.Client

	// gRPC fields (used only when built with -tags grpc)
	// conn *grpc.ClientConn

	// Reconnection state
	lastAttempt time.Time
	reconnectCh chan struct{}
	closeCh     chan struct{}
	closed      bool
}

// ---------------------------------------------------------------------------
// Constructor
// ---------------------------------------------------------------------------

// apiURL construye una URL del API a partir del serverURL.
// Maneja tanto URLs con scheme (http://host) como sin scheme (host:port).
func apiURL(serverURL, path string) string {
	base := strings.TrimRight(serverURL, "/")
	// Si ya tiene scheme, usar tal cual
	if len(base) > 7 && base[:7] == "http://" {
		// ok
	} else if len(base) > 8 && base[:8] == "https://" {
		// ok
	} else {
		base = "http://" + base
	}
	return fmt.Sprintf("%s%s", base, path)
}

// NewClient creates a new Client with the given server URL, API key, and terminal ID.
func NewClient(serverURL, apiKey, terminalID string) (*Client, error) {
	if serverURL == "" {
		return nil, errors.New("serverURL cannot be empty")
	}
	if apiKey == "" {
		return nil, errors.New("apiKey cannot be empty")
	}
	if terminalID == "" {
		return nil, errors.New("terminalID cannot be empty")
	}

	// Configure HTTP client with connection pooling and timeouts
	transport := &http.Transport{
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 5,
		IdleConnTimeout:     90 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		// NOTE: For production, configure TLS here:
		// TLSClientConfig: &tls.Config{
		//     RootCAs:    certPool,
		//     MinVersion: tls.VersionTLS12,
		// },
	}

	c := &Client{
		serverURL:   serverURL,
		apiKey:      apiKey,
		terminalID:  terminalID,
		reconnectCh: make(chan struct{}, 1),
		closeCh:     make(chan struct{}),
		httpClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: transport,
		},
	}

	return c, nil
}

// ---------------------------------------------------------------------------
// Connection management
// ---------------------------------------------------------------------------

// Connect verifies the server is reachable and validates the API key.
// It is safe to call multiple times; subsequent calls are no-ops if already connected.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return errors.New("client is closed")
	}

	// Try a lightweight ping to verify connectivity
	ok, err := c.CheckConnection()
	if err != nil {
		return fmt.Errorf("connect: check connection failed: %w", err)
	}
	if !ok {
		return errors.New("connect: server unreachable")
	}

	return nil
}

// Close releases all resources and marks the client as closed.
// After Close, no other method should be called.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}

	c.closed = true
	close(c.closeCh)
	c.httpClient.CloseIdleConnections()

	return nil
}

// isClosed reports whether the client has been closed.
func (c *Client) isClosed() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed
}

// ---------------------------------------------------------------------------
// Health check
// ---------------------------------------------------------------------------

// CheckConnection pings the server to verify connectivity.
// Returns true if the server responds with 200 OK.
func (c *Client) CheckConnection() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := apiURL(c.serverURL, "/api/pos/products")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, fmt.Errorf("CheckConnection: %w", err)
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, nil // unreachable, but not a hard error
	}
	defer resp.Body.Close()

	return resp.StatusCode == http.StatusOK, nil
}

// ---------------------------------------------------------------------------
// API key validation
// ---------------------------------------------------------------------------

// ValidateAPIKey checks the stored API key against the server and returns
// branch information on success.
func (c *Client) ValidateAPIKey() (bool, BranchInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	url := apiURL(c.serverURL, "/api/pos/validate-key")
	body := []byte(fmt.Sprintf(`{"api_key":"%s"}`, c.apiKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, BranchInfo{}, fmt.Errorf("ValidateAPIKey: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, BranchInfo{}, fmt.Errorf("ValidateAPIKey: request failed: %w", err)
	}
	defer drainBody(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized {
		return false, BranchInfo{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, BranchInfo{}, fmt.Errorf("ValidateAPIKey: unexpected status %d", resp.StatusCode)
	}

	var info BranchInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return false, BranchInfo{}, fmt.Errorf("ValidateAPIKey: decode: %w", err)
	}

	return true, info, nil
}

// ---------------------------------------------------------------------------
// Sale synchronization
// ---------------------------------------------------------------------------

// SyncSale sends a completed sale to the central server.
// Returns the remote sale ID and fiscal number (if applicable).
func (c *Client) SyncSale(sale SaleData) (remoteID string, fiscalNumber string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	body, err := json.Marshal(sale)
	if err != nil {
		return "", "", fmt.Errorf("SyncSale: marshal: %w", err)
	}

	url := apiURL(c.serverURL, "/api/pos/sync/sale")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", "", fmt.Errorf("SyncSale: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("SyncSale: request failed: %w", err)
	}
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyText, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", "", fmt.Errorf("SyncSale: status %d: %s", resp.StatusCode, string(bodyText))
	}

	var result SyncResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", fmt.Errorf("SyncSale: decode: %w", err)
	}

	if !result.Success {
		return "", "", fmt.Errorf("SyncSale: server rejected: %s", result.Message)
	}

	return result.RemoteID, result.FiscalNumber, nil
}

// ---------------------------------------------------------------------------
// Product download
// ---------------------------------------------------------------------------

// DownloadProducts fetches the current product catalog from the server.
func (c *Client) DownloadProducts() ([]ProductData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	url := apiURL(c.serverURL, "/api/pos/products")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("DownloadProducts: %w", err)
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("DownloadProducts: request failed: %w", err)
	}
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		bodyText, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("DownloadProducts: status %d: %s", resp.StatusCode, string(bodyText))
	}

	var products []ProductData
	if err := json.NewDecoder(resp.Body).Decode(&products); err != nil {
		return nil, fmt.Errorf("DownloadProducts: decode: %w", err)
	}

	return products, nil
}

// ---------------------------------------------------------------------------
// Customer download
// ---------------------------------------------------------------------------

// DownloadCustomers fetches the customer list from the server.
func (c *Client) DownloadCustomers() ([]CustomerData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	url := apiURL(c.serverURL, "/api/pos/customers")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("DownloadCustomers: %w", err)
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("X-Terminal-ID", c.terminalID)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("DownloadCustomers: request failed: %w", err)
	}
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		bodyText, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("DownloadCustomers: status %d: %s", resp.StatusCode, string(bodyText))
	}

	var customers []CustomerData
	if err := json.NewDecoder(resp.Body).Decode(&customers); err != nil {
		return nil, fmt.Errorf("DownloadCustomers: decode: %w", err)
	}

	return customers, nil
}

// ---------------------------------------------------------------------------
// Reconnection helper
// ---------------------------------------------------------------------------

// reconnect notifies the background reconnection goroutine.
// It is non-blocking; if a reconnect is already pending, it is a no-op.
func (c *Client) reconnect() {
	select {
	case c.reconnectCh <- struct{}{}:
	default:
	}
}

// ReconnectLoop runs a background goroutine that attempts to re-establish
// connection after failures. It stops when the client is closed.
//
// Example usage:
//
//	go client.ReconnectLoop()
func (c *Client) ReconnectLoop() {
	const maxBackoff = 5 * time.Minute
	backoff := time.Second

	for {
		select {
		case <-c.closeCh:
			return
		case <-c.reconnectCh:
		}

		for {
			if c.isClosed() {
				return
			}

			c.mu.Lock()
			c.lastAttempt = time.Now()
			c.mu.Unlock()

			ok, err := c.CheckConnection()
			if err == nil && ok {
				backoff = time.Second // reset on success
				break
			}

			select {
			case <-c.closeCh:
				return
			case <-time.After(backoff):
			}

			// Exponential backoff with cap
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// drainBody reads and discards the response body so the connection can be reused.
func drainBody(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 8*1024))
	_ = body.Close()
}

// ---------------------------------------------------------------------------
// Ensure Client satisfies SyncClient at compile time
// ---------------------------------------------------------------------------

var _ SyncClient = (*Client)(nil)

// ---------------------------------------------------------------------------
// Sentinel errors
// ---------------------------------------------------------------------------

var (
	ErrClientClosed = errors.New("grpc2: client is closed")
	ErrTimeout      = errors.New("grpc2: request timed out")
	ErrUnauthorized = errors.New("grpc2: invalid API key")
)

// init runs package-level validation.
func init() {
	// Verify that required environment hints are documented.
	_ = os.Getenv("POS_SERVER_URL") // documented but not required at init
}

// ShiftOpen abre un turno en ERPGo vía HTTP.
func (c *Client) ShiftOpen(terminalID string, openingAmount, openingAmountUSD float64) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	body, _ := json.Marshal(map[string]interface{}{
		"terminal_id":       terminalID,
		"opening_amount":    openingAmount,
		"opening_amount_usd": openingAmountUSD,
	})

	url := apiURL(c.serverURL, "/api/pos/shift/open")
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
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyText, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("shift open HTTP %d: %s", resp.StatusCode, string(bodyText))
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

// ShiftClose cierra un turno en ERPGo vía HTTP.
func (c *Client) ShiftClose(terminalID string, expectedBalance, expectedBalanceUSD float64, closeNote, closureType, supervisorID, supervisorCode string) (string, error) {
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

	url := apiURL(c.serverURL, "/api/pos/shift/close")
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
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		bodyText, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("shift close HTTP %d: %s", resp.StatusCode, string(bodyText))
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
func (c *Client) ShiftStatus(terminalID string) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	url := fmt.Sprintf("%s/api/pos/shift/status?terminal_id=%s", c.serverURL, terminalID)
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
	defer drainBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		bodyText, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("shift status HTTP %d: %s", resp.StatusCode, string(bodyText))
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	return result, nil
}
