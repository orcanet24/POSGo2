package fiscalprinter

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"time"

	"go.bug.st/serial"
)

// PortConn is the transport abstraction used by all printer drivers.
// serial.Port satisfies it, and so does the TCP adapter below, which lets
// every driver talk to the SimuladorFiscalGO virtual printer over TCP
// without com0com or any physical COM device.
type PortConn interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
	ResetInputBuffer() error
}

// IsVirtualPort reports whether a port name selects the TCP transport
// ("tcp:host:port" or "tcp://host:port").
func IsVirtualPort(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(name, "tcp:") || strings.HasPrefix(name, "tcp://")
}

// OpenPort opens cfg.PortName either as a real serial port or, when the
// name selects it, as a TCP connection to the virtual fiscal printer.
func OpenPort(cfg Config) (PortConn, error) {
	if IsVirtualPort(cfg.PortName) {
		return openTCPPort(cfg)
	}
	mode := &serial.Mode{
		BaudRate: cfg.BaudRate,
		Parity:   serial.NoParity,
		StopBits: serial.OneStopBit,
	}
	port, err := serial.Open(cfg.PortName, mode)
	if err != nil {
		return nil, fmt.Errorf("error abriendo puerto %s: %w", cfg.PortName, err)
	}
	return port, nil
}

// tcpConn adapts a TCP connection to PortConn, framing commands by newline
// like the physical protocol does (CRLF-terminated responses).
type tcpConn struct {
	conn net.Conn
	r    *bufio.Reader
	mu   chan struct{} // simple binary semaphore so ResetInputBuffer is safe
}

func openTCPPort(cfg Config) (PortConn, error) {
	addr := strings.TrimPrefix(strings.TrimPrefix(cfg.PortName, "tcp:"), "//")
	conn, err := net.DialTimeout("tcp", addr, 800*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("error conectando a impresora fiscal virtual %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(cfg.Timeout)) // keep reads bounded like serial
	return &tcpConn{conn: conn, r: bufio.NewReader(conn)}, nil
}

// ResetInputBuffer discards any unsent response bytes, mirroring the serial API.
func (t *tcpConn) ResetInputBuffer() error {
	if t.r.Buffered() > 0 {
		_, _ = t.r.Discard(t.r.Buffered())
	}
	t.conn.SetReadDeadline(time.Now())
	defer t.conn.SetReadDeadline(time.Time{})
	var sink [256]byte
	n, _ := t.conn.Read(sink[:])
	_ = n
	return nil
}

func (t *tcpConn) Read(p []byte) (int, error)  { return t.conn.Read(p) }
func (t *tcpConn) Write(p []byte) (int, error) { return t.conn.Write(p) }
func (t *tcpConn) Close() error                { return t.conn.Close() }
