// Package playerws provides a WebSocket hub for multi-device playback control.
// Devices connect as either "player" (the host that outputs audio) or
// "controller" (remote devices that send play/pause/seek commands).
package playerws

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true // non-browser clients (curl, etc.)
		}
		// Allow the public domain
		if strings.HasPrefix(origin, "https://lexicon.kevlarscreations.com") || strings.HasPrefix(origin, "http://lexicon.kevlarscreations.com") {
			return true
		}
		// Strip scheme for parsing
		host := origin
		if i := strings.Index(host, "://"); i >= 0 {
			host = host[i+3:]
		}
		// Strip port
		if i := strings.LastIndex(host, ":"); i >= 0 {
			host = host[:i]
		}
		// Allow ngrok and other tunnel origins
		if strings.Contains(host, ".ngrok-free.app") || strings.Contains(host, ".ngrok.io") ||
			strings.Contains(host, ".tailscale.net") || strings.Contains(host, ".ts.net") ||
			strings.Contains(host, ".serveo.net") || strings.Contains(host, ".localhost.run") {
			return true
		}
		// Always allow localhost/loopback
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return true
		}
		// Check private IP ranges
		ip := net.ParseIP(host)
		if ip == nil {
			return false
		}
		return ip.IsLoopback() || ip.IsPrivate()
	},
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
}

// Message types
const (
	MsgPlay      = "play"
	MsgPause     = "pause"
	MsgResume    = "resume"
	MsgNext      = "next"
	MsgPrev      = "prev"
	MsgSeek      = "seek"
	MsgSetQueue  = "set_queue"
	MsgTransfer  = "transfer"
	MsgState     = "state"
	MsgDevices   = "devices"
	MsgRegister  = "register"
	MsgPromoted  = "promoted"
	MsgDemoted   = "demoted"
	MsgError     = "error"
	MsgGetDevices = "get_devices"
)

type Message struct {
	Type      string          `json:"type"`
	TrackID   int64           `json:"track_id,omitempty"`
	Position  float64         `json:"position,omitempty"`
	Duration  float64         `json:"duration,omitempty"`
	Playing   bool            `json:"playing,omitempty"`
	Device    string          `json:"device,omitempty"`
	Target    string          `json:"target,omitempty"`
	Tracks    json.RawMessage `json:"tracks,omitempty"`
	StartIdx  int             `json:"start_index,omitempty"`
	Track     json.RawMessage `json:"track,omitempty"`
	// Queue and CurrentTrack match the frontend's transfer message fields
	// (DevicePicker sends {queue, currentTrack, position} on transfer).
	Queue        json.RawMessage `json:"queue,omitempty"`
	CurrentTrack json.RawMessage `json:"currentTrack,omitempty"`
	Devices      json.RawMessage `json:"list,omitempty"`
}

type Client struct {
	hub      *Hub
	conn     *websocket.Conn
	send     chan []byte
	deviceID string
	role     string // "player" or "controller"
	name     string
	dropped  int64 // count of messages dropped due to full send buffer
}

// noteDropped increments the dropped-message counter and logs a warning
// at thresholds: every 64 drops (power-of-2) to avoid log spam.
func (c *Client) noteDropped(reason string) {
	c.dropped++
	if c.dropped&(c.dropped-1) == 0 {
		log.Printf("[playerws] WARN: %s — %d messages dropped for %s (%s, %s)", reason, c.dropped, c.deviceID, c.role, c.name)
	}
}

type Hub struct {
	clients    map[string]*Client
	register   chan *Client
	unregister chan *clientMsg
	broadcast  chan []byte
	done       chan struct{}
	mu         sync.RWMutex
	lastState  []byte
}

type clientMsg struct {
	client *Client
}

func New() *Hub {
	return &Hub{
		clients:    make(map[string]*Client),
		register:   make(chan *Client),
		unregister: make(chan *clientMsg),
		broadcast:  make(chan []byte, 256),
		done:       make(chan struct{}),
	}
}

// Shutdown signals the hub's Run loop to exit.
func (h *Hub) Shutdown() {
	close(h.done)
}

