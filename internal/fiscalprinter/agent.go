package fiscalprinter

import (
	"sync"
	"time"
)

const (
	JobPending   = "pending"
	JobPrinting  = "printing"
	JobDone      = "done"
	JobFailed    = "failed"
	JobQueued    = "queued"
	JobRejected  = "rejected"
	AgentOnline  = "online"
	AgentOffline = "offline"
)

// FiscalJob represents a print job to be sent to a fiscal printer
type FiscalJob struct {
	ID          string       `json:"id"`
	TerminalID  string       `json:"terminal_id"`
	Status      string       `json:"status"`
	CreatedAt   time.Time    `json:"created_at"`
	ProcessedAt time.Time    `json:"processed_at,omitempty"`
	Error       string       `json:"error,omitempty"`
	DocType     string       `json:"doc_type"`
	Invoice     *InvoiceData `json:"invoice,omitempty"`
	RawCommands []string     `json:"raw_commands,omitempty"`
}

// InvoiceData contains the data for a fiscal invoice
type InvoiceData struct {
	RIF      string   `json:"rif"`
	Name     string   `json:"name"`
	Address  string   `json:"address"`
	Phone    string   `json:"phone"`
	Items    []Item   `json:"items"`
	Payments []Payment `json:"payments"`
	Comments []string `json:"comments"`
}

type Item struct {
	Description string  `json:"description"`
	Quantity    float64 `json:"quantity"`
	Price       float64 `json:"price"`
	TaxRate     float64 `json:"tax_rate"`
}

type Payment struct {
	Description string  `json:"description"`
	Amount      float64 `json:"amount"`
	Method      string  `json:"method"`
}

// FiscalAgent represents a connected terminal
type FiscalAgent struct {
	ID         string
	TerminalID string
	Name       string
	Token      string
	Connected  bool
	LastSeen   time.Time
	Send       chan *FiscalJob
	mu         sync.Mutex
}

// NewFiscalAgent creates a new agent
func NewFiscalAgent(terminalID, name, token string) *FiscalAgent {
	return &FiscalAgent{
		ID:         "agent_" + time.Now().Format("20060102150405"),
		TerminalID: terminalID,
		Name:       name,
		Token:      token,
		Connected:  true,
		LastSeen:   time.Now(),
		Send:       make(chan *FiscalJob, 100),
	}
}

// GetTerminalID returns the terminal ID
func (a *FiscalAgent) GetTerminalID() string {
	return a.TerminalID
}

// GetName returns the agent name
func (a *FiscalAgent) GetName() string {
	return a.Name
}

// IsConnected returns connection status
func (a *FiscalAgent) IsConnected() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Connected
}

// SetConnected sets connection status
func (a *FiscalAgent) SetConnected(connected bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Connected = connected
}

// SetLastSeen sets last seen timestamp
func (a *FiscalAgent) SetLastSeen(t time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.LastSeen = t
}

// AgentHub manages connected fiscal agents
type AgentHub struct {
	agents map[string]*FiscalAgent
	mu     sync.RWMutex
}

func NewAgentHub() *AgentHub {
	return &AgentHub{
		agents: make(map[string]*FiscalAgent),
	}
}

func (h *AgentHub) Register(agent *FiscalAgent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agents[agent.TerminalID] = agent
}

func (h *AgentHub) Unregister(terminalID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if agent, ok := h.agents[terminalID]; ok {
		agent.mu.Lock()
		agent.Connected = false
		agent.mu.Unlock()
		select {
		case <-agent.Send:
		default:
		}
		delete(h.agents, terminalID)
	}
}

func (h *AgentHub) GetAgent(terminalID string) *FiscalAgent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.agents[terminalID]
}

func (h *AgentHub) SendJob(job *FiscalJob) bool {
	h.mu.RLock()
	agent, ok := h.agents[job.TerminalID]
	h.mu.RUnlock()

	if !ok || !agent.IsConnected() {
		return false
	}

	select {
	case agent.Send <- job:
		return true
	default:
		return false
	}
}

func (h *AgentHub) GetConnectedAgents() []*FiscalAgent {
	h.mu.RLock()
	defer h.mu.RUnlock()

	var result []*FiscalAgent
	for _, agent := range h.agents {
		if agent.IsConnected() {
			result = append(result, agent)
		}
	}
	return result
}

// Global hub instance
var Hub = NewAgentHub()
