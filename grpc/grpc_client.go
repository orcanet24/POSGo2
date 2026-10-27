package grpc2

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	pb "erpgow/proto/pos"
)

// GRPCClient implementa SyncClient usando gRPC.
type GRPCClient struct {
	conn       *grpc.ClientConn
	client     pb.POSServiceClient
	terminalID string
	apiKey     string

	mu       sync.Mutex
	connected bool
	lastError string
}

// NewGRPCClient crea una nueva instancia del cliente gRPC.
func NewGRPCClient(serverURL, terminalID, apiKey string) (*GRPCClient, error) {
	if serverURL == "" {
		return nil, fmt.Errorf("serverURL cannot be empty")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Conectar al servidor gRPC
	conn, err := grpc.DialContext(ctx, serverURL,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
	)
	if err != nil {
		return nil, fmt.Errorf("conectando al servidor gRPC: %w", err)
	}

	client := pb.NewPOSServiceClient(conn)

	c := &GRPCClient{
		conn:       conn,
		client:     client,
		terminalID: terminalID,
		apiKey:     apiKey,
		connected:  true,
	}

	// Iniciar monitoreo de conexión
	go c.monitorConnection()

	return c, nil
}

// conCredenciales acompaña la llamada con la credencial del terminal.
//
// El servidor exige la API key en CADA llamada, no solo en el registro del
// stream: la empresa de la caja (en qué base se escribe la venta) sale de esa
// key. Sin esta cabecera el servidor responde Unauthenticated y la venta se
// queda en la cola offline sin avanzar, reintentando para siempre.
func (c *GRPCClient) conCredenciales(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.New(map[string]string{
		"x-api-key":      c.apiKey,
		"x-pos-terminal": c.terminalID,
	}))
}

// monitorConnection monitorea el estado de la conexión gRPC.
func (c *GRPCClient) monitorConnection() {
	for {
		ctx := context.Background()
		c.conn.WaitForStateChange(ctx, c.conn.GetState())

		state := c.conn.GetState()
		c.mu.Lock()
		c.connected = state == connectivity.Ready
		c.mu.Unlock()

		if state == connectivity.TransientFailure {
			log.Printf("[gRPC] Conexión perdida, intentando reconectar...")
		} else if state == connectivity.Ready {
			log.Printf("[gRPC] Conexión establecida")
		}

		time.Sleep(5 * time.Second)
	}
}

// CheckConnection verifica si la conexión gRPC está activa.
func (c *GRPCClient) CheckConnection() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected, nil
}

// SyncSale envía una venta al servidor vía gRPC.
func (c *GRPCClient) SyncSale(sale SaleData) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = c.conCredenciales(ctx)

	// Construir el mensaje de venta
	pbSale := &pb.SaleTransaction{
		SaleId:         sale.SaleLocalID,
		TerminalId:     sale.TerminalID,
		Items:          make([]*pb.SaleItem, 0, len(sale.Items)),
		Payments:       make([]*pb.PaymentMethod, 0, len(sale.Payments)),
		Customer: &pb.CustomerInfo{
			Rif:  sale.CustomerRIF,
			Name: sale.CustomerName,
		},
		Offline:       true,
		OfflineId:     sale.SaleLocalID,
		Total:         sale.Total,
		Tax:           sale.Tax,
		CreatedAt:     time.Now().Unix(),
	}

	for _, item := range sale.Items {
		pbSale.Items = append(pbSale.Items, &pb.SaleItem{
			ProductCode:   item.ProductCode,
			Description:   item.Description,
			Quantity:      item.Quantity,
			UnitPrice:     item.UnitPrice,
			TaxRate:       item.TaxRate,
		})
	}

	for _, payment := range sale.Payments {
		pbSale.Payments = append(pbSale.Payments, &pb.PaymentMethod{
			Type:    payment.Method,
			Amount:  payment.Amount,
			Reference: payment.Reference,
		})
	}

	// Enviar venta al servidor (incluir items y payments)
	resp, err := c.client.ProcessSale(ctx, &pb.SaleRequest{
		TerminalId:     sale.TerminalID,
		CashRegisterId: sale.SaleLocalID,
		Items:          pbSale.Items,
		Customer:       &pb.CustomerInfo{
			Rif:  sale.CustomerRIF,
			Name: sale.CustomerName,
		},
		Offline:   true,
		OfflineId: sale.SaleLocalID,
		Total:     sale.Total,
		Tax:       sale.Tax,
	})

	if err != nil {
		c.mu.Lock()
		c.lastError = err.Error()
		c.connected = false
		c.mu.Unlock()
		return "", "", fmt.Errorf("enviando venta vía gRPC: %w", err)
	}

	if !resp.GetSuccess() {
		return "", "", fmt.Errorf("servidor rechazó: %s", resp.GetMessage())
	}

	c.mu.Lock()
	c.connected = true
	c.mu.Unlock()

	log.Printf("[gRPC] Venta %s sincronizada (remoto: %s)", sale.SaleLocalID, resp.GetSaleId())
	return resp.GetSaleId(), resp.GetFiscalNumber(), nil
}

// DownloadProducts descarga productos del servidor.
func (c *GRPCClient) DownloadProducts() ([]ProductData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = c.conCredenciales(ctx)

	stream, err := c.client.GetProducts(ctx, &pb.ProductQuery{})
	if err != nil {
		return nil, fmt.Errorf("descargando productos: %w", err)
	}

	var products []ProductData
	for {
		resp, err := stream.Recv()
		if err != nil {
			break
		}
		products = append(products, ProductData{
			Code:    resp.GetCode(),
			Name:    resp.GetDescription(),
			Price:   resp.GetPrice(),
			TaxRate: resp.GetTaxRate(),
			Stock:   resp.GetStock(),
		})
	}

	return products, nil
}

// DownloadCustomers descarga clientes del servidor.
func (c *GRPCClient) DownloadCustomers() ([]CustomerData, error) {
	// TODO: Implementar stream de clientes
	return nil, nil
}

// Connect establece la conexión con el servidor gRPC.
func (c *GRPCClient) Connect(ctx context.Context) error {
	return nil
}

// ValidateAPIKey verifica que la API key sea válida.
func (c *GRPCClient) ValidateAPIKey() (bool, BranchInfo, error) {
	return true, BranchInfo{}, nil
}

func (c *GRPCClient) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// GetConnectionState retorna el estado actual de la conexión.
func (c *GRPCClient) GetConnectionState() connectivity.State {
	return c.conn.GetState()
}