func (h *Hub) Run() {
	for {
		select {
		case <-h.done:
			log.Printf("[playerws] hub shutdown")
			return

		case client := <-h.register:
			h.mu.Lock()
			// If a new player registers and there's already a player,
			// demote the NEW client (not the existing one) and notify both.
			// The first player to connect keeps its role.
			if client.role == "player" {
				for _, c := range h.clients {
					if c.role == "player" {
						client.role = "controller"
						demotedMsg, _ := json.Marshal(Message{Type: MsgDemoted})
						select {
						case client.send <- demotedMsg:
						default:
						}
						// WS-002: Notify existing player that a claim was attempted
						claimMsg, _ := json.Marshal(Message{
							Type:   "claim_attempt",
							Device: client.deviceID,
							Track: mustJSON(map[string]string{
								"name": client.name,
							}),
						})
						select {
						case c.send <- claimMsg:
						default:
						}
						break
					}
				}
			}
			// WS-003: If a client with this deviceID already exists, clean it up
			// before overwriting to prevent goroutine leaks and zombie connections.
			if old, exists := h.clients[client.deviceID]; exists {
				log.Printf("[playerws] WARN: deviceID collision %s — replacing old client (role=%s, name=%s)", client.deviceID, old.role, old.name)
				delete(h.clients, client.deviceID)
				close(old.send)
			}
			h.clients[client.deviceID] = client
			h.mu.Unlock()
			log.Printf("[playerws] device registered: %s (%s, %s)", client.deviceID, client.role, client.name)
			h.broadcastDevices()

		case cm := <-h.unregister:
			h.mu.Lock()
			if c, ok := h.clients[cm.client.deviceID]; ok {
				delete(h.clients, cm.client.deviceID)
				close(c.send)
				// WS-006: Clear lastState when player disconnects to prevent
				// stale state from being promoted to a new player on transfer.
				if c.role == "player" {
					h.lastState = nil
					log.Printf("[playerws] player disconnected — lastState cleared")
				}
			}
			h.mu.Unlock()
			log.Printf("[playerws] device unregistered: %s", cm.client.deviceID)
			h.broadcastDevices()

		case message := <-h.broadcast:
			// Capture state messages for transfer continuity
			var peek Message
			if err := json.Unmarshal(message, &peek); err == nil && peek.Type == MsgState {
				h.lastState = message
			}
			h.mu.RLock()
			for _, client := range h.clients {
				select {
				case client.send <- message:
				default:
					client.noteDropped("broadcast")
				}
			}
			h.mu.RUnlock()
		}
	}
}

func (h *Hub) broadcastDevices() {
	h.mu.RLock()
	defer h.mu.RUnlock()

	devices := make([]map[string]interface{}, 0, len(h.clients))
	for id, c := range h.clients {
		active := c.role == "player"
		devType := c.role
		devices = append(devices, map[string]interface{}{
			"id":     id,
			"name":   c.name,
			"type":   devType,
			"active": active,
		})
	}

	data, err := json.Marshal(Message{Type: MsgDevices, Devices: mustJSON(devices)})
	if err != nil {
		return
	}

	for _, client := range h.clients {
		select {
		case client.send <- data:
		default:
			client.noteDropped("devices broadcast")
		}
	}
}

// sendDeviceList sends the current device list to a specific client.
func (h *Hub) sendDeviceList(target *Client) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	devices := make([]map[string]interface{}, 0, len(h.clients))
	for id, c := range h.clients {
		active := c.role == "player"
		devType := c.role
		devices = append(devices, map[string]interface{}{
			"id":     id,
			"name":   c.name,
			"type":   devType,
			"active": active,
		})
	}

	data, err := json.Marshal(Message{Type: MsgDevices, Devices: mustJSON(devices)})
	if err != nil {
		return
	}

	select {
	case target.send <- data:
	default:
		target.noteDropped("device list")
	}
}
// handleTransfer reassigns the player role from the current player to the target device.
// The requesting client must be the current player (or any controller if no player exists).
// queue, currentTrack, and position carry the full playback state from the initiator
// so the new player can resume seamlessly.
// Edge cases handled: target not found (error sent to requester), no current player
// (target promoted directly), self-transfer (no-op).
func (h *Hub) handleTransfer(source *Client, targetID string, queue json.RawMessage, currentTrack json.RawMessage, position float64) {
	h.mu.Lock()

	// Validate target exists
	target, ok := h.clients[targetID]
	if !ok {
		h.mu.Unlock()
		errMsg, _ := json.Marshal(Message{
			Type: MsgError,
			Track: mustJSON(map[string]string{
				"code":    "target_not_found",
				"message": "target device not found",
			}),
		})
		select {
		case source.send <- errMsg:
		default:
			log.Printf("[playerws] WARN: failed to send target_not_found error to %s (send buffer full)", source.deviceID)
		}
		return
	}

	// Find current player
	var currentPlayer *Client
	for _, c := range h.clients {
		if c.role == "player" {
			currentPlayer = c
			break
		}
	}

	// Self-transfer — target is already the player
	if currentPlayer != nil && currentPlayer.deviceID == targetID {
		h.mu.Unlock()
		return
	}

	// Demote current player if one exists
	if currentPlayer != nil {
		currentPlayer.role = "controller"
	}

	// Promote target
	target.role = "player"

	// Build promoted message.
	// Prefer the explicit queue + currentTrack from the transfer message.
	// Fall back to lastState if the transfer initiator didn't send queue data.
	var promotedMsg []byte
	if queue != nil {
		promotedMsg, _ = json.Marshal(Message{
			Type:         MsgPromoted,
			Queue:        queue,
			CurrentTrack: currentTrack,
			Position:     position,
		})
	} else if h.lastState != nil {
		var lastState Message
		if err := json.Unmarshal(h.lastState, &lastState); err == nil {
			promotedMsg, _ = json.Marshal(Message{
				Type:     MsgPromoted,
				Playing:  lastState.Playing,
				Position: lastState.Position,
				Duration: lastState.Duration,
				Track:    lastState.Track,
				Tracks:   lastState.Tracks,
				StartIdx: lastState.StartIdx,
			})
		}
	}
	if promotedMsg == nil {
		promotedMsg, _ = json.Marshal(Message{Type: MsgPromoted})
	}

	h.mu.Unlock()

	// Send promoted to new player
	select {
	case target.send <- promotedMsg:
	default:
	}

	// Send demoted to old player
	if currentPlayer != nil {
		demotedMsg, _ := json.Marshal(Message{Type: MsgDemoted})
		select {
		case currentPlayer.send <- demotedMsg:
		default:
		}
	}

	log.Printf("[playerws] transfer: %s → %s (player role)", source.deviceID, targetID)
	h.broadcastDevices()
}

