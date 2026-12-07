package main

import "testing"

func TestEditGhostTargetRequiresUserOrRoom(t *testing.T) {
	mx := &WebsocketCommandHandler{bridge: &IMBridge{}}
	if _, err := mx.handleEditGhost("edit_ghost", EditGhostRequest{}); err == nil {
		t.Fatal("expected an error when neither user_id nor room_id is set")
	}
}
