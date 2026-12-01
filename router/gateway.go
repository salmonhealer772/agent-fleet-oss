package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ─── Mattermost WebSocket Messages ───

// MMWebSocketEvent is a parsed Mattermost WebSocket event.
type MMWebSocketEvent struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data"`
	Seq   int64           `json:"seq"`
}

// MMWebSocketResponse wraps server responses (including replies).
type MMWebSocketResponse struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
	Seq    int64           `json:"seq"`
}

// MMPostedData is the data field of a "posted" event.
type MMPostedData struct {
	ChannelID string `json:"channel_id"`
	Post      string `json:"post"` // nested JSON string of the post
}

// MMPost is the actual post object, nested inside the "post" string.
type MMPost struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	ChannelID string `json:"channel_id"`
	Message   string `json:"message"`
	RootID    string `json:"root_id"`
	CreateAt  int64  `json:"create_at"`
	Type      string `json:"type,omitempty"`
}

// ─── Gateway Configuration ───

type GatewayConfig struct {
	MattermostURL string
	AdminEmail    string
	AdminPassword string
	AdminToken    string // optional, if already have a session token
	BotTeamName   string // the team where the bot listens (default: "advisory")
}

// ─── WebSocket Gateway ───

// MMGateway connects to Mattermost's WebSocket API and listens for posted events.
// When a message mentions a registered agent's username, it dispatches the message
// to that agent via the worker pool and posts the response back to the channel.
type MMGateway struct {
	config       GatewayConfig
	registry     *Registry
	mm           *MMClient
	workerPool   *WorkerPool

	mu           sync.Mutex
	conn         *websocket.Conn
	seq          int64
	sessionToken string
	userID       string

	// Maps Mattermost @username → agent name (e.g. "@REDACTED" → "REDACTED")
	// Built from the registry so we only need to parse for known agent usernames.
	agentMentions map[string]*RegisteredAgent
	mentionMu     sync.RWMutex

	reconnectCh chan struct{}
	done        chan struct{}
}

func NewMMGateway(config GatewayConfig, registry *Registry, mm *MMClient, wp *WorkerPool) *MMGateway {
	return &MMGateway{
		config:        config,
		registry:      registry,
		mm:            mm,
		workerPool:    wp,
		agentMentions: make(map[string]*RegisteredAgent),
		reconnectCh:   make(chan struct{}, 1),
		done:          make(chan struct{}),
	}
}

// refreshAgentMentions rebuilds the @mention lookup table from the registry.
func (g *MMGateway) refreshAgentMentions() {
	g.mentionMu.Lock()
	defer g.mentionMu.Unlock()

	g.agentMentions = make(map[string]*RegisteredAgent)
	for _, agent := range g.registry.List() {
		g.agentMentions["@"+agent.Name] = agent
	}
}

// GetMentionedAgent checks if the message contains an @mention of a registered agent.
// Returns the agent and the cleaned message (without the @mention prefix if it's at the start).
func (g *MMGateway) GetMentionedAgent(message string) (*RegisteredAgent, string) {
	g.mentionMu.RLock()
	defer g.mentionMu.RUnlock()

	for mention, agent := range g.agentMentions {
		if strings.Contains(strings.ToLower(message), strings.ToLower(mention)) {
			// Strip the @mention from the message for cleaner agent input
			cleaned := strings.Replace(message, mention, "", 1)
			cleaned = strings.Replace(cleaned, mention, "", 1) // case-insensitive variant
			cleaned = strings.TrimSpace(cleaned)
			// Also strip any other @mentions that aren't for us (just for cleanliness)
			return agent, cleaned
		}
	}

	return nil, message
}

// IsAgentUser checks if the given user ID belongs to a registered agent.
func (g *MMGateway) IsAgentUser(userID string) bool {
	for _, agent := range g.registry.List() {
		if agent.MMUserID == userID {
			return true
		}
	}
	return false
}

// Start begins the WebSocket connection loop with reconnection.
func (g *MMGateway) Start(ctx context.Context) {
	// Initial refresh of mentions
	g.refreshAgentMentions()

	// Listen for registry changes (periodically refresh mentions)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				g.refreshAgentMentions()
			}
		}
	}()

	// Run the connection loop with reconnection
	go func() {
		for {
			select {
			case <-ctx.Done():
				g.disconnect()
				close(g.done)
				return
			default:
				g.run(ctx)
				log.Println("[gateway] disconnected. reconnecting in 5s...")
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		}
	}()
}

