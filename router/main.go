package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ─── Config ───

type Config struct {
	MattermostURL     string
	RegistrationToken string
	MMAdminToken      string
	MMAdminEmail      string
	MMAdminPassword   string
	WorkerPoolSize    int
	MessageTimeout    time.Duration
	LogLevel          string
	ListenAddr        string
	MetricsAddr       string
	RegistrationAddr  string
	HostGateway       string
}

func LoadConfig() Config {
	return Config{
		MattermostURL:     env("MATTERMOST_URL", "http://mattermost:8065"),
		RegistrationToken: env("REGISTRATION_TOKEN", "REDACTED"),
		MMAdminToken:      env("MM_ADMIN_TOKEN", ""),
		MMAdminEmail:      env("MM_ADMIN_EMAIL", "redacted@example.com"),
		MMAdminPassword:   env("MM_ADMIN_PASSWORD", "REDACTED"),
		WorkerPoolSize:    envInt("WORKER_POOL_SIZE", 100),
		MessageTimeout:    time.Duration(envInt("MESSAGE_TIMEOUT_SECONDS", 1800)) * time.Second,
		LogLevel:          env("LOG_LEVEL", "info"),
		ListenAddr:        env("LISTEN_ADDR", ":8080"),
		MetricsAddr:       env("METRICS_ADDR", ":9090"),
		RegistrationAddr:  env("REGISTRATION_ADDR", ":8080"),
		HostGateway:       env("HOST_GATEWAY", "0.0.0.0"),
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		var i int
		fmt.Sscanf(v, "%d", &i)
		return i
	}
	return def
}

// ─── Models ───

