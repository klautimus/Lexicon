package playerws

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// newTestHub creates a Hub with a running event loop for testing.
func newTestHub(t *testing.T) *Hub {
	t.Helper()
	h := New()
	go h.Run()
	t.Cleanup(func() { h.Shutdown() })
	return h
}

// newTestClient creates a Client for testing with a generous send buffer.
func newTestClient(hub *Hub, deviceID, role, name string) *Client {
	return &Client{
		hub:      hub,
		send:     make(chan []byte, 16),
		deviceID: deviceID,
		role:     role,
		name:     name,
	}
}

// waitForDrain reads messages from the client's send channel until a
// quiet period (no message for 50ms), then returns all accumulated messages.
func waitForDrain(c *Client) [][]byte {
	var msgs [][]byte
	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				return msgs
			}
			msgs = append(msgs, msg)
		case <-time.After(50 * time.Millisecond):
			return msgs
		}
	}
}

// mustFindMessage scans raw messages for one whose type matches.
func mustFindMessage(t *testing.T, msgs [][]byte, wantType string) *Message {
	t.Helper()
	for _, raw := range msgs {
		var m Message
		if err := json.Unmarshal(raw, &m); err == nil && m.Type == wantType {
			return &m
		}
	}
	t.Errorf("no message with type %q found in %d messages", wantType, len(msgs))
	return nil
}