// run establishes a WebSocket connection and processes events until disconnection.
func (g *MMGateway) run(ctx context.Context) {
	// Step 1: Log in to get a session token (if admin token not already provided)
	if g.sessionToken == "" {
		token, err := g.login()
		if err != nil {
			log.Printf("[gateway] login failed: %v", err)
			return
		}
		g.sessionToken = token
		log.Println("[gateway] logged in, got session token")
	}

	// Step 2: Connect WebSocket
	wsURL := g.buildWSURL()
	log.Printf("[gateway] connecting to %s", wsURL)

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+g.sessionToken)

	conn, _, err := dialer.Dial(wsURL, headers)
	if err != nil {
		log.Printf("[gateway] websocket dial error: %v", err)
		return
	}

	g.mu.Lock()
	g.conn = conn
	g.mu.Unlock()

	log.Println("[gateway] websocket connected")

	// Step 3: Send authentication challenge
	g.sendAuthChallenge()

	// Step 4: Read events
	defer func() {
		g.mu.Lock()
		g.conn = nil
		g.mu.Unlock()
		conn.Close()
	}()

	// Use a ping ticker to keep alive
	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	readCh := make(chan []byte, 64)
	errCh := make(chan error, 1)

	// Read goroutine
	go func() {
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				errCh <- err
				return
			}
			select {
			case readCh <- msg:
			default:
				log.Println("[gateway] read buffer full, dropping message")
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pingTicker.C:
			g.mu.Lock()
			if g.conn != nil {
				g.conn.WriteMessage(websocket.PingMessage, nil)
			}
			g.mu.Unlock()
		case msg := <-readCh:
			g.handleMessage(msg)
		case err := <-errCh:
			log.Printf("[gateway] read error: %v", err)
			return
		}
	}
}

// login authenticates with Mattermost and gets a session token AND the bot's user ID.
// The user ID is critical for the self-message filter (post.UserID == g.userID).
func (g *MMGateway) login() (string, error) {
	if g.config.AdminToken != "" {
		// Token provided — fetch user ID via /users/me so self-filter works
		type MMUser struct {
			ID string `json:"id"`
		}
		data, err := g.mm.doJSON("GET", "/api/v4/users/me", nil)
		if err == nil {
			var user MMUser
			if json.Unmarshal(data, &user) == nil && user.ID != "" {
				g.userID = user.ID
				log.Printf("[gateway] got bot user ID via /users/me: %s", g.userID[:12])
			}
		} else {
			log.Printf("[gateway] could not fetch /users/me with admin token: %v", err)
		}
		return g.config.AdminToken, nil
	}

	loginURL := fmt.Sprintf("%s/api/v4/users/login", g.config.MattermostURL)
	payload := map[string]string{
		"login_id": g.config.AdminEmail,
		"password": g.config.AdminPassword,
	}
	body, _ := json.Marshal(payload)

	req, err := http.NewRequest("POST", loginURL, strings.NewReader(string(body)))
	if err != nil {
		return "", fmt.Errorf("login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("login failed: HTTP %d", resp.StatusCode)
	}

	// The token is in the response header
	token := resp.Header.Get("Token")
	if token == "" {
		return "", fmt.Errorf("no token in login response")
	}

	// Also save the user ID from the response body
	var userResp struct {
		ID string `json:"id"`
	}
	json.NewDecoder(resp.Body).Decode(&userResp)
	g.userID = userResp.ID

	return token, nil
}

// buildWSURL creates the WebSocket URL from the Mattermost HTTP URL.
func (g *MMGateway) buildWSURL() string {
	wsURL := g.config.MattermostURL
	wsURL = strings.Replace(wsURL, "http://", "ws://", 1)
	wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
	return fmt.Sprintf("%s/api/v4/websocket", strings.TrimRight(wsURL, "/"))
}

// sendAuthChallenge sends the authentication challenge over the WebSocket.
func (g *MMGateway) sendAuthChallenge() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == nil {
		return
	}

	g.seq++
	msg := map[string]interface{}{
		"seq":    g.seq,
		"action": "authentication_challenge",
		"data": map[string]string{
			"token": g.sessionToken,
		},
	}

	data, _ := json.Marshal(msg)
	if err := g.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		log.Printf("[gateway] auth challenge send error: %v", err)
	}
}

// handleMessage processes an incoming WebSocket message.
func (g *MMGateway) handleMessage(raw []byte) {
	// Try to parse as a WebSocket event
	var event MMWebSocketEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		// Might be a server response (not an event)
		var resp MMWebSocketResponse
		if err := json.Unmarshal(raw, &resp); err == nil {
			if resp.Status == "OK" {
				log.Printf("[gateway] auth response: OK")
			}
		}
		return
	}

	log.Printf("[gateway] event: %s", event.Event)

	switch event.Event {
	case "posted":
		g.handlePosted(event)
	default:
		log.Printf("[gateway] unhandled event: %s", event.Event)
	}
}