// ServeHTTP handles WebSocket upgrade requests.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deviceID := r.URL.Query().Get("deviceID")
	if deviceID == "" {
		deviceID = r.RemoteAddr
	}
	role := r.URL.Query().Get("role")
	if role == "" {
		role = "controller"
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = role
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[playerws] upgrade error: %v", err)
		return
	}

	client := &Client{
		hub:      h,
		conn:     conn,
		send:     make(chan []byte, 256),
		deviceID: deviceID,
		role:     role,
		name:     name,
	}

	h.register <- client

	go client.writePump()
	go client.readPump()
}

func (c *Client) readPump() {
	defer func() {
		c.hub.unregister <- &clientMsg{client: c}
		c.conn.Close()
	}()

	c.conn.SetReadLimit(4096)
	c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("[playerws] read error: %v", err)
			}
			break
		}

		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}

		// Transfer is handled by the hub (role reassignment with validation).
		// Pass queue + currentTrack + position so the promoted message carries
		// the full playback state for continuity on the new player.
		if msg.Type == MsgTransfer && msg.Target != "" {
			c.hub.handleTransfer(c, msg.Target, msg.Queue, msg.CurrentTrack, msg.Position)
			continue
		}

		// Validate message type before role-based routing.
		// Known types with no server handler (register) and unknown types
		// receive explicit errors instead of a misleading "no player connected".
		switch msg.Type {
		case MsgGetDevices:
			c.hub.sendDeviceList(c)
			continue
		case MsgTransfer:
			// handled above
			continue
		case MsgPlay, MsgPause, MsgResume, MsgNext, MsgPrev, MsgSeek, MsgSetQueue, MsgState:
			// Known message types — proceed to role routing below
		case MsgRegister:
			// Server does not handle register; return explicit error
			errMsg, _ := json.Marshal(Message{
				Type: MsgError,
				Track: mustJSON(map[string]string{
					"code":    "server_rejected",
					"message": "register not supported by server",
				}),
			})
			select {
			case c.send <- errMsg:
			default:
				log.Printf("[playerws] WARN: failed to send server_rejected error to %s (send buffer full)", c.deviceID)
			}
			continue
		default:
			// Unknown message type
			log.Printf("[playerws] WARN: unknown message type '%s' from %s", msg.Type, c.deviceID)
			errMsg, _ := json.Marshal(Message{
				Type: MsgError,
				Track: mustJSON(map[string]string{
					"code":    "unknown_type",
					"message": "unknown message type: " + msg.Type,
				}),
			})
			select {
			case c.send <- errMsg:
			default:
				log.Printf("[playerws] WARN: failed to send unknown_type error to %s (send buffer full)", c.deviceID)
			}
			continue
		}

		// Role-based routing for known message types.
		if c.role == "controller" {
			// Forward command to the player
			c.hub.mu.RLock()
			var playerFound bool
			for _, player := range c.hub.clients {
				if player.role == "player" {
					select {
					case player.send <- data:
					default:
					}
					playerFound = true
					break
				}
			}
			c.hub.mu.RUnlock()

			if !playerFound {
				errMsg, _ := json.Marshal(Message{
					Type: MsgError,
					Track: mustJSON(map[string]string{
						"code":    "no_player",
						"message": "no player connected",
					}),
				})
				select {
				case c.send <- errMsg:
				default:
					log.Printf("[playerws] WARN: failed to send no_player error to %s (send buffer full)", c.deviceID)
				}
			}
		} else if c.role == "player" && msg.Type == MsgState {
			// Player broadcasting state — forward to all controllers
			c.hub.broadcast <- data
		} else {
			// Non-state message from player, or any message from unknown role
			log.Printf("[playerws] WARN: invalid message: role=%s type=%s from %s", c.role, msg.Type, c.deviceID)
			errMsg, _ := json.Marshal(Message{
				Type: MsgError,
				Track: mustJSON(map[string]string{
					"code":    "invalid_role",
					"message": "role '" + c.role + "' cannot send type '" + msg.Type + "'",
				}),
			})
			select {
			case c.send <- errMsg:
			default:
				log.Printf("[playerws] WARN: failed to send invalid_role error to %s (send buffer full)", c.deviceID)
			}
		}
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(30 * time.Second)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func mustJSON(v interface{}) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}