type AgentRegistration struct {
	Name         string   `json:"name"`
	Role         string   `json:"role"`
	Avatar       string   `json:"avatar,omitempty"`
	Model        string   `json:"model,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Endpoint     string   `json:"endpoint"`
}

type RegisteredAgent struct {
	Name         string    `json:"name"`
	Role         string    `json:"role"`
	Avatar       string    `json:"avatar,omitempty"`
	Model        string    `json:"model,omitempty"`
	Capabilities []string  `json:"capabilities,omitempty"`
	Endpoint     string    `json:"endpoint"`
	MMUserID     string    `json:"mm_user_id"`
	MMToken      string    `json:"mm_token,omitempty"`
	Status       string    `json:"status"`
	LastSeen     time.Time `json:"last_seen"`
	RegisteredAt time.Time `json:"registered_at"`
}

// ─── Registry ───

type Registry struct {
	mu     sync.RWMutex
	agents map[string]*RegisteredAgent
	byID   map[string]*RegisteredAgent
}

func NewRegistry() *Registry {
	return &Registry{
		agents: make(map[string]*RegisteredAgent),
		byID:   make(map[string]*RegisteredAgent),
	}
}

func (r *Registry) Add(agent *RegisteredAgent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.agents[agent.Name]; exists {
		return fmt.Errorf("agent %q already registered", agent.Name)
	}
	r.agents[agent.Name] = agent
	if agent.MMUserID != "" {
		r.byID[agent.MMUserID] = agent
	}
	return nil
}

func (r *Registry) Update(agent *RegisteredAgent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents[agent.Name] = agent
	if agent.MMUserID != "" {
		r.byID[agent.MMUserID] = agent
	}
}

func (r *Registry) Get(name string) *RegisteredAgent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.agents[name]
}

func (r *Registry) GetByMMUserID(id string) *RegisteredAgent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byID[id]
}

func (r *Registry) Remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.agents[name]; ok {
		delete(r.byID, a.MMUserID)
	}
	delete(r.agents, name)
}

func (r *Registry) List() []*RegisteredAgent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	list := make([]*RegisteredAgent, 0, len(r.agents))
	for _, a := range r.agents {
		list = append(list, a)
	}
	return list
}

func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.agents)
}

// ─── Mattermost Client ───

type MMClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

func NewMMClient(baseURL, token string) *MMClient {
	return &MMClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		token:      token,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *MMClient) do(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.httpClient.Do(req)
}

func (c *MMClient) doJSON(method, path string, v interface{}) ([]byte, error) {
	var body io.Reader
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	resp, err := c.do(method, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("MM API %s %s: %d %s", method, path, resp.StatusCode, string(data))
	}
	return data, nil
}

func (c *MMClient) CreateUser(email, username, password, nickname string) (string, error) {
	data, err := c.doJSON("POST", "/api/v4/users", map[string]string{
		"email":    email,
		"username": username,
		"password": password,
		"nickname": nickname,
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *MMClient) PostMessage(channelID, message string) (string, error) {
	data, err := c.doJSON("POST", "/api/v4/posts", map[string]interface{}{
		"channel_id": channelID,
		"message":    message,
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *MMClient) GetUserByUsername(username string) (string, error) {
	data, err := c.doJSON("GET", "/api/v4/users/username/"+username, nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *MMClient) GetUserByEmail(email string) (string, error) {
	data, err := c.doJSON("POST", "/api/v4/users/email/"+email, nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (c *MMClient) CreateAdmin(email, username, password string) error {
	// Try to log in first
	req, _ := http.NewRequest("POST", c.baseURL+"/api/v4/users/login", bytes.NewReader([]byte(
		fmt.Sprintf(`{"login_id":"%s","password":"%s"}`, email, password),
	)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()

	if resp.StatusCode == 200 {
		log.Printf("[mm] admin user already exists: %s", email)
		return nil
	}

	// Admin doesn't exist yet, need to create via sysadmin API
	// Mattermost Team Edition has a setup wizard. For V1, we'll create
	// the admin user via the setup API endpoint.
	log.Printf("[mm] admin user %s not found, will need manual setup", email)
	return nil
}

// ─── Worker Pool ───

type WorkItem struct {
	AgentName string
	Message   string
	SenderID  string
	ChannelID string
	RespondTo string
}

type WorkerPool struct {
	maxWorkers int
	timeout    time.Duration
	queue      chan WorkItem
	registry   *Registry
	mm         *MMClient
	activeWork int64
}

func NewWorkerPool(maxWorkers int, timeout time.Duration, registry *Registry, mm *MMClient) *WorkerPool {
	return &WorkerPool{
		maxWorkers: maxWorkers,
		timeout:    timeout,
		queue:      make(chan WorkItem, 5000),
		registry:   registry,
		mm:         mm,
	}
}

func (wp *WorkerPool) Start(ctx context.Context) {
	for i := 0; i < wp.maxWorkers; i++ {
		go wp.worker(ctx, i)
	}
	log.Printf("[pool] started %d workers", wp.maxWorkers)
}

func (wp *WorkerPool) Dispatch(item WorkItem) error {
	select {
	case wp.queue <- item:
		atomic.AddInt64(&wp.activeWork, 1)
		messagesDispatched.Inc()
		return nil
	case <-time.After(100 * time.Millisecond):
		messagesFailed.Inc()
		return fmt.Errorf("queue full")
	}
}

func (wp *WorkerPool) worker(ctx context.Context, id int) {
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-wp.queue:
			wp.process(item, id)
		}
	}
}

func (wp *WorkerPool) process(item WorkItem, workerID int) {
	defer atomic.AddInt64(&wp.activeWork, -1)

	agent := wp.registry.Get(item.AgentName)
	if agent == nil {
		log.Printf("[worker-%d] agent %q not found", workerID, item.AgentName)
		messagesFailed.Inc()
		return
	}

	payload, _ := json.Marshal(map[string]interface{}{
		"message":    item.Message,
		"sender_id":  item.SenderID,
		"channel_id": item.ChannelID,
		"timestamp":  time.Now().UTC().Format(time.RFC3339),
	})

	client := &http.Client{Timeout: wp.timeout}
	start := time.Now()

	resp, err := client.Post(agent.Endpoint+"/message", "application/json", bytes.NewReader(payload))
	latency := time.Since(start).Seconds()

	if err != nil {
		log.Printf("[worker-%d] agent %q error: %v", workerID, item.AgentName, err)
		messagesTimeout.Inc()
		if item.RespondTo != "" {
			wp.mm.PostMessage(item.RespondTo,
				fmt.Sprintf(":warning: **%s** did not respond (error: %v)", agent.Name, err))
		}
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("[worker-%d] agent %q response read error: %v", workerID, item.AgentName, err)
		return
	}

	responseText := string(body)
	if responseText != "" && item.RespondTo != "" {
		log.Printf("[worker-%d] agent %q response: posting to channel %s (len=%d)", workerID, agent.Name, item.RespondTo[:12], len(responseText))
		_, err := wp.mm.PostMessage(item.RespondTo,
			fmt.Sprintf("**%s:** %s", agent.Name, responseText))
		if err != nil {
			log.Printf("[worker-%d] failed to post response for %q: %v", workerID, agent.Name, err)
		} else {
			log.Printf("[worker-%d] response posted for %q", workerID, agent.Name)
		}
	}

	messagesRouted.Inc()
	messageLatency.Observe(latency)

	agent.LastSeen = time.Now()
}

func (wp *WorkerPool) Stats() (int, int) {
	return int(atomic.LoadInt64(&wp.activeWork)), len(wp.queue)
}

// ─── Registration API ───

type RegistrationAPI struct {
	registry *Registry
	mm       *MMClient
	config   Config
}

func NewRegistrationAPI(registry *Registry, mm *MMClient, config Config) *RegistrationAPI {
	return &RegistrationAPI{
		registry: registry,
		mm:       mm,
		config:   config,
	}
}

func (api *RegistrationAPI) HandleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}

	token := r.Header.Get("Authorization")
	if token != "Bearer "+api.config.RegistrationToken {
		http.Error(w, "unauthorized", 401)
		return
	}

	var reg AgentRegistration
	if err := json.NewDecoder(r.Body).Decode(&reg); err != nil {
		http.Error(w, "invalid json", 400)
		return
	}

	if reg.Name == "" || reg.Endpoint == "" {
		http.Error(w, "name and endpoint required", 400)
		return
	}

	existing := api.registry.Get(reg.Name)
	if existing != nil {
		// Rewrite loopback endpoints for Docker bridge (same as new registration)
		if api.config.HostGateway != "" {
			orig := reg.Endpoint
			if strings.Contains(reg.Endpoint, "127.0.0.1") {
				reg.Endpoint = strings.Replace(reg.Endpoint, "127.0.0.1", api.config.HostGateway, 1)
			}
			if strings.Contains(reg.Endpoint, "0.0.0.0") {
				reg.Endpoint = strings.Replace(reg.Endpoint, "0.0.0.0", api.config.HostGateway, 1)
			}
			if orig != reg.Endpoint {
				log.Printf("[reg] rewritten endpoint %s -> %s", orig, reg.Endpoint)
			}
		}
		existing.Role = reg.Role
		existing.Endpoint = reg.Endpoint
		existing.LastSeen = time.Now()
		existing.Status = "online"
		api.registry.Update(existing)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(existing)
		agentRegistrations.WithLabelValues(reg.Name, "update").Inc()
		log.Printf("[reg] agent %s re-registered (endpoint: %s)", reg.Name, reg.Endpoint)
		return
	}

	// Try to look up existing Mattermost user first
	mmUserID := ""
	existingID, lookupErr := api.mm.GetUserByUsername(reg.Name)
	if lookupErr != nil {
		// User doesn't exist, create one
		email := fmt.Sprintf("%s@example.com", reg.Name)
		password := uuid.New().String()[:12]
		mmUserID, lookupErr = api.mm.CreateUser(email, reg.Name, password, reg.Name)
		if lookupErr != nil {
			log.Printf("[reg] failed to create MM user for %s: %v", reg.Name, lookupErr)
			// Still register the agent without a MM user - it can work via DM mentions
			mmUserID = ""
		} else {
			log.Printf("[reg] created MM user for %s: id=%s", reg.Name, mmUserID)
		}
	} else {
		mmUserID = existingID
		log.Printf("[reg] found existing MM user for %s: id=%s", reg.Name, mmUserID)
	}

	// Rewrite loopback endpoints for Docker bridge accessibility
	// Agents often register with 127.0.0.1 or 0.0.0.0 which are
	// unreachable from inside Docker containers.
	if api.config.HostGateway != "" {
		orig := reg.Endpoint
		if strings.Contains(reg.Endpoint, "127.0.0.1") {
			reg.Endpoint = strings.Replace(reg.Endpoint, "127.0.0.1", api.config.HostGateway, 1)
		}
		if strings.Contains(reg.Endpoint, "0.0.0.0") {
			reg.Endpoint = strings.Replace(reg.Endpoint, "0.0.0.0", api.config.HostGateway, 1)
		}
		if orig != reg.Endpoint {
			log.Printf("[reg] rewritten endpoint %s -> %s", orig, reg.Endpoint)
		}
	}

	agent := &RegisteredAgent{
		Name:         reg.Name,
		Role:         reg.Role,
		Avatar:       reg.Avatar,
		Model:        reg.Model,
		Capabilities: reg.Capabilities,
		Endpoint:     reg.Endpoint,
		MMUserID:     mmUserID,
		MMToken:      "",
		Status:       "online",
		LastSeen:     time.Now(),
		RegisteredAt: time.Now(),
	}

	if err := api.registry.Add(agent); err != nil {
		http.Error(w, err.Error(), 409)
		return
	}

	log.Printf("[reg] agent registered: %s mm_user=%s endpoint=%s role=%s",
		reg.Name, mmUserID, reg.Endpoint, reg.Role)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	json.NewEncoder(w).Encode(agent)
	agentRegistrations.WithLabelValues(reg.Name, "register").Inc()
}

func (api *RegistrationAPI) HandleDeregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	token := r.Header.Get("Authorization")
	if token != "Bearer "+api.config.RegistrationToken {
		http.Error(w, "unauthorized", 401)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "name required", 400)
		return
	}
	api.registry.Remove(name)
	log.Printf("[reg] agent deregistered: %s", name)
	w.WriteHeader(204)
	agentRegistrations.WithLabelValues(name, "deregister").Inc()
}

func (api *RegistrationAPI) HandleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	token := r.Header.Get("Authorization")
	if token != "Bearer "+api.config.RegistrationToken {
		http.Error(w, "unauthorized", 401)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "name required", 400)
		return
	}
	agent := api.registry.Get(name)
	if agent == nil {
		http.Error(w, "agent not found", 404)
		return
	}
	agent.LastSeen = time.Now()
	agent.Status = "online"
	w.WriteHeader(204)
	heartbeatsTotal.Inc()
}

func (api *RegistrationAPI) HandleHealth(w http.ResponseWriter, r *http.Request) {
	active, queued := api.registry.Count(), 0
	if wp, ok := r.Context().Value("wp").(*WorkerPool); ok {
		active, queued = wp.Stats()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":            "healthy",
		"agents_registered": api.registry.Count(),
		"agents_online":     api.registry.Count(),
		"queue_depth":       queued,
		"worker_pool_active": active,
	})
}

// ─── Metrics ───

var (
	agentRegistrations = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_registrations_total",
		Help: "Total agent registrations",
	}, []string{"agent", "type"})

	messagesDispatched = promauto.NewCounter(prometheus.CounterOpts{
		Name: "messages_dispatched_total",
		Help: "Total messages dispatched to agents",
	})

	messagesRouted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "messages_routed_total",
		Help: "Total messages successfully routed",
	})

	messagesFailed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "messages_failed_total",
		Help: "Total messages that failed",
	})

	messagesTimeout = promauto.NewCounter(prometheus.CounterOpts{
		Name: "messages_timeout_total",
		Help: "Total messages that timed out",
	})

	messageLatency = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "message_routing_duration_seconds",
		Help:    "Message routing latency in seconds",
		Buckets: prometheus.DefBuckets,
	})

	agentsOnline = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "agents_online",
		Help: "Number of online agents",
	})

	heartbeatsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "agent_heartbeats_total",
		Help: "Total agent heartbeats received",
	})
)

// ─── Heartbeat Monitor ───

func StartHeartbeatMonitor(ctx context.Context, registry *Registry, interval time.Duration, maxMisses int) {
	ticker := time.NewTicker(interval)
	go func() {
		for {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case <-ticker.C:
				now := time.Now()
				threshold := now.Add(-interval * time.Duration(maxMisses))
				online := 0
				for _, agent := range registry.List() {
					if agent.LastSeen.Before(threshold) {
						agent.Status = "offline"
					} else {
						online++
					}
				}
				agentsOnline.Set(float64(online))
			}
		}
	}()
}

// ─── Agent List Handler ───

func agentsListHandler(registry *Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(registry.List())
	}
}

// ─── Dispatch Handler ───

type dispatchHandler struct {
	registry   *Registry
	workerPool *WorkerPool
}

func (h *dispatchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}

	var req struct {
		AgentName string `json:"agent_name"`
		Message   string `json:"message"`
		ChannelID string `json:"channel_id"`
		RespondTo string `json:"respond_to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", 400)
		return
	}
	if req.AgentName == "" || req.Message == "" {
		http.Error(w, "agent_name and message required", 400)
		return
	}

	agent := h.registry.Get(req.AgentName)
	if agent == nil {
		http.Error(w, "agent not found", 404)
		return
	}

	item := WorkItem{
		AgentName: req.AgentName,
		Message:   req.Message,
		ChannelID: req.ChannelID,
		RespondTo: req.RespondTo,
	}

	if err := h.workerPool.Dispatch(item); err != nil {
		http.Error(w, err.Error(), 503)
		return
	}

	w.WriteHeader(202)
	json.NewEncoder(w).Encode(map[string]string{
		"status": "dispatched",
		"agent":  req.AgentName,
	})
}

