package websocket

import (
	"fmt"
	"testing"
	"time"
)

func TestJoiningRightAfterRegistering(t *testing.T) {
	hub := NewHub()
	go hub.Run()
	for i := 0; i < 200; i++ {
		client := &Client{ID: fmt.Sprint(i), CompanyID: "widget", Send: make(chan []byte, 1)}
		hub.Register(client)
		hub.JoinRoom(client.ID, "room"+client.ID)
		hub.BroadcastToRoom("room"+client.ID, "new_message", "oi")
		select {
		case <-client.Send:
		case <-time.After(2 * time.Second):
			t.Fatalf("visitor %d never entered the room", i)
		}
	}
}