// handlePosted processes a "posted" event from Mattermost.
func (g *MMGateway) handlePosted(event MMWebSocketEvent) {
	var data MMPostedData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		log.Printf("[gateway] failed to parse posted data: %v", err)
		return
	}

	// The post field is a JSON string within the JSON
	var post MMPost
	if err := json.Unmarshal([]byte(data.Post), &post); err != nil {
		log.Printf("[gateway] failed to parse post body (raw=%q): %v", data.Post, err)
		return
	}

	log.Printf("[gateway] INCOMING: user=%s channel=%s msg=%q type=%s root=%s",
		post.UserID, post.ChannelID, post.Message, post.Type, post.RootID)

	// Ignore bot-generated messages by content pattern (the router posts these)
	// The router and the human use the same MM account, so we can't filter by user_id
	isBot := strings.HasPrefix(post.Message, ":robot_face:") ||
		strings.HasPrefix(post.Message, ":warning:") ||
		strings.HasPrefix(post.Message, "**")
	if isBot {
		log.Printf("[gateway] SKIP: bot-generated message pattern")
		return
	}

	// Ignore messages from agent users (to prevent agent-to-agent loops)
	if g.IsAgentUser(post.UserID) {
		log.Printf("[gateway] SKIP: agent message (user=%s)", post.UserID[:12])
		return
	}

	// Check if message mentions a registered agent explicitly via @mention
	agent, cleanedMsg := g.GetMentionedAgent(post.Message)

	// If no @mention found, check if this is a DM channel with an agent
	if agent == nil {
		// Look up the channel name from Mattermost API to detect DMs
		// DM channel names look like: user1id__user2id
		channelName := g.getChannelName(post.ChannelID)
		if strings.Contains(channelName, "__") {
			parts := strings.Split(channelName, "__")
			if len(parts) == 2 {
				otherUser := parts[0]
				if otherUser == post.UserID {
					otherUser = parts[1]
				}
				for _, a := range g.registry.List() {
					if a.MMUserID == otherUser {
						agent = a
						cleanedMsg = post.Message
						log.Printf("[gateway] DM detected: routing %s -> %s (msg=%q)", post.UserID[:12], agent.Name, cleanedMsg)
						break
					}
				}
			}
		}
	}

	if agent == nil {
		log.Printf("[gateway] SKIP: no @mention or DM match in %q", post.Message)
		log.Printf("[gateway]   registered agents: %v", func() []string {
			g.mentionMu.RLock()
			defer g.mentionMu.RUnlock()
			names := make([]string, 0, len(g.agentMentions))
			for k := range g.agentMentions {
				names = append(names, k)
			}
			return names
		}())
		return
	}

	log.Printf("[gateway] @mention detected: user=%s channel=%s agent=%s msg=%q",
		post.UserID, post.ChannelID, agent.Name, cleanedMsg)

	// If the cleaned message is empty, set a default
	if cleanedMsg == "" {
		cleanedMsg = "(no message)"
	}

	// Get the user who sent it (for context)
	senderName := g.getUserDisplayName(post.UserID)

	// Dispatch to the agent via worker pool
	// The respond_to is the channel_id - agent response will be posted there
	item := WorkItem{
		AgentName: agent.Name,
		Message:   cleanedMsg,
		SenderID:  post.UserID,
		ChannelID: post.ChannelID,
		RespondTo: post.ChannelID,
	}

	// Post an "agent is thinking" indicator
	g.mm.PostMessage(post.ChannelID,
		fmt.Sprintf(":robot_face: **%s** is thinking... (asked by %s)", agent.Name, senderName))

	if err := g.workerPool.Dispatch(item); err != nil {
		log.Printf("[gateway] dispatch to %s failed: %v", agent.Name, err)
		g.mm.PostMessage(post.ChannelID,
			fmt.Sprintf(":warning: **%s** is busy right now", agent.Name))
	}
}

// getUserDisplayName gets a human-readable display name for a Mattermost user ID.
func (g *MMGateway) getUserDisplayName(userID string) string {
	if userID == "" {
		return "someone"
	}

	// Check if it's a registered agent
	for _, agent := range g.registry.List() {
		if agent.MMUserID == userID {
			return agent.Name
		}
	}

	// Try to look up via the MM API
	type MMUser struct {
		Username string `json:"username"`
		Nickname string `json:"nickname"`
	}

	data, err := g.mm.doJSON("GET", fmt.Sprintf("/api/v4/users/%s", userID), nil)
	if err != nil {
		log.Printf("[gateway] failed to get user %s: %v", userID, err)
		return userID[:8]
	}

	var user MMUser
	if err := json.Unmarshal(data, &user); err != nil {
		return userID[:8]
	}

	if user.Nickname != "" {
		return user.Nickname
	}
	return user.Username
}


// getChannelName looks up a channel's name from its ID via the Mattermost API.
func (g *MMGateway) getChannelName(channelID string) string {
	type MMChannel struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	data, err := g.mm.doJSON("GET", fmt.Sprintf("/api/v4/channels/%s", channelID), nil)
	if err != nil {
		log.Printf("[gateway] failed to get channel %s: %v", channelID[:12], err)
		return ""
	}
	var channel MMChannel
	if err := json.Unmarshal(data, &channel); err != nil {
		return ""
	}
	return channel.Name
}

func (g *MMGateway) disconnect() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn != nil {
		g.conn.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "shutting down"))
		g.conn.Close()
		g.conn = nil
	}
}