// ─── Main ───

func loginAndGetToken(config Config) (string, error) {
	loginURL := fmt.Sprintf("%s/api/v4/users/login", config.MattermostURL)
	payload := map[string]string{
		"login_id": config.MMAdminEmail,
		"password": config.MMAdminPassword,
	}
	body, _ := json.Marshal(payload)
	resp, err := http.Post(loginURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("login request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("login failed: HTTP %d", resp.StatusCode)
	}
	token := resp.Header.Get("Token")
	if token == "" {
		return "", fmt.Errorf("no token in login response")
	}
	return token, nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	config := LoadConfig()

	log.Printf("=== AgentFleet Router ===")
	log.Printf("MM URL:     %s", config.MattermostURL)
	log.Printf("Workers:    %d", config.WorkerPoolSize)
	log.Printf("Timeout:    %v", config.MessageTimeout)
	log.Printf("Metrics:    %s/metrics", config.MetricsAddr)
	log.Printf("Reg API:    %s/register", config.RegistrationAddr)

	// Log in to Mattermost to get a session token for API calls
	mmToken := config.MMAdminToken
	if mmToken == "" {
		var err error
		mmToken, err = loginAndGetToken(config)
		if err != nil {
			log.Printf("[mm] login for API token failed: %v (will retry per-request)", err)
		} else {
			log.Printf("[mm] logged in, got API session token")
		}
	}

	mmClient := NewMMClient(config.MattermostURL, mmToken)
	registry := NewRegistry()
	workerPool := NewWorkerPool(config.WorkerPoolSize, config.MessageTimeout, registry, mmClient)
	regAPI := NewRegistrationAPI(registry, mmClient, config)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	workerPool.Start(ctx)
	StartHeartbeatMonitor(ctx, registry, 10*time.Second, 3)

	// Start the Mattermost WebSocket Gateway — listens for @mentions in real-time
	gateway := NewMMGateway(GatewayConfig{
		MattermostURL: config.MattermostURL,
		AdminEmail:    config.MMAdminEmail,
		AdminPassword: config.MMAdminPassword,
		AdminToken:    mmToken,
	}, registry, mmClient, workerPool)
	gateway.Start(ctx)
	log.Println("[gateway] started Mattermost WebSocket listener")

	mux := http.NewServeMux()
	mux.HandleFunc("/register", regAPI.HandleRegister)
	mux.HandleFunc("/deregister", regAPI.HandleDeregister)
	mux.HandleFunc("/heartbeat", regAPI.HandleHeartbeat)
	mux.HandleFunc("/health", regAPI.HandleHealth)
	mux.HandleFunc("/agents", agentsListHandler(registry))
	mux.Handle("/dispatch", &dispatchHandler{registry: registry, workerPool: workerPool})
	mux.Handle("/metrics", promhttp.Handler())

	server := &http.Server{Addr: config.ListenAddr, Handler: mux}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		<-sigCh
		log.Println("shutting down...")
		cancel()
		server.Shutdown(context.Background())
	}()

	log.Printf("Router listening on %s", config.ListenAddr)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}