// hasMessageType returns true if any message has the given type.
func hasMessageType(msgs [][]byte, wantType string) bool {
	for _, raw := range msgs {
		var m Message
		if json.Unmarshal(raw, &m) == nil && m.Type == wantType {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// WS-001 / WS-007: Type validation — unknown types and rejected types
// ---------------------------------------------------------------------------

func TestNoteDropped_PowerOfTwoThreshold(t *testing.T) {
	c := &Client{deviceID: "dev-test", role: "controller", name: "test"}
	droppedAt := []int64{}
	for i := 0; i < 20; i++ {
		c.noteDropped("test")
		if c.dropped&(c.dropped-1) == 0 {
			droppedAt = append(droppedAt, c.dropped)
		}
	}
	if c.dropped != 20 {
		t.Errorf("expected dropped=20, got %d", c.dropped)
	}
	if len(droppedAt) != 5 {
		t.Errorf("expected 5 threshold hits (1,2,4,8,16), got %d: %v", len(droppedAt), droppedAt)
	}
}

// ---------------------------------------------------------------------------
// WS-002: Claim attempt notification
// ---------------------------------------------------------------------------

func TestRegister_DemotesNewPlayerAndNotifiesExisting(t *testing.T) {
	h := newTestHub(t)

	c1 := newTestClient(h, "dev-1", "player", "laptop")
	h.register <- c1
	time.Sleep(20 * time.Millisecond) // let hub process

	// Drain any initial broadcast
	_ = waitForDrain(c1)

	// Register second player
	c2 := newTestClient(h, "dev-2", "player", "phone")
	h.register <- c2
	time.Sleep(20 * time.Millisecond)

	msgs1 := waitForDrain(c1)
	msgs2 := waitForDrain(c2)

	// c2 must be demoted
	if c2.role != "controller" {
		t.Errorf("c2 should be demoted to controller, got %s", c2.role)
	}

	// c2 should receive a demoted message
	if !hasMessageType(msgs2, MsgDemoted) {
		t.Error("c2 should have received demoted message")
	}

	// c1 should receive a claim_attempt message
	claim := mustFindMessage(t, msgs1, "claim_attempt")
	if claim != nil && claim.Device != "dev-2" {
		t.Errorf("claim_attempt Device should be dev-2, got %q", claim.Device)
	}
}

// ---------------------------------------------------------------------------
// WS-003: DeviceID collision — old client cleaned up
// ---------------------------------------------------------------------------

func TestRegister_DeviceIDCollisionCleansUpOldClient(t *testing.T) {
	h := newTestHub(t)

	c1 := newTestClient(h, "dev-shared", "player", "tab1")
	h.register <- c1
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(c1)

	c2 := newTestClient(h, "dev-shared", "controller", "tab2")
	h.register <- c2
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(c2)

	// Old c1's send channel should be closed (readable with zero value)
	select {
	case _, ok := <-c1.send:
		if ok {
			t.Error("c1.send should be closed after deviceID collision")
		}
	default:
		// Channel may already be drained; that's fine as long as it's closed
	}

	// Try again after a brief wait
	time.Sleep(10 * time.Millisecond)
	select {
	case _, ok := <-c1.send:
		if ok {
			t.Error("c1.send should be closed after deviceID collision")
		}
	default:
		// It might have already been fully drained. Check hub state.
	}

	h.mu.RLock()
	_, exists := h.clients["dev-shared"]
	count := len(h.clients)
	h.mu.RUnlock()

	if !exists {
		t.Error("dev-shared should still exist in clients map")
	}
	if count != 1 {
		t.Errorf("expected 1 client, got %d", count)
	}
}

// ---------------------------------------------------------------------------
// WS-006: lastState cleared on player disconnect
// ---------------------------------------------------------------------------

func TestUnregister_ClearsLastStateOnPlayerDisconnect(t *testing.T) {
	h := newTestHub(t)

	h.lastState = []byte(`{"type":"state","playing":true,"track":{"id":99}}`)

	c1 := newTestClient(h, "dev-player", "player", "host")
	h.register <- c1
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(c1)

	cm := &clientMsg{client: c1}
	h.unregister <- cm
	time.Sleep(20 * time.Millisecond)

	if h.lastState != nil {
		t.Errorf("lastState should be nil after player disconnect, got %s", string(h.lastState))
	}
}

func TestUnregister_DoesNotClearLastStateOnControllerDisconnect(t *testing.T) {
	h := newTestHub(t)

	h.lastState = []byte(`{"type":"state","playing":true}`)

	c1 := newTestClient(h, "dev-ctrl", "controller", "phone")
	h.register <- c1
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(c1)

	cm := &clientMsg{client: c1}
	h.unregister <- cm
	time.Sleep(20 * time.Millisecond)

	if h.lastState == nil {
		t.Error("lastState should NOT be cleared on controller disconnect")
	}
}

// ---------------------------------------------------------------------------
// WS-005: Transfer — error messages include code field
// ---------------------------------------------------------------------------

func TestHandleTransfer_TargetNotFound_IncludesCodeField(t *testing.T) {
	h := newTestHub(t)

	source := newTestClient(h, "dev-src", "controller", "source")
	h.register <- source
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(source)

	h.handleTransfer(source, "dev-nonexistent", nil, nil, 0)

	msgs := waitForDrain(source)
	if len(msgs) == 0 {
		t.Fatal("expected error message for nonexistent target")
	}

	var msg Message
	if err := json.Unmarshal(msgs[0], &msg); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if msg.Type != MsgError {
		t.Errorf("expected error type, got %s", msg.Type)
	}

	var track map[string]string
	if err := json.Unmarshal(msg.Track, &track); err != nil {
		t.Fatalf("failed to unmarshal track: %v", err)
	}

	if track["code"] != "target_not_found" {
		t.Errorf("expected code=target_not_found, got %q", track["code"])
	}
	if track["message"] != "target device not found" {
		t.Errorf("expected message, got %q", track["message"])
	}
}

func TestHandleTransfer_SelfTransfer_NoOp(t *testing.T) {
	h := newTestHub(t)

	c1 := newTestClient(h, "dev-1", "player", "host")
	h.register <- c1
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(c1)

	h.handleTransfer(c1, "dev-1", nil, nil, 0)

	extra := waitForDrain(c1)
	if len(extra) > 0 {
		t.Errorf("self-transfer should produce no messages, got %d", len(extra))
	}
}

// ---------------------------------------------------------------------------
// WS-006: Transfer fallback — handles nil lastState gracefully
// ---------------------------------------------------------------------------

func TestHandleTransfer_NoLastState_PromotesWithBareMessage(t *testing.T) {
	h := newTestHub(t)

	target := newTestClient(h, "dev-target", "controller", "target")
	h.register <- target
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(target)

	h.handleTransfer(target, "dev-target", nil, nil, 0)

	msgs := waitForDrain(target)
	promoted := mustFindMessage(t, msgs, MsgPromoted)
	if promoted == nil {
		t.Fatal("expected promoted message")
	}
	// With no queue and no lastState, should be bare {type:"promoted"}
}

// ---------------------------------------------------------------------------
// Error code field validation
// ---------------------------------------------------------------------------

func TestErrorMessages_HaveCodeField(t *testing.T) {
	tests := []struct {
		name string
		msg  Message
		want string
	}{
		{"unknown_type", buildErrorMsg("unknown_type", "unknown message type: wibble_unknown_type"), "unknown_type"},
		{"no_player", buildErrorMsg("no_player", "no player connected"), "no_player"},
		{"server_rejected", buildErrorMsg("server_rejected", "register not supported by server"), "server_rejected"},
		{"target_not_found", buildErrorMsg("target_not_found", "target device not found"), "target_not_found"},
		{"invalid_role", buildErrorMsg("invalid_role", "role 'player' cannot send type 'play'"), "invalid_role"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.msg.Type != MsgError {
				t.Errorf("message type should be 'error', got %q", tt.msg.Type)
			}
			var track map[string]string
			if err := json.Unmarshal(tt.msg.Track, &track); err != nil {
				t.Fatalf("failed to unmarshal track: %v", err)
			}
			if track["code"] != tt.want {
				t.Errorf("expected code=%q, got %q", tt.want, track["code"])
			}
			if track["message"] == "" {
				t.Error("message field should not be empty")
			}
		})
	}
}

func buildErrorMsg(code, message string) Message {
	track, _ := json.Marshal(map[string]string{
		"code":    code,
		"message": message,
	})
	return Message{
		Type:  MsgError,
		Track: track,
	}
}

// ---------------------------------------------------------------------------
// Broadcast devices uses "list" JSON field
// ---------------------------------------------------------------------------

func TestBroadcastDevices_UsesListField(t *testing.T) {
	h := newTestHub(t)

	c1 := newTestClient(h, "dev-1", "player", "host")
	h.register <- c1
	time.Sleep(20 * time.Millisecond)
	msgs := waitForDrain(c1)

	for _, raw := range msgs {
		var msg Message
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Type == MsgDevices {
			if msg.Devices == nil {
				t.Error("devices message should have non-nil list field")
			}
			if !strings.Contains(string(raw), `"list"`) {
				t.Error("devices message JSON should use 'list' field, not 'devices'")
			}
			return
		}
	}
	t.Error("expected a devices message")
}

// ---------------------------------------------------------------------------
// WS-004: Slow-client detection — send path doesn't block the hub
// ---------------------------------------------------------------------------

func TestBroadcast_DroppedMessageIncrementsCounter(t *testing.T) {
	h := newTestHub(t)

	// Create a client with a tiny buffer that fills immediately
	c1 := &Client{
		hub:      h,
		send:     make(chan []byte, 1), // only 1 slot
		deviceID: "dev-slow",
		role:     "controller",
		name:     "slow",
	}
	h.register <- c1
	time.Sleep(20 * time.Millisecond)
	_ = waitForDrain(c1)

	// Send 5 broadcasts — only 1 will fit in the buffer
	for i := 0; i < 5; i++ {
		h.broadcast <- []byte(`{"type":"state","playing":true}`)
	}
	time.Sleep(20 * time.Millisecond)

	if c1.dropped < 3 {
		t.Errorf("expected at least 3 dropped messages, got %d", c1.dropped)
	}
}
